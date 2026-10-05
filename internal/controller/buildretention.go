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
	"slices"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

// Defaults of --build-retention-keep and --build-retention-grace (spec §8 "Retention").
const (
	DefaultBuildRetentionKeep  = 3
	DefaultBuildRetentionGrace = 24 * time.Hour
)

// buildRetentionInterval is how often the retention looks at a game even if nothing changed: a
// GameServer that went away may free an old build, and GameServers are not watched for it.
const buildRetentionInterval = time.Hour

// EventBuildDeleted is the Kubernetes event on a GameBuild the retention deleted.
const EventBuildDeleted = "BuildDeleted"

// kindVolumeSnapshot is the dataSource kind of a clone of a build snapshot.
const kindVolumeSnapshot = "VolumeSnapshot"

// buildsDeleted is spawnpoint_builds_deleted_total{game,phase} (spec §13): GameBuilds (with their
// snapshot) the retention deleted.
var buildsDeleted = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "spawnpoint_builds_deleted_total",
	Help: "GameBuilds the build retention deleted together with their VolumeSnapshot, by game and phase.",
}, []string{metricLabelGame, metricLabelPhase})

func init() {
	metrics.Registry.MustRegister(buildsDeleted)
}

// BuildRetentionReconciler deletes old GameBuilds and their VolumeSnapshots (spec §8 "Retention").
// It reconciles one game at a time: the request's name is the game (spec.game), not a GameBuild.
// Kept are, per game, the Keep newest Verified builds, the newest build of any phase (the version
// watcher would only create it again), every build that is a template's status.activeBuild or
// spec.promotedBuild and every build a GameServer still runs (label spawnpoint.sxcs.de/gamebuild or
// a clone of its snapshot). Of the rest, Verified and Failed builds go once Grace has passed since
// status.finishedAt; builds in progress never.
type BuildRetentionReconciler struct {
	client.Client
	// APIReader re-reads the ServerTemplates past the cache right before a build is deleted, so a
	// build promoted since the cache read is not deleted (spec §8 "Retention"). Nil means Client.
	APIReader client.Reader
	Recorder  events.EventRecorder
	// Keep is how many Verified builds per game stay regardless of age. 0 disables the retention.
	Keep int
	// Grace is how long a finished build stays after status.finishedAt before it may go.
	Grace time.Duration
	// Now returns the current time. Nil means time.Now; tests override it.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=gamebuilds,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=servertemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=agones.dev,resources=gameservers,verbs=get;list;watch
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile deletes the GameBuilds of one game the retention no longer keeps. It only deletes, so
// running it twice deletes nothing more; it looks again after buildRetentionInterval or when the
// next build passes its grace period, whichever comes first.
func (r *BuildRetentionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Keep <= 0 {
		return ctrl.Result{}, nil
	}
	log := logf.FromContext(ctx).WithValues("game", req.Name)
	game := spawnpointv1alpha1.Game(req.Name)
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}

	all := &spawnpointv1alpha1.GameBuildList{}
	if err := r.List(ctx, all, client.InNamespace(req.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	var builds []*spawnpointv1alpha1.GameBuild
	for i := range all.Items {
		if b := &all.Items[i]; b.Spec.Game == game && b.DeletionTimestamp.IsZero() {
			builds = append(builds, b)
		}
	}
	if len(builds) == 0 {
		return ctrl.Result{}, nil
	}
	keep, snapshotsInUse, err := r.referenced(ctx, req.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Newest first, as the template controller orders candidates (spec §5.1).
	slices.SortFunc(builds, func(a, b *spawnpointv1alpha1.GameBuild) int { return compareBuilds(b, a) })
	keep[builds[0].Name] = "newest build of the game"
	verified := 0
	for _, b := range builds {
		if b.Status.Phase == spawnpointv1alpha1.GameBuildPhaseVerified {
			if verified++; verified <= r.Keep {
				keep[b.Name] = fmt.Sprintf("one of the %d newest Verified builds", r.Keep)
			}
		}
	}

	requeue := buildRetentionInterval
	for _, b := range builds {
		if b.Status.Phase != spawnpointv1alpha1.GameBuildPhaseVerified && b.Status.Phase != spawnpointv1alpha1.GameBuildPhaseFailed {
			continue // still in progress
		}
		if _, ok := keep[b.Name]; ok || snapshotsInUse[buildSnapshotName(b)] {
			continue
		}
		finished := b.CreationTimestamp.Time
		if b.Status.FinishedAt != nil {
			finished = b.Status.FinishedAt.Time
		}
		if wait := finished.Add(r.Grace).Sub(now); wait > 0 {
			requeue = min(requeue, wait)
			continue
		}
		if why, err := r.templateReference(ctx, b); err != nil {
			return ctrl.Result{}, err
		} else if why != "" {
			log.V(1).Info("Keeping GameBuild referenced since the cache read", "gamebuild", b.Name, "reason", why)
			continue
		}
		if err := r.deleteBuild(ctx, b); err != nil {
			if apierrors.IsConflict(err) {
				// The build changed since the cache read; decide again with fresh data.
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, err
		}
		log.Info("Deleted GameBuild by retention", "gamebuild", b.Name, "phase", b.Status.Phase,
			"buildId", b.Spec.BuildID, "finishedAt", finished, "keep", r.Keep, "grace", r.Grace)
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// referenced returns the GameBuild names templates and GameServers refer to, and the snapshots
// the volumes of GameServers are cloned from.
func (r *BuildRetentionReconciler) referenced(ctx context.Context, ns string) (map[string]string, map[string]bool, error) {
	keep := map[string]string{}
	templates := &spawnpointv1alpha1.ServerTemplateList{}
	if err := r.List(ctx, templates, client.InNamespace(ns)); err != nil {
		return nil, nil, err
	}
	for _, t := range templates.Items {
		if t.Status.ActiveBuild != "" {
			keep[t.Status.ActiveBuild] = "active build of template " + t.Name
		}
		if t.Spec.PromotedBuild != "" {
			keep[t.Spec.PromotedBuild] = "promoted build of template " + t.Name
		}
	}
	servers := &agonesv1.GameServerList{}
	if err := r.List(ctx, servers, client.InNamespace(ns)); err != nil {
		return nil, nil, err
	}
	snapshots := map[string]bool{}
	for _, gs := range servers.Items {
		if name := gs.Labels[spawnpointv1alpha1.LabelGameBuild]; name != "" {
			keep[name] = "run by GameServer " + gs.Name
		}
		for _, v := range gs.Spec.Template.Spec.Volumes {
			if v.Ephemeral == nil || v.Ephemeral.VolumeClaimTemplate == nil {
				continue
			}
			if ds := v.Ephemeral.VolumeClaimTemplate.Spec.DataSource; ds != nil && ds.Kind == kindVolumeSnapshot {
				snapshots[ds.Name] = true
			}
		}
	}
	return keep, snapshots, nil
}

// templateReference re-reads the ServerTemplates past the cache and returns why one still refers
// to b (active or promoted build), or "" if none does. The cache read in referenced may predate a
// promotion (PUT /v1/templates/{name}/build); deleting the snapshot of a build that has just been
// promoted would break the template.
func (r *BuildRetentionReconciler) templateReference(ctx context.Context, b *spawnpointv1alpha1.GameBuild) (string, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	templates := &spawnpointv1alpha1.ServerTemplateList{}
	if err := reader.List(ctx, templates, client.InNamespace(b.Namespace)); err != nil {
		return "", err
	}
	for _, t := range templates.Items {
		switch b.Name {
		case t.Status.ActiveBuild:
			return "active build of template " + t.Name, nil
		case t.Spec.PromotedBuild:
			return "promoted build of template " + t.Name, nil
		}
	}
	return "", nil
}

// buildSnapshotName is the VolumeSnapshot of a build: status.snapshotName, or the build's name
// (the snapshot may exist before the status names it, spec §6.3).
func buildSnapshotName(b *spawnpointv1alpha1.GameBuild) string {
	if b.Status.SnapshotName != "" {
		return b.Status.SnapshotName
	}
	return b.Name
}

// deleteBuild deletes the build's VolumeSnapshot, then the build. Snapshot first: should the
// second step fail, the build is still there and the next run deletes it, so no snapshot is ever
// left without its GameBuild. A snapshot of the same name that another GameBuild or someone else
// created (annotation spawnpoint.sxcs.de/gamebuild differs) is left alone. Deleting a snapshot is
// safe for running clones on ceph-csi 3.17 (spec §8 "Snapshot-Löschung geprüft").
func (r *BuildRetentionReconciler) deleteBuild(ctx context.Context, b *spawnpointv1alpha1.GameBuild) error {
	snap := &snapshotv1.VolumeSnapshot{}
	snapName := buildSnapshotName(b)
	var related *snapshotv1.VolumeSnapshot
	switch err := r.Get(ctx, types.NamespacedName{Namespace: b.Namespace, Name: snapName}, snap); {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	case snap.Annotations[AnnotationGameBuild] != b.Name:
		logf.FromContext(ctx).Info("Leaving a VolumeSnapshot of the same name that is not the build's",
			"gamebuild", b.Name, "volumesnapshot", snapName)
	case !snap.DeletionTimestamp.IsZero():
		related = snap
	default:
		if err := r.Delete(ctx, snap, client.Preconditions{UID: &snap.UID}); client.IgnoreNotFound(err) != nil {
			return err
		}
		related = snap
	}
	// The preconditions keep a build that changed since the cache read (or was recreated under the
	// same name) from being deleted on stale data.
	if err := r.Delete(ctx, b, client.Preconditions{UID: &b.UID, ResourceVersion: &b.ResourceVersion}); err != nil {
		return client.IgnoreNotFound(err)
	}
	buildsDeleted.WithLabelValues(string(b.Spec.Game), string(b.Status.Phase)).Inc()
	note := fmt.Sprintf("deleted by retention (keep %d newest Verified, grace %s)", r.Keep, r.Grace)
	if related != nil {
		note += ", with VolumeSnapshot " + snapName
		r.Recorder.Eventf(b, related, corev1.EventTypeNormal, EventBuildDeleted, "Retention", "%s", note)
	} else {
		r.Recorder.Eventf(b, nil, corev1.EventTypeNormal, EventBuildDeleted, "Retention", "%s", note)
	}
	return nil
}

// SetupWithManager sets up the retention controller. Every change of a GameBuild or a
// ServerTemplate enqueues its game.
func (r *BuildRetentionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("buildretention").
		Watches(&spawnpointv1alpha1.GameBuild{}, handler.EnqueueRequestsFromMapFunc(byGame)).
		Watches(&spawnpointv1alpha1.ServerTemplate{}, handler.EnqueueRequestsFromMapFunc(byGame)).
		Complete(r)
}

// byGame maps a GameBuild or ServerTemplate to the retention request of its game.
func byGame(_ context.Context, obj client.Object) []reconcile.Request {
	var game spawnpointv1alpha1.Game
	switch o := obj.(type) {
	case *spawnpointv1alpha1.GameBuild:
		game = o.Spec.Game
	case *spawnpointv1alpha1.ServerTemplate:
		game = o.Spec.Game
	}
	if game == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: string(game)}}}
}
