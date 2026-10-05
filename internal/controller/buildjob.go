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
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

const (
	// LabelGameBuild names the GameBuild a build Job, its pods and its VolumeSnapshot belong to.
	LabelGameBuild = "spawnpoint.sxcs.de/gamebuild"
	// LabelComponent marks build Jobs so the controller can find all of them in the namespace.
	LabelComponent = "app.kubernetes.io/component"
	// ComponentBuild is the LabelComponent value of build Jobs and their pods.
	ComponentBuild = "gamebuild"
	labelName      = "app.kubernetes.io/name"
	labelManagedBy = "app.kubernetes.io/managed-by"
	appName        = "spawnpoint"

	// buildContainer is the name of the build Job's only container.
	buildContainer = "build"
	// installDir is where the golden PVC is mounted in the build pod. It matches STEAMAPPDIR of
	// the joedwards32/cs2 image, so the server pods find the files at the same path.
	installDir = "/home/steam/cs2-dedicated"
	// exitBuildIDMismatch is the build container's exit code when Steam installed another build
	// than requested. The Job's podFailurePolicy fails the Job on it without retrying.
	exitBuildIDMismatch = 3
	// buildBackoffLimit is the number of retries for transient download failures.
	buildBackoffLimit = 2

	maxLabelValue = validation.LabelValueMaxLength
	jobNameSuffix = "-build"
)

// buildJobName returns the deterministic name of the build Job of a GameBuild: "<name>-build".
// Longer names are shortened with a hash so the name stays a valid label value (the Job controller
// puts it into the batch.kubernetes.io/job-name label of the pods).
func buildJobName(gameBuildName string) string {
	return childName(gameBuildName, jobNameSuffix)
}

// childName returns "<gameBuildName><suffix>", shortened with a hash of gameBuildName if it would
// be longer than a label value.
func childName(gameBuildName, suffix string) string {
	name := gameBuildName + suffix
	if len(name) <= maxLabelValue {
		return name
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(gameBuildName))
	hash := fmt.Sprintf("%08x", h.Sum32())
	prefix := strings.TrimRight(gameBuildName[:maxLabelValue-len(suffix)-len(hash)-1], "-.")
	return prefix + "-" + hash + suffix
}

// buildLabels returns the labels for the build Job, its pods and the VolumeSnapshot.
func buildLabels(gb *spawnpointv1alpha1.GameBuild) map[string]string {
	return gameBuildLabels(gb, ComponentBuild)
}

// gameBuildLabels returns the labels of a child object of a GameBuild.
func gameBuildLabels(gb *spawnpointv1alpha1.GameBuild, component string) map[string]string {
	labels := map[string]string{
		labelName:      appName,
		labelManagedBy: appName,
		LabelComponent: component,
	}
	if len(validation.IsValidLabelValue(gb.Name)) == 0 {
		labels[LabelGameBuild] = gb.Name
	}
	return labels
}

// defaultDownloadScript runs steamcmd from the joedwards32/cs2 image. "-beta public" selects the
// default branch, as the image's own entry.sh does.
const defaultDownloadScript = `bash "$STEAMCMDDIR/steamcmd.sh" +force_install_dir "$SPAWNPOINT_INSTALL_DIR" \
  +@bClientTryRequestManifestWithoutCode 1 +login anonymous \
  +app_update "$SPAWNPOINT_APP_ID" -beta "$SPAWNPOINT_BRANCH" validate +quit`

// buildScript wraps the download step: it runs it in a subshell, then checks the installed buildid
// in the app manifest. Failures write a one-line reason to the termination message, which the
// controller copies into the GameBuild condition. Exit codes: download failure 1 (retried by the
// Job), missing manifest 1 (retried), buildid mismatch 3 (fails the Job at once).
func buildScript(download string) string {
	return `set -u
report() {
  echo "$1" >"${SPAWNPOINT_TERMINATION_LOG:-/dev/termination-log}" 2>/dev/null || true
  echo "$1"
}
fail() {
  report "$1" >&2
  exit "$2"
}
( set -e
` + download + `
)
rc=$?
[ "$rc" -eq 0 ] || fail "download step failed with exit code $rc" 1
manifest="$SPAWNPOINT_INSTALL_DIR/steamapps/appmanifest_${SPAWNPOINT_APP_ID}.acf"
[ -f "$manifest" ] || fail "app manifest $manifest not found after download" 1
installed="$(sed -n 's/^[[:space:]]*"buildid"[[:space:]]*"\([0-9]*\)".*$/\1/p' "$manifest" | head -n 1)"
if [ "$installed" != "$SPAWNPOINT_BUILD_ID" ]; then
  fail "installed buildid ${installed:-none} does not match requested buildid $SPAWNPOINT_BUILD_ID (Steam has moved on to another build)" ` + strconv.Itoa(exitBuildIDMismatch) + `
fi
report "buildid $installed installed"
`
}

// newBuildJob returns the build Job for a GameBuild. The caller sets the controller reference.
func newBuildJob(gb *spawnpointv1alpha1.GameBuild, cfg BuildConfig) *batchv1.Job {
	download := cfg.DownloadScript
	if download == "" {
		download = defaultDownloadScript
	}
	branch := gb.Spec.Branch
	if branch == "" {
		branch = "public"
	}
	labels := buildLabels(gb)
	uid := int64(1000)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      buildJobName(gb.Name),
			Namespace: gb.Namespace,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptr.To[int32](buildBackoffLimit),
			ActiveDeadlineSeconds: new(int64(cfg.JobDeadline.Seconds())),
			PodFailurePolicy: &batchv1.PodFailurePolicy{
				Rules: []batchv1.PodFailurePolicyRule{
					{
						Action: batchv1.PodFailurePolicyActionFailJob,
						OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{
							ContainerName: new(buildContainer),
							Operator:      batchv1.PodFailurePolicyOnExitCodesOpIn,
							Values:        []int32{exitBuildIDMismatch},
						},
					},
					{
						// Evictions and preemptions do not count against backoffLimit.
						Action: batchv1.PodFailurePolicyActionIgnore,
						OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{
							{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue},
						},
					},
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: new(false),
					NodeSelector:                 cfg.NodeSelector,
					Tolerations:                  cfg.Tolerations,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsUser:           &uid,
						RunAsGroup:          &uid,
						FSGroup:             &uid,
						RunAsNonRoot:        new(true),
						FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
						SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:    buildContainer,
						Image:   cfg.SteamCMDImage,
						Command: []string{"sh", "-c", buildScript(download)},
						Env: []corev1.EnvVar{
							{Name: "SPAWNPOINT_APP_ID", Value: strconv.Itoa(int(gb.Spec.SteamAppID))},
							{Name: "SPAWNPOINT_BRANCH", Value: branch},
							{Name: "SPAWNPOINT_BUILD_ID", Value: gb.Spec.BuildID},
							{Name: "SPAWNPOINT_INSTALL_DIR", Value: installDir},
						},
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: new(false),
							Capabilities:             dropAllCapabilities(),
						},
						VolumeMounts: []corev1.VolumeMount{{Name: "game", MountPath: installDir}},
					}},
					Volumes: []corev1.Volume{{
						Name: "game",
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: cfg.GoldenPVC},
						},
					}},
				},
			},
		},
	}
}

// dropAllCapabilities drops every Linux capability of a container.
func dropAllCapabilities() *corev1.Capabilities {
	return &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
}

// newBuildSnapshot returns the VolumeSnapshot of the golden PVC for a GameBuild. It deliberately
// has no owner reference (spec §6.3): deleting a GameBuild must not delete a snapshot that running
// clones may still come from.
func newBuildSnapshot(gb *spawnpointv1alpha1.GameBuild, cfg BuildConfig) *snapshotv1.VolumeSnapshot {
	return &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:        gb.Name,
			Namespace:   gb.Namespace,
			Labels:      buildLabels(gb),
			Annotations: map[string]string{AnnotationGameBuild: gb.Name},
		},
		Spec: snapshotv1.VolumeSnapshotSpec{
			VolumeSnapshotClassName: new(cfg.VolumeSnapshotClass),
			Source: snapshotv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: new(cfg.GoldenPVC),
			},
		},
	}
}

// jobFinished returns the terminal condition type of a Job (Complete or Failed) and that
// condition, or "" while the Job is still running. Kubernetes sets these only after all pods of
// the Job have terminated.
func jobFinished(job *batchv1.Job) (batchv1.JobConditionType, *batchv1.JobCondition) {
	for i := range job.Status.Conditions {
		c := &job.Status.Conditions[i]
		if c.Status != corev1.ConditionTrue {
			continue
		}
		if c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed {
			return c.Type, c
		}
	}
	return "", nil
}

// jobFailedOnBuildIDMismatch reports whether a failed Job was failed by the podFailurePolicy rule
// for the buildid mismatch exit code (the only FailJob rule).
func jobFailedOnBuildIDMismatch(c *batchv1.JobCondition) bool {
	return c != nil && c.Reason == batchv1.JobReasonPodFailurePolicy
}
