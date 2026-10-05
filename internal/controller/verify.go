/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/verifier"
)

// Condition reasons of the Verified condition (spec §5.3).
const (
	ReasonVerificationRunning   = "VerificationRunning"
	ReasonVerificationSucceeded = "VerificationSucceeded"
	ReasonVerificationFailed    = "VerificationFailed"
	ReasonVerificationTimeout   = "VerificationTimeout"
	ReasonServerExited          = "ServerExited"
	ReasonTestPodConflict       = "TestPodConflict"
	ReasonSnapshotMissing       = "SnapshotMissing"
)

// Kubernetes event reasons of the verification.
const (
	EventVerificationStarted = "VerificationStarted"
	EventBuildVerified       = "BuildVerified"
)

// maxConditionDetail bounds text from the test pod that ends up in a condition message.
const maxConditionDetail = 512

// verifyOutcome is the decision taken from the test pod.
type verifyOutcome struct {
	passed  bool
	version string
	reason  string
	message string
}

// reconcileVerify covers Verifying: run the test pod on a clone of the snapshot and decide from
// the verifier's result (spec §6.3 steps 4 and 5). The time budget starts when the build entered
// Verifying, which is the lastTransitionTime of the Verified condition (Unknown since then).
func (r *GameBuildReconciler) reconcileVerify(ctx context.Context, gb *spawnpointv1alpha1.GameBuild) (ctrl.Result, error) {
	name := verifyName(gb.Name)
	started := time.Now()
	if c := meta.FindStatusCondition(gb.Status.Conditions, spawnpointv1alpha1.GameBuildConditionVerified); c != nil {
		started = c.LastTransitionTime.Time
	}
	elapsed := time.Since(started)

	var pod *corev1.Pod
	existing := &corev1.Pod{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: gb.Namespace, Name: name}, existing)
	switch {
	case err == nil:
		pod = existing
	case !apierrors.IsNotFound(err):
		return ctrl.Result{}, err
	}

	if pod != nil && !metav1.IsControlledBy(pod, gb) {
		if elapsed > r.Config.VerifyTimeout {
			return r.failVerify(ctx, gb, pod, ReasonVerificationTimeout,
				fmt.Sprintf("pod %s of another owner still blocks the test pod after %s", name, elapsed.Round(time.Second)))
		}
		return r.verifyRunning(ctx, gb, ReasonTestPodConflict,
			fmt.Sprintf("pod %s exists but does not belong to this build; waiting for it to be removed", name))
	}
	if pod != nil && pod.DeletionTimestamp.IsZero() {
		if out, done := podOutcome(pod); done {
			return r.decide(ctx, gb, pod, out)
		}
	}
	if elapsed > r.Config.VerifyTimeout {
		return r.failVerify(ctx, gb, pod, ReasonVerificationTimeout,
			fmt.Sprintf("no verification result after %s: %s", elapsed.Round(time.Second), podSummary(pod)))
	}
	if pod != nil {
		if !pod.DeletionTimestamp.IsZero() {
			// Deleted by someone else (eviction, drain): start a new one once it is gone.
			return r.verifyRunning(ctx, gb, ReasonVerificationRunning,
				fmt.Sprintf("test pod %s is being deleted; a new one starts once it is gone", name))
		}
		return r.verifyRunning(ctx, gb, ReasonVerificationRunning, runningMessage(pod, gb.Status.SnapshotName))
	}
	return r.startTestPod(ctx, gb)
}

// startTestPod creates the entry.sh ConfigMap, the RCON Secret and the test pod.
func (r *GameBuildReconciler) startTestPod(ctx context.Context, gb *spawnpointv1alpha1.GameBuild) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	snapName := gb.Status.SnapshotName
	if snapName == "" {
		return r.failVerify(ctx, gb, nil, ReasonSnapshotMissing, "build has no snapshot to verify")
	}
	snap := &snapshotv1.VolumeSnapshot{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: gb.Namespace, Name: snapName}, snap); err != nil {
		if apierrors.IsNotFound(err) {
			return r.failVerify(ctx, gb, nil, ReasonSnapshotMissing, fmt.Sprintf("volume snapshot %s does not exist", snapName))
		}
		return ctrl.Result{}, err
	}
	size, err := r.cloneSize(ctx, snap)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.ensureEntryConfigMap(ctx, gb.Namespace); err != nil {
		return ctrl.Result{}, err
	}
	secretName := verifyName(gb.Name)
	secret := &corev1.Secret{}
	err = r.APIReader.Get(ctx, types.NamespacedName{Namespace: gb.Namespace, Name: secretName}, secret)
	switch {
	case apierrors.IsNotFound(err):
		password, err := newRCONPassword()
		if err != nil {
			return ctrl.Result{}, err
		}
		secret = newRCONSecret(gb, password)
		if err := controllerutil.SetControllerReference(gb, secret, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Create(ctx, secret); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, err
		}
		log.Info("Created RCON Secret for the test pod", "secret", secretName)
	case err != nil:
		return ctrl.Result{}, err
	case !metav1.IsControlledBy(secret, gb):
		return r.verifyRunning(ctx, gb, ReasonTestPodConflict,
			fmt.Sprintf("secret %s exists but does not belong to this build; waiting for it to be removed", secretName))
	}

	pod := newVerifyPod(gb, r.Config, snapName, size)
	if err := controllerutil.SetControllerReference(gb, pod, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Create(ctx, pod); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	log.Info("Created test pod", "pod", pod.Name, "snapshot", snapName)
	r.Recorder.Eventf(gb, pod, corev1.EventTypeNormal, EventVerificationStarted, "Verify",
		"Started test pod %s from snapshot %s", pod.Name, snapName)
	return r.verifyRunning(ctx, gb, ReasonVerificationRunning, runningMessage(pod, snapName))
}

func runningMessage(pod *corev1.Pod, snapshotName string) string {
	return fmt.Sprintf("test pod %s runs on a clone of snapshot %s: %s", pod.Name, snapshotName, podSummary(pod))
}

// cloneSize is the size of the test pod's clone, see snapshotCloneSize.
func (r *GameBuildReconciler) cloneSize(ctx context.Context, snap *snapshotv1.VolumeSnapshot) (resource.Quantity, error) {
	return snapshotCloneSize(ctx, r.APIReader, snap, r.Config.GoldenPVC)
}

// snapshotCloneSize is the size of a clone of a build snapshot: the snapshot's restore size, or the
// golden PVC's requested size if the CSI driver reports none (spec §8: clones request at least the
// restore size). Test pods and fleets use it.
func snapshotCloneSize(ctx context.Context, reader client.Reader, snap *snapshotv1.VolumeSnapshot, goldenPVC string) (resource.Quantity, error) {
	if snap.Status != nil && snap.Status.RestoreSize != nil && snap.Status.RestoreSize.Sign() > 0 {
		return *snap.Status.RestoreSize, nil
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: snap.Namespace, Name: goldenPVC}, pvc); err != nil {
		return resource.Quantity{}, fmt.Errorf("snapshot %s has no restore size and golden PVC %s is unreadable: %w",
			snap.Name, goldenPVC, err)
	}
	size, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok {
		return resource.Quantity{}, fmt.Errorf("snapshot %s has no restore size and golden PVC %s requests no storage",
			snap.Name, goldenPVC)
	}
	return size, nil
}

// ensureEntryConfigMap creates the entry.sh ConfigMap or brings its content up to date.
func (r *GameBuildReconciler) ensureEntryConfigMap(ctx context.Context, namespace string) error {
	return ensureEntryConfigMap(ctx, r.Client, r.APIReader, namespace)
}

// ensureEntryConfigMap creates the entry.sh ConfigMap or brings its content up to date. The build
// controller (test pods) and the template controller (fleets) both call it.
func ensureEntryConfigMap(ctx context.Context, c client.Client, reader client.Reader, namespace string) error {
	want := newEntryConfigMap(namespace)
	cm := &corev1.ConfigMap{}
	err := reader.Get(ctx, client.ObjectKeyFromObject(want), cm)
	if apierrors.IsNotFound(err) {
		if err := c.Create(ctx, want); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
		logf.FromContext(ctx).Info("Created ConfigMap with entry.sh", "configmap", want.Name)
		return nil
	}
	if err != nil {
		return err
	}
	if cm.Data[entryConfigMapKey] == cs2EntryScript {
		return nil
	}
	cm.Data = want.Data
	if err := c.Update(ctx, cm); err != nil {
		return err
	}
	logf.FromContext(ctx).Info("Updated ConfigMap with entry.sh", "configmap", cm.Name)
	return nil
}

// podOutcome decides from the test pod's container states. done is false while the verification
// is still running.
func podOutcome(pod *corev1.Pod) (verifyOutcome, bool) {
	var server, check *corev1.ContainerStateTerminated
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		switch cs.Name {
		case verifierContainer:
			check = cs.State.Terminated
		case cs2Container:
			server = cs.State.Terminated
		}
	}
	switch {
	case check != nil:
		res, err := verifier.ParseResult(check.Message)
		if check.ExitCode == 0 && err == nil && res.Error == "" && res.Version != "" {
			return verifyOutcome{
				passed:  true,
				version: res.Version,
				reason:  ReasonVerificationSucceeded,
				message: fmt.Sprintf("test pod %s answered RCON version: %s", pod.Name, oneLine(res.Raw)),
			}, true
		}
		detail := fmt.Sprintf("verifier exited with code %d (%s)", check.ExitCode, check.Reason)
		if err == nil && res.Error != "" {
			detail = "verifier: " + res.Error
			if res.Raw != "" {
				detail += "; output: " + res.Raw
			}
		}
		return verifyOutcome{reason: ReasonVerificationFailed, message: fmt.Sprintf("test pod %s: %s", pod.Name, oneLine(detail))}, true
	case server != nil:
		// The server's own termination message or logs are never copied: they could hold settings.
		return verifyOutcome{reason: ReasonServerExited, message: fmt.Sprintf("test pod %s: cs2 container exited with code %d (%s) before the verifier finished",
			pod.Name, server.ExitCode, server.Reason)}, true
	case pod.Status.Phase == corev1.PodFailed:
		return verifyOutcome{reason: ReasonVerificationFailed, message: fmt.Sprintf("test pod %s failed: %s",
			pod.Name, oneLine(strings.TrimSpace(pod.Status.Reason+" "+pod.Status.Message)))}, true
	}
	return verifyOutcome{}, false
}

// podSummary describes a running test pod for condition messages: phase, unscheduled reason and
// waiting containers.
func podSummary(pod *corev1.Pod) string {
	if pod == nil {
		return "no test pod"
	}
	parts := []string{"pod " + string(pod.Status.Phase)}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Message != "" {
			parts = append(parts, "unschedulable: "+c.Message)
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil {
			parts = append(parts, cs.Name+" "+w.Reason)
		}
	}
	return oneLine(strings.Join(parts, ", "))
}

// oneLine joins lines with "; " and bounds the length for condition messages.
func oneLine(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }), "; ")
	if len(s) > maxConditionDetail {
		s = s[:maxConditionDetail]
	}
	return s
}

// decide records the outcome, then removes the test pod and its Secret.
func (r *GameBuildReconciler) decide(ctx context.Context, gb *spawnpointv1alpha1.GameBuild, pod *corev1.Pod, out verifyOutcome) (ctrl.Result, error) {
	if !out.passed {
		return r.failVerify(ctx, gb, pod, out.reason, out.message)
	}
	changed, err := r.patchStatus(ctx, gb, func(s *spawnpointv1alpha1.GameBuildStatus) {
		s.Phase = spawnpointv1alpha1.GameBuildPhaseVerified
		s.ReportedVersion = out.version
		if s.FinishedAt == nil {
			now := metav1.Now()
			s.FinishedAt = &now
		}
		r.setCondition(gb, s, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionTrue, out.reason, out.message)
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		logf.FromContext(ctx).Info("GameBuild verified", "version", out.version)
		r.Recorder.Eventf(gb, pod, corev1.EventTypeNormal, EventBuildVerified, "Verify",
			"Test pod %s answered RCON version %s", pod.Name, out.version)
	}
	return ctrl.Result{}, r.cleanupVerification(ctx, gb)
}

// failVerify fails the build on the Verified condition and removes the test pod. pod may be nil.
func (r *GameBuildReconciler) failVerify(ctx context.Context, gb *spawnpointv1alpha1.GameBuild, pod *corev1.Pod,
	reason, msg string) (ctrl.Result, error) {
	var related runtime.Object
	if pod != nil {
		related = pod
	}
	res, err := r.fail(ctx, gb, related, spawnpointv1alpha1.GameBuildConditionVerified, reason, msg, nil)
	if err != nil {
		return res, err
	}
	return res, r.cleanupVerification(ctx, gb)
}

// verifyRunning records that the verification is still running and looks again later.
func (r *GameBuildReconciler) verifyRunning(ctx context.Context, gb *spawnpointv1alpha1.GameBuild, reason, msg string) (ctrl.Result, error) {
	_, err := r.patchStatus(ctx, gb, func(s *spawnpointv1alpha1.GameBuildStatus) {
		s.Phase = spawnpointv1alpha1.GameBuildPhaseVerifying
		r.setCondition(gb, s, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionUnknown, reason, msg)
	})
	return ctrl.Result{RequeueAfter: r.Config.pollInterval()}, err
}

// cleanupVerification deletes the test pod and its RCON Secret if they exist and belong to the
// build. It runs after the decision and on every later reconcile of a finished build, so a failed
// deletion is retried. The ephemeral clone goes with the pod.
func (r *GameBuildReconciler) cleanupVerification(ctx context.Context, gb *spawnpointv1alpha1.GameBuild) error {
	log := logf.FromContext(ctx)
	key := types.NamespacedName{Namespace: gb.Namespace, Name: verifyName(gb.Name)}
	for kind, obj := range map[string]client.Object{"Pod": &corev1.Pod{}, "Secret": &corev1.Secret{}} {
		if err := r.APIReader.Get(ctx, key, obj); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if !metav1.IsControlledBy(obj, gb) || !obj.GetDeletionTimestamp().IsZero() {
			continue
		}
		if err := r.Delete(ctx, obj, client.Preconditions{UID: new(obj.GetUID())}); client.IgnoreNotFound(err) != nil {
			return err
		}
		log.Info("Deleted verification object", "kind", kind, "name", key.Name)
	}
	return nil
}
