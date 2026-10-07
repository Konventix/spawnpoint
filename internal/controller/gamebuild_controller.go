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
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/notify"
)

// AnnotationGameBuild names the GameBuild a VolumeSnapshot was created for. Unlike the label it
// has no length limit, so the controller uses it to recognise its own snapshots.
const AnnotationGameBuild = "spawnpoint.sxcs.de/gamebuild"

// Condition reasons on GameBuild (spec §5.3).
const (
	ReasonWaitingForGoldenPVC = "WaitingForGoldenPVC"
	ReasonGoldenPVCMissing    = "GoldenPVCMissing"
	ReasonJobConflict         = "JobConflict"
	ReasonJobRunning          = "JobRunning"
	ReasonJobSucceeded        = "JobSucceeded"
	ReasonJobFailed           = "JobFailed"
	ReasonBuildIDMismatch     = "BuildIDMismatch"
	ReasonWaitingForBuildPod  = "WaitingForBuildPod"
	ReasonSnapshotPending     = "SnapshotPending"
	ReasonSnapshotReadyToUse  = "SnapshotReadyToUse"
	ReasonSnapshotFailed      = "SnapshotFailed"
	ReasonSnapshotTimeout     = "SnapshotTimeout"
	ReasonSnapshotConflict    = "SnapshotConflict"
	ReasonVerificationPending = "VerificationPending"
)

// Kubernetes event reasons (not the build.* webhooks of spec §7).
const (
	EventBuildJobCreated = "BuildJobCreated"
	EventDownloaded      = "Downloaded"
	EventSnapshotCreated = "SnapshotCreated"
	EventSnapshotReady   = "SnapshotReady"
	EventBuildFailed     = "BuildFailed"
)

// jobNameLabel is set by the Job controller on the pods of a Job.
const jobNameLabel = batchv1.JobNameLabel

// maxTerminationMessage bounds how much of the build container's termination message ends up in
// a condition message.
const maxTerminationMessage = 512

// GameBuildReconciler reconciles a GameBuild: build Job on the golden PVC, then a VolumeSnapshot
// of it, then a test pod on a clone of the snapshot that must answer RCON "version" (spec §6.3).
type GameBuildReconciler struct {
	client.Client
	// APIReader reads pods, PVCs, Secrets and ConfigMaps directly from the API server. Pods are
	// read rarely and only by name or label, so caching every pod of the namespace is not worth
	// it, and reading them live guarantees the snapshot is never taken while a stale cache still
	// hides a build pod. Secrets are never cached, so the controller holds no credentials of other
	// workloads in memory. The test pod is polled (RequeueAfter), not watched.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  events.EventRecorder
	Config    BuildConfig
	// Notifier delivers the build.* webhooks (spec §7). Nil disables them.
	Notifier *notify.Notifier
	// Now returns the current time. Nil means time.Now; tests override it.
	Now func() time.Time
}

// notify delivers the webhook of a finished build unless status.notifiedPhase already holds its
// phase (spec §5.3, §7). Delivered or given-up events are recorded in status.notifiedPhase; a
// failed attempt is retried with backoff from status.finishedAt.
func (r *GameBuildReconciler) notify(ctx context.Context, gb *spawnpointv1alpha1.GameBuild) (ctrl.Result, error) {
	if !r.Notifier.Enabled() || gb.Status.NotifiedPhase == gb.Status.Phase {
		return ctrl.Result{}, nil
	}
	ev, occurred, ok := notify.BuildEvent(gb)
	if !ok {
		return ctrl.Result{}, nil
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	log := logf.FromContext(ctx).WithValues("event", ev.ID, "type", ev.Type)
	out := r.Notifier.Deliver(ctx, notify.KindBuild, ev, occurred, now)
	if !out.Done {
		log.Info("Webhook delivery failed, retrying", "error", out.Err.Error(), "retryAfter", out.RetryAfter)
		return ctrl.Result{RequeueAfter: out.RetryAfter}, nil
	}
	phase := gb.Status.Phase
	if _, err := r.patchStatus(ctx, gb, func(s *spawnpointv1alpha1.GameBuildStatus) { s.NotifiedPhase = phase }); err != nil {
		return ctrl.Result{}, err
	}
	if out.GaveUp {
		log.Info("Gave up on webhook", "error", out.Err.Error(), "giveUp", r.Notifier.GiveUpAfter())
		r.Recorder.Eventf(gb, nil, corev1.EventTypeWarning, EventWebhookGaveUp, "Notify",
			"gave up delivering webhook %s (%s) after %s: %v", ev.Type, ev.ID, r.Notifier.GiveUpAfter(), out.Err)
	} else {
		log.Info("Delivered webhook")
	}
	return ctrl.Result{}, nil
}

// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=gamebuilds,verbs=get;list;watch
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=gamebuilds/status,verbs=patch
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=gamebuilds/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;create;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;create;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;create;update
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile moves a GameBuild through Pending, Downloading, Snapshotting and Verifying to Verified
// or Failed. All
// decisions are taken from the GameBuild's conditions and the child objects, so running it twice
// changes nothing.
func (r *GameBuildReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	gb := &spawnpointv1alpha1.GameBuild{}
	if err := r.Get(ctx, req.NamespacedName, gb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// No finalizer: the Job, the test pod and its Secret go with the GameBuild through their owner
	// references, the snapshot stays on purpose (spec §6.3).
	if !gb.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	var (
		res ctrl.Result
		err error
	)
	switch {
	case gb.Status.Phase == spawnpointv1alpha1.GameBuildPhaseVerified,
		gb.Status.Phase == spawnpointv1alpha1.GameBuildPhaseFailed:
		// Finished. Retries the removal of the test pod if it failed after the decision.
		if err := r.cleanupVerification(ctx, gb); err != nil {
			return ctrl.Result{}, err
		}
		res, err = r.notify(ctx, gb)
	case gb.Status.Phase == spawnpointv1alpha1.GameBuildPhaseVerifying:
		res, err = r.reconcileVerify(ctx, gb)
	case !meta.IsStatusConditionTrue(gb.Status.Conditions, spawnpointv1alpha1.GameBuildConditionDownloaded):
		res, err = r.reconcileDownload(ctx, gb)
	default:
		res, err = r.reconcileSnapshot(ctx, gb)
	}
	if apierrors.IsConflict(err) {
		// Our copy of the GameBuild was stale; look again with fresh data.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return res, err
}

// reconcileDownload covers Pending and Downloading: wait for the golden PVC, create the build Job
// and follow it until it finishes.
func (r *GameBuildReconciler) reconcileDownload(ctx context.Context, gb *spawnpointv1alpha1.GameBuild) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	jobName := buildJobName(gb.Name)

	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Namespace: gb.Namespace, Name: jobName}, job)
	if err == nil {
		if !metav1.IsControlledBy(job, gb) {
			// Typically the Job of a deleted GameBuild with the same name, waiting for garbage
			// collection. Never adopt it: it may have downloaded something else.
			return r.wait(ctx, gb, ReasonJobConflict,
				fmt.Sprintf("job %s exists but does not belong to this build; waiting for it to be removed", jobName))
		}
		return r.observeJob(ctx, gb, job)
	}
	if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	// No Job yet. A build in Downloading already holds the golden PVC (its Job was removed by
	// someone else); every other build must queue for it.
	if gb.Status.Phase != spawnpointv1alpha1.GameBuildPhaseDownloading {
		blocker, err := r.goldenPVCBlocker(ctx, gb)
		if err != nil {
			return ctrl.Result{}, err
		}
		if blocker != "" {
			return r.wait(ctx, gb, ReasonWaitingForGoldenPVC,
				fmt.Sprintf("waiting for %s to release golden PVC %s", blocker, r.Config.GoldenPVC))
		}
		pvc := &corev1.PersistentVolumeClaim{}
		err = r.APIReader.Get(ctx, types.NamespacedName{Namespace: gb.Namespace, Name: r.Config.GoldenPVC}, pvc)
		if apierrors.IsNotFound(err) {
			return r.wait(ctx, gb, ReasonGoldenPVCMissing,
				fmt.Sprintf("golden PVC %s/%s does not exist", gb.Namespace, r.Config.GoldenPVC))
		}
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	job = newBuildJob(gb, r.Config)
	if err := controllerutil.SetControllerReference(gb, job, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Create(ctx, job); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Created in an earlier pass, the cache has not caught up yet.
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	log.Info("Created build Job", "job", job.Name, "buildId", gb.Spec.BuildID)
	r.Recorder.Eventf(gb, job, corev1.EventTypeNormal, EventBuildJobCreated, "CreateJob",
		"Created build job %s for buildid %s", job.Name, gb.Spec.BuildID)
	return r.observeJob(ctx, gb, job)
}

// observeJob mirrors the state of the build Job into the GameBuild.
func (r *GameBuildReconciler) observeJob(ctx context.Context, gb *spawnpointv1alpha1.GameBuild, job *batchv1.Job) (ctrl.Result, error) {
	finished, cond := jobFinished(job)
	switch finished {
	case batchv1.JobComplete:
		downloadMsg := fmt.Sprintf("build job %s installed buildid %s", job.Name, gb.Spec.BuildID)
		// Best effort: the pods may already be gone, then the path is simply not named.
		if detail, err := r.terminationMessage(ctx, job, 0); err == nil {
			if path := downloadPath(detail); path != "" {
				downloadMsg += " via " + path
			}
		}
		changed, err := r.patchStatus(ctx, gb, func(s *spawnpointv1alpha1.GameBuildStatus) {
			s.Phase = spawnpointv1alpha1.GameBuildPhaseSnapshotting
			s.JobName = job.Name
			setStartedAt(s, job)
			r.setCondition(gb, s, spawnpointv1alpha1.GameBuildConditionDownloaded, metav1.ConditionTrue,
				ReasonJobSucceeded, downloadMsg)
		})
		if err != nil {
			return ctrl.Result{}, err
		}
		if changed {
			r.Recorder.Eventf(gb, job, corev1.EventTypeNormal, EventDownloaded, "Download",
				"%s", downloadMsg)
		}
		return r.reconcileSnapshot(ctx, gb)

	case batchv1.JobFailed:
		reason := ReasonJobFailed
		msg := fmt.Sprintf("build job %s failed: %s: %s", job.Name, cond.Reason, cond.Message)
		if jobFailedOnBuildIDMismatch(cond) {
			reason = ReasonBuildIDMismatch
			detail, err := r.terminationMessage(ctx, job, exitBuildIDMismatch)
			if err != nil {
				return ctrl.Result{}, err
			}
			if detail == "" {
				detail = "installed buildid does not match the requested one"
			}
			msg = fmt.Sprintf("build job %s: %s", job.Name, detail)
		}
		return r.fail(ctx, gb, job, spawnpointv1alpha1.GameBuildConditionDownloaded, reason, msg, func(s *spawnpointv1alpha1.GameBuildStatus) {
			s.JobName = job.Name
			setStartedAt(s, job)
		})

	default:
		_, err := r.patchStatus(ctx, gb, func(s *spawnpointv1alpha1.GameBuildStatus) {
			s.Phase = spawnpointv1alpha1.GameBuildPhaseDownloading
			s.JobName = job.Name
			setStartedAt(s, job)
			r.setCondition(gb, s, spawnpointv1alpha1.GameBuildConditionDownloaded, metav1.ConditionFalse,
				ReasonJobRunning, fmt.Sprintf("build job %s is downloading buildid %s", job.Name, gb.Spec.BuildID))
		})
		return ctrl.Result{RequeueAfter: r.Config.pollInterval()}, err
	}
}

// reconcileSnapshot covers Snapshotting: make sure the build pod is gone, snapshot the golden PVC
// and wait until the snapshot is ready.
func (r *GameBuildReconciler) reconcileSnapshot(ctx context.Context, gb *spawnpointv1alpha1.GameBuild) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	jobName := buildJobName(gb.Name)

	// The snapshot must see an unmounted, consistent filesystem. The kubelet releases a pod object
	// only after its volumes are unmounted, so wait until the build pods are gone.
	pods := &corev1.PodList{}
	if err := r.APIReader.List(ctx, pods, client.InNamespace(gb.Namespace),
		client.MatchingLabels{jobNameLabel: jobName}); err != nil {
		return ctrl.Result{}, err
	}
	if len(pods.Items) > 0 {
		for i := range pods.Items {
			pod := &pods.Items[i]
			if !pod.DeletionTimestamp.IsZero() {
				continue
			}
			if err := r.Delete(ctx, pod); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
			log.Info("Deleted finished build pod", "pod", pod.Name)
		}
		_, err := r.patchStatus(ctx, gb, func(s *spawnpointv1alpha1.GameBuildStatus) {
			r.setCondition(gb, s, spawnpointv1alpha1.GameBuildConditionSnapshotReady, metav1.ConditionFalse,
				ReasonWaitingForBuildPod, fmt.Sprintf("waiting for %d pod(s) of build job %s to be removed so golden PVC %s is unmounted",
					len(pods.Items), jobName, r.Config.GoldenPVC))
		})
		return ctrl.Result{RequeueAfter: r.Config.pollInterval()}, err
	}

	snap := &snapshotv1.VolumeSnapshot{}
	err := r.Get(ctx, types.NamespacedName{Namespace: gb.Namespace, Name: gb.Name}, snap)
	if apierrors.IsNotFound(err) {
		snap = newBuildSnapshot(gb, r.Config)
		if err := r.Create(ctx, snap); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, err
		}
		log.Info("Created VolumeSnapshot", "snapshot", snap.Name, "pvc", r.Config.GoldenPVC)
		r.Recorder.Eventf(gb, snap, corev1.EventTypeNormal, EventSnapshotCreated, "Snapshot",
			"Created volume snapshot %s of golden PVC %s", snap.Name, r.Config.GoldenPVC)
	} else if err != nil {
		return ctrl.Result{}, err
	}

	if snap.Annotations[AnnotationGameBuild] != gb.Name ||
		snap.Spec.Source.PersistentVolumeClaimName == nil || *snap.Spec.Source.PersistentVolumeClaimName != r.Config.GoldenPVC {
		return r.fail(ctx, gb, snap, spawnpointv1alpha1.GameBuildConditionSnapshotReady, ReasonSnapshotConflict,
			fmt.Sprintf("volume snapshot %s exists but was not taken of golden PVC %s for this build", snap.Name, r.Config.GoldenPVC), nil)
	}
	if snap.Status != nil && snap.Status.Error != nil {
		msg := "unknown error"
		if snap.Status.Error.Message != nil {
			msg = *snap.Status.Error.Message
		}
		return r.fail(ctx, gb, snap, spawnpointv1alpha1.GameBuildConditionSnapshotReady, ReasonSnapshotFailed,
			fmt.Sprintf("volume snapshot %s failed: %s", snap.Name, msg), func(s *spawnpointv1alpha1.GameBuildStatus) {
				s.SnapshotName = snap.Name
			})
	}
	if snap.Status != nil && snap.Status.ReadyToUse != nil && *snap.Status.ReadyToUse {
		changed, err := r.patchStatus(ctx, gb, func(s *spawnpointv1alpha1.GameBuildStatus) {
			s.Phase = spawnpointv1alpha1.GameBuildPhaseVerifying
			s.SnapshotName = snap.Name
			r.setCondition(gb, s, spawnpointv1alpha1.GameBuildConditionSnapshotReady, metav1.ConditionTrue,
				ReasonSnapshotReadyToUse, fmt.Sprintf("volume snapshot %s is ready to use", snap.Name))
			r.setCondition(gb, s, spawnpointv1alpha1.GameBuildConditionVerified, metav1.ConditionUnknown,
				ReasonVerificationPending, "waiting for the test pod")
		})
		if err != nil {
			return ctrl.Result{}, err
		}
		if changed {
			log.Info("VolumeSnapshot is ready", "snapshot", snap.Name)
			r.Recorder.Eventf(gb, snap, corev1.EventTypeNormal, EventSnapshotReady, "Snapshot",
				"Volume snapshot %s is ready to use", snap.Name)
		}
		return r.reconcileVerify(ctx, gb)
	}

	// A snapshot that was just created has no creation timestamp in our copy yet.
	if !snap.CreationTimestamp.IsZero() {
		if age := time.Since(snap.CreationTimestamp.Time); age > r.Config.SnapshotTimeout {
			return r.fail(ctx, gb, snap, spawnpointv1alpha1.GameBuildConditionSnapshotReady, ReasonSnapshotTimeout,
				fmt.Sprintf("volume snapshot %s not ready after %s", snap.Name, age.Round(time.Second)),
				func(s *spawnpointv1alpha1.GameBuildStatus) { s.SnapshotName = snap.Name })
		}
	}
	_, err = r.patchStatus(ctx, gb, func(s *spawnpointv1alpha1.GameBuildStatus) {
		s.Phase = spawnpointv1alpha1.GameBuildPhaseSnapshotting
		s.SnapshotName = snap.Name
		r.setCondition(gb, s, spawnpointv1alpha1.GameBuildConditionSnapshotReady, metav1.ConditionFalse,
			ReasonSnapshotPending, fmt.Sprintf("waiting for volume snapshot %s to become ready", snap.Name))
	})
	return ctrl.Result{RequeueAfter: r.Config.pollInterval()}, err
}

// goldenPVCBlocker returns a description of what keeps this build from using the golden PVC, or ""
// if it may start its Job now. Builds take turns oldest first (creationTimestamp, then name). A
// stale cache only ever shows other builds in an earlier phase, which blocks more, never less.
func (r *GameBuildReconciler) goldenPVCBlocker(ctx context.Context, gb *spawnpointv1alpha1.GameBuild) (string, error) {
	builds := &spawnpointv1alpha1.GameBuildList{}
	if err := r.List(ctx, builds, client.InNamespace(gb.Namespace)); err != nil {
		return "", err
	}
	for i := range builds.Items {
		other := &builds.Items[i]
		if other.UID == gb.UID || !other.DeletionTimestamp.IsZero() {
			continue
		}
		switch other.Status.Phase {
		case spawnpointv1alpha1.GameBuildPhaseDownloading, spawnpointv1alpha1.GameBuildPhaseSnapshotting:
			return fmt.Sprintf("build %s (%s)", other.Name, other.Status.Phase), nil
		case "", spawnpointv1alpha1.GameBuildPhasePending:
			if olderThan(other, gb) {
				return fmt.Sprintf("older build %s (Pending)", other.Name), nil
			}
		}
	}

	// Belt and braces: a build Job of another GameBuild that has not finished yet, e.g. one whose
	// GameBuild was just deleted and whose Job waits for garbage collection.
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(gb.Namespace),
		client.MatchingLabels{LabelComponent: ComponentBuild}); err != nil {
		return "", err
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if metav1.IsControlledBy(job, gb) {
			continue
		}
		if finished, _ := jobFinished(job); finished == "" {
			return fmt.Sprintf("build job %s", job.Name), nil
		}
	}
	return "", nil
}

func olderThan(a, b *spawnpointv1alpha1.GameBuild) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

// downloadPath extracts the download path ("DeltaUpdate", "Revalidate" or "FullInstall") from the build
// container's termination message, or "" if it names none.
func downloadPath(msg string) string {
	for _, p := range []string{DownloadPathFull, DownloadPathRevalidate, DownloadPathDelta} {
		if strings.Contains(msg, " via "+p) {
			return p
		}
	}
	return ""
}

// terminationMessage returns the termination message of the build container that terminated with
// the given exit code. The message comes from our own build script and holds no secrets.
func (r *GameBuildReconciler) terminationMessage(ctx context.Context, job *batchv1.Job, exitCode int32) (string, error) {
	pods := &corev1.PodList{}
	if err := r.APIReader.List(ctx, pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{jobNameLabel: job.Name}); err != nil {
		return "", err
	}
	for _, pod := range pods.Items {
		for _, cs := range pod.Status.ContainerStatuses {
			t := cs.State.Terminated
			if cs.Name != buildContainer || t == nil || t.ExitCode != exitCode {
				continue
			}
			msg := strings.TrimSpace(t.Message)
			if len(msg) > maxTerminationMessage {
				msg = msg[:maxTerminationMessage]
			}
			return msg, nil
		}
	}
	return "", nil
}

// wait records why a build cannot start yet and looks again later.
func (r *GameBuildReconciler) wait(ctx context.Context, gb *spawnpointv1alpha1.GameBuild, reason, msg string) (ctrl.Result, error) {
	_, err := r.patchStatus(ctx, gb, func(s *spawnpointv1alpha1.GameBuildStatus) {
		s.Phase = spawnpointv1alpha1.GameBuildPhasePending
		r.setCondition(gb, s, spawnpointv1alpha1.GameBuildConditionDownloaded, metav1.ConditionFalse, reason, msg)
	})
	return ctrl.Result{RequeueAfter: r.Config.waitInterval()}, err
}

// fail moves the build to Failed. related is the Job or snapshot the failure is about.
func (r *GameBuildReconciler) fail(ctx context.Context, gb *spawnpointv1alpha1.GameBuild, related runtime.Object,
	condType, reason, msg string, mutate func(*spawnpointv1alpha1.GameBuildStatus)) (ctrl.Result, error) {
	changed, err := r.patchStatus(ctx, gb, func(s *spawnpointv1alpha1.GameBuildStatus) {
		if mutate != nil {
			mutate(s)
		}
		s.Phase = spawnpointv1alpha1.GameBuildPhaseFailed
		if s.FinishedAt == nil {
			now := metav1.Now()
			s.FinishedAt = &now
		}
		r.setCondition(gb, s, condType, metav1.ConditionFalse, reason, msg)
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		logf.FromContext(ctx).Info("GameBuild failed", "reason", reason, "message", msg)
		r.Recorder.Eventf(gb, related, corev1.EventTypeWarning, EventBuildFailed, "Build", "%s: %s", reason, msg)
	}
	return ctrl.Result{}, nil
}

// patchStatus applies mutate to the status and patches the status subresource if anything changed.
// The patch carries the resourceVersion, so a stale copy of the GameBuild yields a conflict instead
// of overwriting newer status. On success gb holds the new state.
func (r *GameBuildReconciler) patchStatus(ctx context.Context, gb *spawnpointv1alpha1.GameBuild,
	mutate func(*spawnpointv1alpha1.GameBuildStatus)) (bool, error) {
	before := gb.DeepCopy()
	mutate(&gb.Status)
	gb.Status.ObservedGeneration = gb.Generation
	if equality.Semantic.DeepEqual(before.Status, gb.Status) {
		return false, nil
	}
	if err := r.Status().Patch(ctx, gb, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		gb.Status = before.Status
		return false, err
	}
	observeBuildPhase(&before.Status, &gb.Status, time.Now())
	return true, nil
}

func (r *GameBuildReconciler) setCondition(gb *spawnpointv1alpha1.GameBuild, s *spawnpointv1alpha1.GameBuildStatus,
	condType string, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&s.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: gb.Generation,
	})
}

func setStartedAt(s *spawnpointv1alpha1.GameBuildStatus, job *batchv1.Job) {
	if s.StartedAt != nil {
		return
	}
	t := job.CreationTimestamp
	if t.IsZero() {
		t = metav1.Now()
	}
	s.StartedAt = &t
}

// SetupWithManager sets up the controller with the Manager.
func (r *GameBuildReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&spawnpointv1alpha1.GameBuild{}).
		Owns(&batchv1.Job{}).
		// Snapshots have no owner reference (spec §6.3); map them back by annotation.
		Watches(&snapshotv1.VolumeSnapshot{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				name := obj.GetAnnotations()[AnnotationGameBuild]
				if name == "" {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}}}
			})).
		Named("gamebuild").
		Complete(r)
}
