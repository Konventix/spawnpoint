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
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	autoscalingv1 "agones.dev/agones/pkg/apis/autoscaling/v1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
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
)

// Condition reasons on ServerTemplate (spec §5.1, §6.2).
const (
	ReasonNewestVerified           = "NewestVerified"
	ReasonPromoted                 = "Promoted"
	ReasonNoVerifiedBuild          = "NoVerifiedBuild"
	ReasonNoPromotedBuild          = "NoPromotedBuild"
	ReasonPromotedBuildNotVerified = "PromotedBuildNotVerified"
	ReasonFleetUpToDate            = "FleetUpToDate"
	ReasonNoActiveBuild            = "NoActiveBuild"
	ReasonFleetConflict            = "FleetConflict"
	ReasonAddressesAssigned        = "AddressesAssigned"
	ReasonPoolExhausted            = "PoolExhausted"
	// ReasonSnapshotMissing (shared with GameBuild) is also used when the active build's snapshot
	// is gone.
)

// Kubernetes event reasons of the template controller.
const (
	EventFleetCreated       = "FleetCreated"
	EventFleetUpdated       = "FleetUpdated"
	EventActiveBuildChanged = "ActiveBuildChanged"
)

// maxListedServices bounds how many Service names a PoolExhausted message lists.
const maxListedServices = 5

// ServerTemplateReconciler reconciles a ServerTemplate: it selects the active GameBuild, keeps an
// Agones Fleet and FleetAutoscaler for it and a LoadBalancer Service per GameServer (spec §6.2).
type ServerTemplateReconciler struct {
	client.Client
	// APIReader reads the entry.sh ConfigMap and the golden PVC (fallback clone size), which are
	// not cached.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  events.EventRecorder
	Config    FleetConfig
	// Now returns the current time. Nil means time.Now; tests override it.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=servertemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=servertemplates/status,verbs=patch
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=servertemplates/finalizers,verbs=update
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=gamebuilds,verbs=get;list;watch
// +kubebuilder:rbac:groups=agones.dev,resources=fleets,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups=agones.dev,resources=gameservers,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=autoscaling.agones.dev,resources=fleetautoscalers,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;create;update
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile selects the active build, brings the Fleet, the FleetAutoscaler and the GameServer
// Services in line with the template and records the outcome in the status. Every step compares
// the desired with the current state first, so running it twice changes nothing.
func (r *ServerTemplateReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	tpl := &spawnpointv1alpha1.ServerTemplate{}
	if err := r.Get(ctx, req.NamespacedName, tpl); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// No finalizer: Fleet and autoscaler go with the template through their owner references, the
	// Services with their GameServers.
	if !tpl.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	res, err := r.reconcile(ctx, tpl)
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		// A stale cache or a concurrent writer; look again with fresh data.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return res, err
}

func (r *ServerTemplateReconciler) reconcile(ctx context.Context, tpl *spawnpointv1alpha1.ServerTemplate) (ctrl.Result, error) {
	builds := &spawnpointv1alpha1.GameBuildList{}
	if err := r.List(ctx, builds, client.InNamespace(tpl.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	sel := selectBuild(tpl, builds.Items)
	status := tpl.Status.DeepCopy()
	status.ActiveBuild = sel.active
	r.setCondition(tpl, status, spawnpointv1alpha1.ServerTemplateConditionBuildSelected, sel.status, sel.reason, sel.message)

	fleet, err := r.reconcileFleet(ctx, tpl, status, findBuild(builds.Items, sel.active))
	if err != nil {
		return ctrl.Result{}, err
	}
	var requeue time.Duration
	if fleet != nil {
		status.FleetRef = fleet.Name
		status.ReadyReplicas = fleet.Status.ReadyReplicas
		status.AllocatedReplicas = fleet.Status.AllocatedReplicas
		if requeue, err = r.reconcileServices(ctx, tpl, status); err != nil {
			return ctrl.Result{}, err
		}
	} else {
		status.FleetRef = ""
		status.ReadyReplicas = 0
		status.AllocatedReplicas = 0
	}

	previous := tpl.Status.ActiveBuild
	changed, err := r.patchStatus(ctx, tpl, status)
	if err != nil {
		return ctrl.Result{}, err
	}
	if changed && previous != tpl.Status.ActiveBuild && tpl.Status.ActiveBuild != "" {
		logf.FromContext(ctx).Info("Active build changed", "from", previous, "to", tpl.Status.ActiveBuild)
		r.Recorder.Eventf(tpl, nil, corev1.EventTypeNormal, EventActiveBuildChanged, "SelectBuild",
			"Active build changed from %q to %q", previous, tpl.Status.ActiveBuild)
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// buildSelection is the outcome of selectBuild.
type buildSelection struct {
	active  string
	status  metav1.ConditionStatus
	reason  string
	message string
}

// selectBuild decides the active build (spec §5.1): with buildPolicy auto the Verified build of
// the template's game with the highest numeric buildId, with manual spec.promotedBuild once it is
// such a build. If the policy yields nothing, the current active build stays.
func selectBuild(tpl *spawnpointv1alpha1.ServerTemplate, builds []spawnpointv1alpha1.GameBuild) buildSelection {
	current := tpl.Status.ActiveBuild
	keep := func(reason, msg string) buildSelection {
		if current != "" {
			msg += fmt.Sprintf("; %s stays active", current)
		}
		return buildSelection{active: current, status: metav1.ConditionFalse, reason: reason, message: msg}
	}
	if tpl.Spec.BuildPolicy == spawnpointv1alpha1.BuildPolicyManual {
		promoted := tpl.Spec.PromotedBuild
		if promoted == "" {
			return keep(ReasonNoPromotedBuild, "buildPolicy is manual and no build is promoted")
		}
		if b := findBuild(builds, promoted); b == nil || !isCandidate(tpl, b) {
			return keep(ReasonPromotedBuildNotVerified,
				fmt.Sprintf("promoted build %s is not a Verified %s build", promoted, tpl.Spec.Game))
		}
		return buildSelection{active: promoted, status: metav1.ConditionTrue, reason: ReasonPromoted,
			message: fmt.Sprintf("promoted build %s is active", promoted)}
	}

	var newest *spawnpointv1alpha1.GameBuild
	for i := range builds {
		b := &builds[i]
		if isCandidate(tpl, b) && (newest == nil || compareBuilds(b, newest) > 0) {
			newest = b
		}
	}
	if newest == nil {
		return keep(ReasonNoVerifiedBuild, fmt.Sprintf("no Verified %s build", tpl.Spec.Game))
	}
	return buildSelection{active: newest.Name, status: metav1.ConditionTrue, reason: ReasonNewestVerified,
		message: fmt.Sprintf("newest Verified build %s (buildid %s) is active", newest.Name, newest.Spec.BuildID)}
}

func isCandidate(tpl *spawnpointv1alpha1.ServerTemplate, b *spawnpointv1alpha1.GameBuild) bool {
	return b.Spec.Game == tpl.Spec.Game && b.Status.Phase == spawnpointv1alpha1.GameBuildPhaseVerified &&
		b.DeletionTimestamp.IsZero()
}

// compareBuilds orders builds by numeric buildId, then by name.
func compareBuilds(a, b *spawnpointv1alpha1.GameBuild) int {
	if c := compareBuildIDs(a.Spec.BuildID, b.Spec.BuildID); c != 0 {
		return c
	}
	return strings.Compare(a.Name, b.Name)
}

// compareBuildIDs compares two decimal build IDs numerically. They have at most 20 digits, more
// than an int64 holds, so they are compared as strings without leading zeros.
func compareBuildIDs(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if c := cmp.Compare(len(a), len(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func findBuild(builds []spawnpointv1alpha1.GameBuild, name string) *spawnpointv1alpha1.GameBuild {
	if name == "" {
		return nil
	}
	for i := range builds {
		if builds[i].Name == name {
			return &builds[i]
		}
	}
	return nil
}

// reconcileFleet creates or updates the Fleet and the FleetAutoscaler for the active build and
// sets the Ready condition. It returns the template's Fleet, or nil if there is none or it belongs
// to someone else.
func (r *ServerTemplateReconciler) reconcileFleet(ctx context.Context, tpl *spawnpointv1alpha1.ServerTemplate,
	status *spawnpointv1alpha1.ServerTemplateStatus, gb *spawnpointv1alpha1.GameBuild) (*agonesv1.Fleet, error) {
	log := logf.FromContext(ctx)
	ready := func(s metav1.ConditionStatus, reason, msg string) {
		r.setCondition(tpl, status, spawnpointv1alpha1.ServerTemplateConditionReady, s, reason, msg)
	}

	existing := &agonesv1.Fleet{}
	err := r.Get(ctx, types.NamespacedName{Namespace: tpl.Namespace, Name: tpl.Name}, existing)
	switch {
	case apierrors.IsNotFound(err):
		existing = nil
	case err != nil:
		return nil, err
	case !metav1.IsControlledBy(existing, tpl):
		ready(metav1.ConditionFalse, ReasonFleetConflict,
			fmt.Sprintf("fleet %s exists but does not belong to this template", tpl.Name))
		return nil, nil
	}

	if status.ActiveBuild == "" {
		ready(metav1.ConditionFalse, ReasonNoActiveBuild, "no active build, see condition BuildSelected")
		return existing, nil
	}
	build, msg, err := r.activeBuild(ctx, tpl, gb, status.ActiveBuild)
	if err != nil {
		return nil, err
	}
	if build == nil {
		ready(metav1.ConditionFalse, ReasonSnapshotMissing, msg+"; fleet left unchanged")
		return existing, nil
	}
	if err := ensureEntryConfigMap(ctx, r.Client, r.APIReader, tpl.Namespace); err != nil {
		return nil, err
	}

	want := newFleet(tpl, *build, r.Config)
	if existing == nil {
		if err := controllerutil.SetControllerReference(tpl, want, r.Scheme); err != nil {
			return nil, err
		}
		if err := r.Create(ctx, want); err != nil {
			return nil, err
		}
		log.Info("Created Fleet", "fleet", want.Name, "build", build.name, "snapshot", build.snapshotName)
		r.Recorder.Eventf(tpl, want, corev1.EventTypeNormal, EventFleetCreated, "CreateFleet",
			"Created fleet %s for build %s", want.Name, build.name)
		existing = want
	} else if existing.Annotations[AnnotationSpecHash] != want.Annotations[AnnotationSpecHash] ||
		(bufferSize(tpl) == 0 && existing.Spec.Replicas != 0) {
		oldBuild := existing.Spec.Template.Labels[spawnpointv1alpha1.LabelGameBuild]
		replicas := existing.Spec.Replicas
		if bufferSize(tpl) == 0 {
			// No autoscaler: no warm servers. Allocated ones stay until they are released.
			replicas = 0
		}
		existing.Spec = want.Spec
		existing.Spec.Replicas = replicas
		if existing.Labels == nil {
			existing.Labels = map[string]string{}
		}
		maps.Copy(existing.Labels, want.Labels)
		if existing.Annotations == nil {
			existing.Annotations = map[string]string{}
		}
		existing.Annotations[AnnotationSpecHash] = want.Annotations[AnnotationSpecHash]
		if err := r.Update(ctx, existing); err != nil {
			return nil, err
		}
		log.Info("Updated Fleet", "fleet", existing.Name, "fromBuild", oldBuild, "toBuild", build.name)
		r.Recorder.Eventf(tpl, existing, corev1.EventTypeNormal, EventFleetUpdated, "UpdateFleet",
			"Updated fleet %s (build %s -> %s)", existing.Name, oldBuild, build.name)
	}
	if err := r.reconcileAutoscaler(ctx, tpl); err != nil {
		return nil, err
	}
	ready(metav1.ConditionTrue, ReasonFleetUpToDate,
		fmt.Sprintf("fleet %s runs build %s from snapshot %s", existing.Name, build.name, build.snapshotName))
	return existing, nil
}

// activeBuild collects what the Fleet needs about the active build. It returns nil and a reason
// if the build or its snapshot is gone.
func (r *ServerTemplateReconciler) activeBuild(ctx context.Context, tpl *spawnpointv1alpha1.ServerTemplate,
	gb *spawnpointv1alpha1.GameBuild, name string) (*activeBuildInfo, string, error) {
	if gb == nil {
		return nil, fmt.Sprintf("active build %s does not exist", name), nil
	}
	if gb.Status.SnapshotName == "" {
		return nil, fmt.Sprintf("active build %s has no snapshot", name), nil
	}
	snap := &snapshotv1.VolumeSnapshot{}
	err := r.Get(ctx, types.NamespacedName{Namespace: tpl.Namespace, Name: gb.Status.SnapshotName}, snap)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Sprintf("volume snapshot %s of active build %s does not exist", gb.Status.SnapshotName, name), nil
	}
	if err != nil {
		return nil, "", err
	}
	size, err := snapshotCloneSize(ctx, r.APIReader, snap, r.Config.GoldenPVC)
	if err != nil {
		return nil, "", err
	}
	return &activeBuildInfo{name: gb.Name, appID: gb.Spec.SteamAppID, snapshotName: snap.Name, cloneSize: size}, "", nil
}

// reconcileAutoscaler keeps a Buffer FleetAutoscaler while bufferSize > 0 and removes it at 0.
func (r *ServerTemplateReconciler) reconcileAutoscaler(ctx context.Context, tpl *spawnpointv1alpha1.ServerTemplate) error {
	log := logf.FromContext(ctx)
	existing := &autoscalingv1.FleetAutoscaler{}
	err := r.Get(ctx, types.NamespacedName{Namespace: tpl.Namespace, Name: tpl.Name}, existing)
	switch {
	case apierrors.IsNotFound(err):
		existing = nil
	case err != nil:
		return err
	case !metav1.IsControlledBy(existing, tpl):
		// Never touch a foreign autoscaler; the Ready condition does not depend on it.
		log.Info("FleetAutoscaler exists but does not belong to the template", "fleetautoscaler", existing.Name)
		return nil
	}

	if bufferSize(tpl) == 0 {
		if existing == nil {
			return nil
		}
		if err := r.Delete(ctx, existing, client.Preconditions{UID: new(existing.UID)}); client.IgnoreNotFound(err) != nil {
			return err
		}
		log.Info("Deleted FleetAutoscaler, bufferSize is 0", "fleetautoscaler", existing.Name)
		return nil
	}
	want := newFleetAutoscaler(tpl, r.Config)
	if existing == nil {
		if err := controllerutil.SetControllerReference(tpl, want, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, want); err != nil {
			return err
		}
		log.Info("Created FleetAutoscaler", "fleetautoscaler", want.Name, "bufferSize", bufferSize(tpl))
		return nil
	}
	if existing.Annotations[AnnotationSpecHash] == want.Annotations[AnnotationSpecHash] {
		return nil
	}
	existing.Spec = want.Spec
	if existing.Annotations == nil {
		existing.Annotations = map[string]string{}
	}
	existing.Annotations[AnnotationSpecHash] = want.Annotations[AnnotationSpecHash]
	if err := r.Update(ctx, existing); err != nil {
		return err
	}
	log.Info("Updated FleetAutoscaler", "fleetautoscaler", existing.Name, "bufferSize", bufferSize(tpl))
	return nil
}

// reconcileServices ensures a LoadBalancer Service per GameServer of the Fleet, copies the
// assigned IPs to the GameServers and sets PoolExhausted. It returns when to look again for
// Services still waiting for an IP.
func (r *ServerTemplateReconciler) reconcileServices(ctx context.Context, tpl *spawnpointv1alpha1.ServerTemplate,
	status *spawnpointv1alpha1.ServerTemplateStatus) (time.Duration, error) {
	gameServers := &agonesv1.GameServerList{}
	if err := r.List(ctx, gameServers, client.InNamespace(tpl.Namespace),
		client.MatchingLabels{agonesv1.FleetNameLabel: tpl.Name}); err != nil {
		return 0, err
	}
	services := &corev1.ServiceList{}
	if err := r.List(ctx, services, client.InNamespace(tpl.Namespace),
		client.MatchingLabels{spawnpointv1alpha1.LabelTemplate: tpl.Name, LabelComponent: ComponentGameServerService}); err != nil {
		return 0, err
	}
	byName := map[string]*corev1.Service{}
	for i := range services.Items {
		byName[services.Items[i].Name] = &services.Items[i]
	}

	for i := range gameServers.Items {
		gs := &gameServers.Items[i]
		if !gs.DeletionTimestamp.IsZero() {
			continue
		}
		svc, err := r.ensureService(ctx, tpl, gs, byName[gameServerServiceName(gs.Name)])
		if err != nil {
			return 0, err
		}
		if svc == nil {
			continue
		}
		byName[svc.Name] = svc
		if err := r.publishAddress(ctx, gs, serviceIP(svc)); err != nil {
			return 0, err
		}
	}

	now := r.now()
	var overdue []string
	var next time.Duration
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		svc := byName[name]
		if !svc.DeletionTimestamp.IsZero() || serviceIP(svc) != "" {
			continue
		}
		deadline := svc.CreationTimestamp.Add(r.Config.ServiceIPTimeout)
		if wait := deadline.Sub(now); wait > 0 {
			if next == 0 || wait < next {
				next = wait
			}
			continue
		}
		overdue = append(overdue, svc.Name)
	}
	if len(overdue) > 0 {
		listed := overdue[:min(len(overdue), maxListedServices)]
		r.setCondition(tpl, status, spawnpointv1alpha1.ServerTemplateConditionPoolExhausted, metav1.ConditionTrue, ReasonPoolExhausted,
			fmt.Sprintf("%d service(s) got no IP from MetalLB pool %s within %s: %s", len(overdue), r.Config.AddressPool,
				r.Config.ServiceIPTimeout, strings.Join(listed, ", ")))
		// Look again while waiting, an address may come free.
		if next == 0 {
			next = r.Config.ServiceIPTimeout
		}
	} else {
		r.setCondition(tpl, status, spawnpointv1alpha1.ServerTemplateConditionPoolExhausted, metav1.ConditionFalse, ReasonAddressesAssigned,
			fmt.Sprintf("every service got an IP from MetalLB pool %s in time", r.Config.AddressPool))
	}
	if next > 0 {
		next += time.Second
	}
	return next, nil
}

// ensureService creates the Service of a GameServer or resets drifted fields. svc is the current
// Service from the list, or nil. It returns nil if a foreign Service holds the name.
func (r *ServerTemplateReconciler) ensureService(ctx context.Context, tpl *spawnpointv1alpha1.ServerTemplate,
	gs *agonesv1.GameServer, svc *corev1.Service) (*corev1.Service, error) {
	log := logf.FromContext(ctx)
	want := newGameServerService(tpl, gs, r.Config.AddressPool)
	if svc == nil {
		// Not in the list (which only holds our Services by label): it may still exist unlabelled.
		existing := &corev1.Service{}
		err := r.Get(ctx, client.ObjectKeyFromObject(want), existing)
		switch {
		case apierrors.IsNotFound(err):
			if err := controllerutil.SetOwnerReference(gs, want, r.Scheme); err != nil {
				return nil, err
			}
			if err := r.Create(ctx, want); err != nil {
				return nil, err
			}
			log.Info("Created Service for GameServer", "service", want.Name, "gameserver", gs.Name)
			return want, nil
		case err != nil:
			return nil, err
		}
		svc = existing
	}
	if !isOwnedBy(svc, gs) {
		log.Info("Service exists but does not belong to the GameServer", "service", svc.Name, "gameserver", gs.Name)
		return nil, nil
	}
	if !serviceDrifted(svc, want) {
		return svc, nil
	}
	if svc.Labels == nil {
		svc.Labels = map[string]string{}
	}
	maps.Copy(svc.Labels, want.Labels)
	if svc.Annotations == nil {
		svc.Annotations = map[string]string{}
	}
	maps.Copy(svc.Annotations, want.Annotations)
	svc.Spec.Type = want.Spec.Type
	svc.Spec.ExternalTrafficPolicy = want.Spec.ExternalTrafficPolicy
	svc.Spec.Selector = want.Spec.Selector
	svc.Spec.Ports = want.Spec.Ports
	if err := r.Update(ctx, svc); err != nil {
		return nil, err
	}
	log.Info("Updated Service for GameServer", "service", svc.Name, "gameserver", gs.Name)
	return svc, nil
}

func isOwnedBy(obj client.Object, owner client.Object) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID == owner.GetUID() {
			return true
		}
	}
	return false
}

// serviceDrifted reports whether a Service differs from the desired one in a field the controller
// owns. Node ports and cluster IPs are assigned by the API server and ignored.
func serviceDrifted(have, want *corev1.Service) bool {
	for k, v := range want.Labels {
		if have.Labels[k] != v {
			return true
		}
	}
	if have.Annotations[AnnotationMetalLBPool] != want.Annotations[AnnotationMetalLBPool] ||
		have.Spec.Type != want.Spec.Type ||
		have.Spec.ExternalTrafficPolicy != want.Spec.ExternalTrafficPolicy ||
		!equality.Semantic.DeepEqual(have.Spec.Selector, want.Spec.Selector) ||
		len(have.Spec.Ports) != len(want.Spec.Ports) {
		return true
	}
	for i, p := range want.Spec.Ports {
		h := have.Spec.Ports[i]
		if h.Name != p.Name || h.Port != p.Port || h.Protocol != p.Protocol || h.TargetPort != p.TargetPort {
			return true
		}
	}
	return false
}

// publishAddress writes the Service IP as annotation to the GameServer, where the sidecar picks it
// up (spec §6.2, §9).
func (r *ServerTemplateReconciler) publishAddress(ctx context.Context, gs *agonesv1.GameServer, ip string) error {
	if ip == "" || gs.Annotations[spawnpointv1alpha1.AnnotationPublicAddress] == ip {
		return nil
	}
	patch := client.MergeFrom(gs.DeepCopy())
	if gs.Annotations == nil {
		gs.Annotations = map[string]string{}
	}
	gs.Annotations[spawnpointv1alpha1.AnnotationPublicAddress] = ip
	if err := r.Patch(ctx, gs, patch); err != nil {
		return client.IgnoreNotFound(err)
	}
	logf.FromContext(ctx).Info("Published public address on GameServer", "gameserver", gs.Name, "address", ip)
	return nil
}

// patchStatus writes status to the status subresource if it differs. The patch carries the
// resourceVersion, so a stale copy yields a conflict instead of overwriting newer status. On
// success tpl holds the new status.
func (r *ServerTemplateReconciler) patchStatus(ctx context.Context, tpl *spawnpointv1alpha1.ServerTemplate,
	status *spawnpointv1alpha1.ServerTemplateStatus) (bool, error) {
	status.ObservedGeneration = tpl.Generation
	if equality.Semantic.DeepEqual(tpl.Status, *status) {
		return false, nil
	}
	before := tpl.DeepCopy()
	tpl.Status = *status
	if err := r.Status().Patch(ctx, tpl, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		tpl.Status = before.Status
		return false, err
	}
	return true, nil
}

func (r *ServerTemplateReconciler) setCondition(tpl *spawnpointv1alpha1.ServerTemplate, s *spawnpointv1alpha1.ServerTemplateStatus,
	condType string, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&s.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: tpl.Generation,
	})
}

func (r *ServerTemplateReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager sets up the controller with the Manager.
func (r *ServerTemplateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&spawnpointv1alpha1.ServerTemplate{}).
		Owns(&agonesv1.Fleet{}).
		Owns(&autoscalingv1.FleetAutoscaler{}).
		// A build changing phase may change the active build of every template of its game.
		Watches(&spawnpointv1alpha1.GameBuild{}, handler.EnqueueRequestsFromMapFunc(r.templatesForBuild)).
		// GameServers carry their Fleet's name, which is the template's name.
		Watches(&agonesv1.GameServer{}, handler.EnqueueRequestsFromMapFunc(byLabel(agonesv1.FleetNameLabel))).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(byLabel(spawnpointv1alpha1.LabelTemplate))).
		Named("servertemplate").
		Complete(r)
}

func (r *ServerTemplateReconciler) templatesForBuild(ctx context.Context, obj client.Object) []reconcile.Request {
	gb, ok := obj.(*spawnpointv1alpha1.GameBuild)
	if !ok {
		return nil
	}
	templates := &spawnpointv1alpha1.ServerTemplateList{}
	if err := r.List(ctx, templates, client.InNamespace(gb.Namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list ServerTemplates for a GameBuild", "gamebuild", gb.Name)
		return nil
	}
	var out []reconcile.Request
	for _, t := range templates.Items {
		if t.Spec.Game == gb.Spec.Game {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&t)})
		}
	}
	return out
}

// byLabel maps an object to the template named by one of its labels.
func byLabel(label string) handler.MapFunc {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		name := obj.GetLabels()[label]
		if name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}}}
	}
}
