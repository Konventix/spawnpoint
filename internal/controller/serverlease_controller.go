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
	"slices"
	"strings"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	allocationv1 "agones.dev/agones/pkg/apis/allocation/v1"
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
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/notify"
)

// Condition reasons on ServerLease (spec §5.2, §6.1).
const (
	ReasonLeasePending        = "Pending"
	ReasonAllocating          = "Allocating"
	ReasonAllocated           = "Allocated"
	ReasonNoCapacity          = "NoCapacity"
	ReasonContention          = "Contention"
	ReasonTemplateNotFound    = "TemplateNotFound"
	ReasonTTLExceedsMax       = "TTLExceedsMax"
	ReasonWaitingForServer    = "WaitingForServer"
	ReasonServerNotReady      = "ServerNotReady"
	ReasonCredentialsConflict = "CredentialsConflict"
	ReasonLeaseReady          = "LeaseReady"
	ReasonGameServerLost      = "GameServerLost"
	ReasonLeaseExpired        = "Expired"
	ReasonLeaseReleased       = "Released"
)

// Kubernetes event reasons of the lease controller. Events never carry credentials.
const (
	EventLeaseReady    = "LeaseReady"
	EventLeaseRenewed  = "LeaseRenewed"
	EventLeaseExpired  = "LeaseExpired"
	EventLeaseReleased = "LeaseReleased"
	EventLeaseFailed   = "LeaseFailed"
	EventTTLCapped     = "TTLCapped"
	// EventWebhookGaveUp: the webhook of a phase was not acknowledged within --webhook-give-up.
	EventWebhookGaveUp = "WebhookGaveUp"
)

// DefaultLeaseRetention is the default of --lease-retention: how long finished leases are kept.
const DefaultLeaseRetention = 72 * time.Hour

const (
	// defaultAllocationDeadline applies if spec.allocationDeadlineSeconds is unset (the CRD
	// defaults it to the same value).
	defaultAllocationDeadline = 300 * time.Second
	// defaultMaxTTLSeconds applies if the template's maxTTLSeconds is unset (the CRD defaults it).
	defaultMaxTTLSeconds = 21600
	// allocationRetryMin and allocationRetryMax bound the wait between allocation attempts.
	allocationRetryMin = time.Second
	allocationRetryMax = 15 * time.Second
	// serverDataTimeout is how long an allocated GameServer may lack its public address annotation
	// or RCON password Secret before the lease fails; serverDataPoll is how often it is checked.
	serverDataTimeout = 60 * time.Second
	serverDataPoll    = 2 * time.Second
	// conflictRetry is the wait after an optimistic-lock conflict or a foreign Secret.
	conflictRetry           = time.Second
	credentialsConflictPoll = 10 * time.Second
	// leaseWorkers is the number of leases reconciled in parallel.
	leaseWorkers = 4
)

// ServerLeaseReconciler reconciles a ServerLease: it allocates a GameServer from the template's
// Fleet, publishes endpoint and credentials, expires the lease after its TTL and cleans up when it
// is deleted (spec §6.1).
type ServerLeaseReconciler struct {
	client.Client
	// APIReader reads GameServers past the cache (no second allocation because of a stale cache)
	// and the credentials Secrets, which are not cached.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  events.EventRecorder
	Allocator Allocator
	// Retention is how long Released, Expired and Failed leases are kept after status.finishedAt
	// before the controller deletes them. 0 keeps them until someone deletes them.
	Retention time.Duration
	// Notifier delivers the lease.* webhooks (spec §7). Nil disables them; then neither the
	// finalizer nor the retention waits for status.notifiedPhase.
	Notifier *notify.Notifier
	// Now returns the current time. Nil means time.Now; tests override it.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=serverleases,verbs=get;list;watch;update;delete
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=serverleases/status,verbs=patch
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=serverleases/finalizers,verbs=update
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=servertemplates,verbs=get
// +kubebuilder:rbac:groups=agones.dev,resources=gameservers,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=allocation.agones.dev,resources=gameserverallocations,verbs=create
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;create;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile moves a lease through Pending, Allocating and Ready as far as it can, expires it at
// status.expiresAt and releases its GameServer and Secret when it is deleted. The status is
// written once at the end; every action first checks whether it already happened, so a lost
// status update or a second run changes nothing.
func (r *ServerLeaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	lease := &spawnpointv1alpha1.ServerLease{}
	if err := r.Get(ctx, req.NamespacedName, lease); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var res ctrl.Result
	var err error
	if lease.DeletionTimestamp.IsZero() {
		res, err = r.reconcile(ctx, lease)
	} else {
		res, err = r.finalize(ctx, lease)
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		// A stale cache or a concurrent writer; look again with fresh data.
		return ctrl.Result{RequeueAfter: conflictRetry}, nil
	}
	return res, err
}

// leaseRun carries one reconcile of a lease: the status being built, what to emit once it is
// written and when to look again.
type leaseRun struct {
	lease *spawnpointv1alpha1.ServerLease
	st    *spawnpointv1alpha1.ServerLeaseStatus
	now   time.Time
	// tpl is the lease's template once loaded; tplLoaded tells a missing template from not loaded.
	tpl       *spawnpointv1alpha1.ServerTemplate
	tplLoaded bool
	events    []leaseEvent
	requeue   time.Duration
	// gs is the lease's GameServer as read live by this run, if any. A cached copy may not show
	// the allocation yet.
	gs *agonesv1.GameServer
	// retentionOver is set when a finished lease has outlived Reconciler.Retention.
	retentionOver bool
	// becameReady is set when this run moved the lease to Ready (allocation duration metric).
	becameReady bool
}

type leaseEvent struct {
	eventType, reason, action, note string
	related                         runtime.Object
}

func (run *leaseRun) event(eventType, reason, action, note string, related runtime.Object) {
	run.events = append(run.events, leaseEvent{eventType: eventType, reason: reason, action: action, note: note, related: related})
}

func (run *leaseRun) requeueAfter(d time.Duration) {
	if d <= 0 {
		d = time.Millisecond
	}
	if run.requeue == 0 || d < run.requeue {
		run.requeue = d
	}
}

func (r *ServerLeaseReconciler) reconcile(ctx context.Context, lease *spawnpointv1alpha1.ServerLease) (ctrl.Result, error) {
	if controllerutil.AddFinalizer(lease, spawnpointv1alpha1.LeaseFinalizer) {
		if err := r.Update(ctx, lease); err != nil {
			return ctrl.Result{}, err
		}
	}
	run := &leaseRun{lease: lease, st: lease.Status.DeepCopy(), now: r.now()}
	if run.st.Phase == "" {
		run.st.Phase = spawnpointv1alpha1.LeasePhasePending
		r.setNotReady(run, ReasonLeasePending, "lease not validated yet",
			ReasonLeasePending, "lease not validated yet")
	}
	for {
		phase := run.st.Phase
		var err error
		switch phase {
		case spawnpointv1alpha1.LeasePhasePending:
			err = r.pending(ctx, run)
		case spawnpointv1alpha1.LeasePhaseAllocating:
			err = r.allocating(ctx, run)
		case spawnpointv1alpha1.LeasePhaseReady:
			err = r.ready(ctx, run)
		default:
			// Released, Expired and Failed are final; they only wait for their retention.
			r.retain(run)
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if run.st.Phase == phase {
			break
		}
	}

	previous := lease.Status.Phase
	changed, err := r.patchStatus(ctx, lease, run.st)
	if err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		if previous != lease.Status.Phase {
			logf.FromContext(ctx).Info("Lease phase changed", "from", previous, "to", lease.Status.Phase,
				"gameserver", lease.Status.GameServerName)
		}
		if run.becameReady {
			allocationDuration.WithLabelValues(lease.Spec.TemplateRef).
				Observe(run.now.Sub(lease.CreationTimestamp.Time).Seconds())
		}
		r.emit(lease, run.events)
	}
	notified, retry, err := r.notify(ctx, lease, run.now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !notified {
		// Also holds back the retention until the final phase is delivered or given up.
		run.requeueAfter(retry)
		return ctrl.Result{RequeueAfter: run.requeue}, nil
	}
	if run.retentionOver {
		if err := r.Delete(ctx, lease, client.Preconditions{UID: &lease.UID}); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		logf.FromContext(ctx).Info("Deleted finished lease after its retention", "phase", lease.Status.Phase,
			"finishedAt", lease.Status.FinishedAt, "retention", r.Retention)
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: run.requeue}, nil
}

// retain schedules the deletion of a finished lease at status.finishedAt + Retention, or marks it
// for deletion now. A finished lease without finishedAt (from before the field existed) gets the
// current time.
func (r *ServerLeaseReconciler) retain(run *leaseRun) {
	if run.st.FinishedAt == nil {
		run.st.FinishedAt = &metav1.Time{Time: run.now}
	}
	if r.Retention <= 0 {
		return
	}
	if wait := run.st.FinishedAt.Add(r.Retention).Sub(run.now); wait > 0 {
		run.requeueAfter(wait)
		return
	}
	run.retentionOver = true
}

// pending validates the lease against its template (spec §6.1 step 1).
func (r *ServerLeaseReconciler) pending(ctx context.Context, run *leaseRun) error {
	tpl, err := r.template(ctx, run)
	if err != nil {
		return err
	}
	if tpl == nil {
		r.fail(run, ReasonTemplateNotFound, fmt.Sprintf("ServerTemplate %s does not exist", run.lease.Spec.TemplateRef), nil)
		return nil
	}
	if limit := maxTTLSeconds(tpl); run.lease.Spec.TTLSeconds > limit {
		r.fail(run, ReasonTTLExceedsMax, fmt.Sprintf("ttlSeconds %d exceeds maxTTLSeconds %d of ServerTemplate %s",
			run.lease.Spec.TTLSeconds, limit, tpl.Name), nil)
		return nil
	}
	run.st.Phase = spawnpointv1alpha1.LeasePhaseAllocating
	r.setNotReady(run, ReasonAllocating, "allocating a GameServer",
		ReasonAllocating, "waiting for a GameServer")
	return nil
}

// allocating adopts the lease's GameServer or allocates one, then completes the lease once the
// server published its address and RCON password (spec §6.1 steps 2 to 4).
func (r *ServerLeaseReconciler) allocating(ctx context.Context, run *leaseRun) error {
	lease := run.lease
	// Live, not from the cache: a GameServer allocated by an earlier run whose status update was
	// lost must be found, or the lease would get a second one.
	gs, err := r.leaseGameServer(ctx, lease)
	if err != nil {
		return err
	}
	if gs == nil {
		deadline := lease.CreationTimestamp.Add(allocationDeadline(lease))
		fleet := lease.Spec.TemplateRef
		tpl, err := r.template(ctx, run)
		if err != nil {
			return err
		}
		if tpl != nil {
			fleet = cmp.Or(tpl.Status.FleetRef, tpl.Name)
		}
		if !run.now.Before(deadline) {
			r.fail(run, ReasonNoCapacity, fmt.Sprintf("no Ready GameServer in fleet %s within %s",
				fleet, allocationDeadline(lease)), nil)
			return nil
		}
		res, err := r.Allocator.Allocate(ctx, AllocationRequest{
			Namespace:   lease.Namespace,
			Fleet:       fleet,
			Labels:      allocationLabels(lease),
			Annotations: map[string]string{spawnpointv1alpha1.AnnotationLeaseUID: string(lease.UID)},
		})
		if err != nil {
			return err
		}
		if res.State != allocationv1.GameServerAllocationAllocated {
			reason, msg := ReasonNoCapacity, fmt.Sprintf("no Ready GameServer in fleet %s, retrying until %s",
				fleet, deadline.UTC().Format(time.RFC3339))
			if res.State == allocationv1.GameServerAllocationContention {
				reason, msg = ReasonContention, fmt.Sprintf("allocation from fleet %s hit contention, retrying until %s",
					fleet, deadline.UTC().Format(time.RFC3339))
			}
			r.setNotReady(run, reason, msg, ReasonAllocating, "waiting for a GameServer")
			run.requeueAfter(allocationRetry(run.now.Sub(lease.CreationTimestamp.Time), deadline.Sub(run.now)))
			return nil
		}
		gs = &agonesv1.GameServer{}
		if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: lease.Namespace, Name: res.GameServerName}, gs); err != nil {
			return fmt.Errorf("reading allocated GameServer %s: %w", res.GameServerName, err)
		}
		logf.FromContext(ctx).Info("Allocated GameServer", "gameserver", gs.Name, "fleet", fleet)
	}

	run.gs = gs
	run.st.GameServerName = gs.Name
	if run.st.AllocatedAt == nil {
		run.st.AllocatedAt = &metav1.Time{Time: run.now}
	}
	r.setCondition(run, spawnpointv1alpha1.ServerLeaseConditionAllocated, metav1.ConditionTrue, ReasonAllocated,
		fmt.Sprintf("GameServer %s is allocated to the lease", gs.Name))
	return r.complete(ctx, run, gs)
}

// complete creates the credentials Secret and moves the lease to Ready, once the allocated
// GameServer carries its public address and its RCON password Secret exists. Without them it
// waits up to serverDataTimeout, then deletes the GameServer and fails the lease.
func (r *ServerLeaseReconciler) complete(ctx context.Context, run *leaseRun, gs *agonesv1.GameServer) error {
	host := gs.Annotations[spawnpointv1alpha1.AnnotationPublicAddress]
	password, err := r.rconPassword(ctx, gs)
	if err != nil {
		return err
	}
	if host == "" || password == "" {
		var missing []string
		if host == "" {
			missing = append(missing, "annotation "+spawnpointv1alpha1.AnnotationPublicAddress)
		}
		if password == "" {
			missing = append(missing, "RCON password Secret "+spawnpointv1alpha1.RCONSecretName(gs.Name))
		}
		if wait := run.st.AllocatedAt.Add(serverDataTimeout).Sub(run.now); wait > 0 {
			r.setCondition(run, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonWaitingForServer,
				fmt.Sprintf("GameServer %s lacks %s", gs.Name, strings.Join(missing, ", ")))
			run.requeueAfter(min(wait, serverDataPoll))
			return nil
		}
		if err := r.deleteGameServer(ctx, gs); err != nil {
			return err
		}
		r.fail(run, ReasonServerNotReady, fmt.Sprintf("GameServer %s still lacks %s %s after allocation",
			gs.Name, strings.Join(missing, ", "), serverDataTimeout), gs)
		return nil
	}

	conflict, err := r.ensureSecret(ctx, run.lease, password)
	if err != nil {
		return err
	}
	if conflict {
		r.setCondition(run, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonCredentialsConflict,
			fmt.Sprintf("Secret %s exists but does not belong to the lease", spawnpointv1alpha1.CredentialsSecretName(run.lease.Name)))
		run.requeueAfter(credentialsConflictPoll)
		return nil
	}
	run.st.Phase = spawnpointv1alpha1.LeasePhaseReady
	run.st.Build = gs.Labels[spawnpointv1alpha1.LabelGameBuild]
	run.st.Endpoint = &spawnpointv1alpha1.LeaseEndpoint{Host: host, Port: GamePort, TVPort: TVPort}
	run.st.CredentialsRef = spawnpointv1alpha1.CredentialsSecretName(run.lease.Name)
	run.becameReady = true
	run.event(corev1.EventTypeNormal, EventLeaseReady, "Allocate",
		fmt.Sprintf("GameServer %s ready at %s:%d", gs.Name, host, GamePort), gs)
	// ready() sets expiresAt, the Ready condition and the expiry timer.
	return nil
}

// ready watches the lease's GameServer, keeps expiresAt in line with spec.ttlSeconds (renew) and
// expires the lease (spec §6.1 steps 5 and 7).
func (r *ServerLeaseReconciler) ready(ctx context.Context, run *leaseRun) error {
	gs, lost, err := r.readyGameServer(ctx, run)
	if err != nil {
		return err
	}
	if lost != "" {
		if err := r.cleanup(ctx, run.lease); err != nil {
			return err
		}
		r.fail(run, ReasonGameServerLost, lost, gs)
		return nil
	}

	tpl, err := r.template(ctx, run)
	if err != nil {
		return err
	}
	ttl := run.lease.Spec.TTLSeconds
	capped := false
	if tpl != nil && ttl > maxTTLSeconds(tpl) {
		ttl, capped = maxTTLSeconds(tpl), true
	}
	expires := metav1.NewTime(run.st.AllocatedAt.Add(time.Duration(ttl) * time.Second))
	if run.st.ExpiresAt == nil || !run.st.ExpiresAt.Equal(&expires) {
		if run.st.ExpiresAt != nil {
			run.event(corev1.EventTypeNormal, EventLeaseRenewed, "Renew",
				fmt.Sprintf("Lease now expires at %s", expires.UTC().Format(time.RFC3339)), nil)
		}
		if capped {
			run.event(corev1.EventTypeWarning, EventTTLCapped, "Renew",
				fmt.Sprintf("ttlSeconds %d exceeds maxTTLSeconds %d of ServerTemplate %s, lease expires at %s",
					run.lease.Spec.TTLSeconds, ttl, tpl.Name, expires.UTC().Format(time.RFC3339)), nil)
		}
		run.st.ExpiresAt = &expires
	}

	if !run.now.Before(expires.Time) {
		if err := r.cleanup(ctx, run.lease); err != nil {
			return err
		}
		run.st.Phase = spawnpointv1alpha1.LeasePhaseExpired
		run.st.FinishedAt = &metav1.Time{Time: run.now}
		run.st.CredentialsRef = ""
		msg := fmt.Sprintf("lease expired at %s, GameServer %s deleted", expires.UTC().Format(time.RFC3339), gs.Name)
		r.setNotReady(run, ReasonLeaseExpired, msg, ReasonLeaseExpired, msg)
		run.event(corev1.EventTypeNormal, EventLeaseExpired, "Expire", msg, gs)
		return nil
	}

	// The Secret is immutable and owned by the lease; recreate it if someone deleted it.
	password, err := r.rconPassword(ctx, gs)
	if err != nil {
		return err
	}
	if password != "" {
		conflict, err := r.ensureSecret(ctx, run.lease, password)
		if err != nil {
			return err
		}
		if conflict {
			run.st.CredentialsRef = ""
			r.setCondition(run, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, ReasonCredentialsConflict,
				fmt.Sprintf("Secret %s exists but does not belong to the lease", spawnpointv1alpha1.CredentialsSecretName(run.lease.Name)))
			run.requeueAfter(credentialsConflictPoll)
			return nil
		}
		run.st.CredentialsRef = spawnpointv1alpha1.CredentialsSecretName(run.lease.Name)
	}
	msg := fmt.Sprintf("GameServer %s at %s:%d until %s", gs.Name, run.st.Endpoint.Host, run.st.Endpoint.Port,
		expires.UTC().Format(time.RFC3339))
	if capped {
		msg += fmt.Sprintf(" (ttlSeconds capped at maxTTLSeconds %d)", ttl)
	}
	r.setCondition(run, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionTrue, ReasonLeaseReady, msg)
	run.requeueAfter(expires.Sub(run.now))
	return nil
}

// readyGameServer returns the GameServer of a Ready lease, or why it is lost. The cache may lag
// behind the allocation (labels, state) or a deletion, so a loss seen in the cache is confirmed by
// reading the GameServer from the API before the lease fails.
func (r *ServerLeaseReconciler) readyGameServer(ctx context.Context, run *leaseRun) (*agonesv1.GameServer, string, error) {
	if run.gs != nil && run.gs.Name == run.st.GameServerName && lostReason(run.gs, run.lease) == "" {
		return run.gs, "", nil
	}
	key := types.NamespacedName{Namespace: run.lease.Namespace, Name: run.st.GameServerName}
	gs := &agonesv1.GameServer{}
	err := r.Get(ctx, key, gs)
	if err == nil && lostReason(gs, run.lease) == "" {
		return gs, "", nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, "", err
	}
	gs = &agonesv1.GameServer{}
	err = r.APIReader.Get(ctx, key, gs)
	switch {
	case apierrors.IsNotFound(err):
		return nil, fmt.Sprintf("GameServer %s no longer exists", key.Name), nil
	case err != nil:
		return nil, "", err
	}
	return gs, lostReason(gs, run.lease), nil
}

// lostReason says why a lease's GameServer can no longer serve the lease, or "".
func lostReason(gs *agonesv1.GameServer, lease *spawnpointv1alpha1.ServerLease) string {
	switch {
	case !gs.DeletionTimestamp.IsZero():
		return fmt.Sprintf("GameServer %s is being deleted", gs.Name)
	case gs.Status.State == agonesv1.GameServerStateUnhealthy || gs.Status.State == agonesv1.GameServerStateShutdown ||
		gs.Status.State == agonesv1.GameServerStateError:
		return fmt.Sprintf("GameServer %s is %s", gs.Name, gs.Status.State)
	case !belongsToLease(gs, lease):
		return fmt.Sprintf("GameServer %s is no longer labelled for the lease", gs.Name)
	}
	return ""
}

// finalize releases a deleted lease (spec §6.1 step 6, §7 release): Released with event if it was
// still active, then GameServer and Secret are deleted. The finalizer goes once the webhook of the
// final phase is delivered or given up (at once without webhooks).
func (r *ServerLeaseReconciler) finalize(ctx context.Context, lease *spawnpointv1alpha1.ServerLease) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(lease, spawnpointv1alpha1.LeaseFinalizer) {
		return ctrl.Result{}, nil
	}
	switch lease.Status.Phase {
	case "", spawnpointv1alpha1.LeasePhasePending, spawnpointv1alpha1.LeasePhaseAllocating, spawnpointv1alpha1.LeasePhaseReady:
		run := &leaseRun{lease: lease, st: lease.Status.DeepCopy(), now: r.now()}
		run.st.Phase = spawnpointv1alpha1.LeasePhaseReleased
		run.st.FinishedAt = &metav1.Time{Time: run.now}
		run.st.CredentialsRef = ""
		msg := "lease released"
		if run.st.GameServerName != "" {
			msg = fmt.Sprintf("lease released, GameServer %s deleted", run.st.GameServerName)
		}
		r.setNotReady(run, ReasonLeaseReleased, msg, ReasonLeaseReleased, msg)
		run.event(corev1.EventTypeNormal, EventLeaseReleased, "Release", msg, nil)
		previous := lease.Status.Phase
		if _, err := r.patchStatus(ctx, lease, run.st); err != nil {
			return ctrl.Result{}, err
		}
		logf.FromContext(ctx).Info("Lease phase changed", "from", previous, "to", lease.Status.Phase,
			"gameserver", lease.Status.GameServerName)
		r.emit(lease, run.events)
	}
	if err := r.cleanup(ctx, lease); err != nil {
		return ctrl.Result{}, err
	}
	notified, retry, err := r.notify(ctx, lease, r.now())
	if err != nil {
		return ctrl.Result{}, err
	}
	if !notified {
		return ctrl.Result{RequeueAfter: retry}, nil
	}
	controllerutil.RemoveFinalizer(lease, spawnpointv1alpha1.LeaseFinalizer)
	// A reconcile queued by the previous finalizer removal may still see the lease in the cache
	// after it is gone; there is nothing left to release then.
	return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, lease))
}

// notify delivers the webhook of the lease's current phase unless status.notifiedPhase already
// holds it (spec §6.1, §7). It reports whether the phase is settled (delivered, given up, a phase
// without event, or webhooks disabled) and otherwise when to try again. A settled event is
// recorded in status.notifiedPhase; giving up also emits a Warning event.
func (r *ServerLeaseReconciler) notify(ctx context.Context, lease *spawnpointv1alpha1.ServerLease,
	now time.Time) (bool, time.Duration, error) {
	if !r.Notifier.Enabled() || lease.Status.NotifiedPhase == lease.Status.Phase {
		return true, 0, nil
	}
	ev, occurred, ok := notify.LeaseEvent(lease)
	if !ok {
		return true, 0, nil
	}
	log := logf.FromContext(ctx).WithValues("event", ev.ID, "type", ev.Type)
	out := r.Notifier.Deliver(ctx, notify.KindLease, ev, occurred, now)
	if !out.Done {
		log.Info("Webhook delivery failed, retrying", "error", out.Err.Error(), "retryAfter", out.RetryAfter)
		return false, out.RetryAfter, nil
	}
	st := lease.Status.DeepCopy()
	st.NotifiedPhase = lease.Status.Phase
	if _, err := r.patchStatus(ctx, lease, st); err != nil {
		return false, 0, err
	}
	if out.GaveUp {
		log.Info("Gave up on webhook", "error", out.Err.Error(), "giveUp", r.Notifier.GiveUpAfter())
		r.Recorder.Eventf(lease, nil, corev1.EventTypeWarning, EventWebhookGaveUp, "Notify",
			"gave up delivering webhook %s (%s) after %s: %v", ev.Type, ev.ID, r.Notifier.GiveUpAfter(), out.Err)
	} else {
		log.Info("Delivered webhook")
	}
	return true, 0, nil
}

// cleanup deletes every GameServer of the lease (found live by label, so one from an unrecorded
// allocation is included) and the lease's credentials Secret.
func (r *ServerLeaseReconciler) cleanup(ctx context.Context, lease *spawnpointv1alpha1.ServerLease) error {
	servers, err := r.leaseGameServers(ctx, lease)
	if err != nil {
		return err
	}
	for i := range servers {
		if err := r.deleteGameServer(ctx, &servers[i]); err != nil {
			return err
		}
	}
	secret := &corev1.Secret{}
	err = r.APIReader.Get(ctx, types.NamespacedName{Namespace: lease.Namespace,
		Name: spawnpointv1alpha1.CredentialsSecretName(lease.Name)}, secret)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(secret, lease) {
		return nil
	}
	if err := r.Delete(ctx, secret, client.Preconditions{UID: &secret.UID}); client.IgnoreNotFound(err) != nil {
		return err
	}
	logf.FromContext(ctx).Info("Deleted credentials Secret", "secret", secret.Name)
	return nil
}

func (r *ServerLeaseReconciler) deleteGameServer(ctx context.Context, gs *agonesv1.GameServer) error {
	if !gs.DeletionTimestamp.IsZero() {
		return nil
	}
	if err := r.Delete(ctx, gs, client.Preconditions{UID: &gs.UID}); client.IgnoreNotFound(err) != nil {
		return err
	}
	logf.FromContext(ctx).Info("Deleted GameServer", "gameserver", gs.Name)
	return nil
}

// leaseGameServers lists, live from the API, the GameServers allocated to the lease that are not
// being deleted.
func (r *ServerLeaseReconciler) leaseGameServers(ctx context.Context, lease *spawnpointv1alpha1.ServerLease) ([]agonesv1.GameServer, error) {
	list := &agonesv1.GameServerList{}
	if err := r.APIReader.List(ctx, list, client.InNamespace(lease.Namespace),
		client.MatchingLabels{spawnpointv1alpha1.LabelLease: lease.Name}); err != nil {
		return nil, err
	}
	var out []agonesv1.GameServer
	for _, gs := range list.Items {
		if gs.DeletionTimestamp.IsZero() && belongsToLease(&gs, lease) {
			out = append(out, gs)
		}
	}
	slices.SortFunc(out, func(a, b agonesv1.GameServer) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// leaseGameServer returns the GameServer allocated to the lease, or nil. Should there ever be more
// than one, it keeps the one in the status (else the first by name) and deletes the others, so a
// lease never holds two servers (spec §6.1 invariant).
func (r *ServerLeaseReconciler) leaseGameServer(ctx context.Context, lease *spawnpointv1alpha1.ServerLease) (*agonesv1.GameServer, error) {
	servers, err := r.leaseGameServers(ctx, lease)
	if err != nil || len(servers) == 0 {
		return nil, err
	}
	keep := 0
	for i := range servers {
		if servers[i].Name == lease.Status.GameServerName {
			keep = i
		}
	}
	for i := range servers {
		if i == keep {
			continue
		}
		logf.FromContext(ctx).Info("Lease holds more than one GameServer, deleting the extra one",
			"gameserver", servers[i].Name, "kept", servers[keep].Name)
		if err := r.deleteGameServer(ctx, &servers[i]); err != nil {
			return nil, err
		}
	}
	return &servers[keep], nil
}

// belongsToLease reports whether a GameServer labelled for the lease's name belongs to this lease
// and not to an earlier one of the same name.
func belongsToLease(gs *agonesv1.GameServer, lease *spawnpointv1alpha1.ServerLease) bool {
	if gs.Labels[spawnpointv1alpha1.LabelLease] != lease.Name {
		return false
	}
	uid, ok := gs.Annotations[spawnpointv1alpha1.AnnotationLeaseUID]
	return !ok || uid == string(lease.UID)
}

// rconPassword returns the RCON password of a GameServer from its Secret "<gameserver>-rcon",
// which the api role's internal endpoint wrote for the sidecar (spec §7, §9). It reads past the
// cache (the manager does not watch Secrets) and trusts only a Secret controlled by this
// GameServer. Empty means not there (yet).
//
// Migration: GameServers started by a sidecar from before the endpoint carry the password as the
// annotation AnnotationRCONPassword instead. For one release the annotation is the fallback, so
// leases on servers of the old Fleet still work while the Fleets roll (docs/deployment.md).
func (r *ServerLeaseReconciler) rconPassword(ctx context.Context, gs *agonesv1.GameServer) (string, error) {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: gs.Namespace, Name: spawnpointv1alpha1.RCONSecretName(gs.Name)}
	err := r.APIReader.Get(ctx, key, secret)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return "", fmt.Errorf("reading the RCON password Secret of GameServer %s: %w", gs.Name, err)
	case !metav1.IsControlledBy(secret, gs):
		logf.FromContext(ctx).Info("RCON password Secret does not belong to the GameServer, ignoring it",
			"secret", secret.Name, "gameserver", gs.Name)
	default:
		if password := string(secret.Data[spawnpointv1alpha1.RCONSecretKey]); password != "" {
			return password, nil
		}
	}
	// Legacy fallback (remove in the release after the internal endpoint): older sidecars.
	if password := gs.Annotations[spawnpointv1alpha1.AnnotationRCONPassword]; password != "" {
		logf.FromContext(ctx).V(1).Info("Using the legacy RCON password annotation of an older sidecar", "gameserver", gs.Name)
		return password, nil
	}
	return "", nil
}

// ensureSecret creates the lease's immutable credentials Secret, or replaces it if it holds another
// password. It reports a conflict if a Secret of that name does not belong to the lease. The
// password is never logged.
func (r *ServerLeaseReconciler) ensureSecret(ctx context.Context, lease *spawnpointv1alpha1.ServerLease, password string) (bool, error) {
	log := logf.FromContext(ctx)
	want := newCredentialsSecret(lease, password)
	existing := &corev1.Secret{}
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(want), existing)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return false, err
	case !metav1.IsControlledBy(existing, lease):
		log.Info("Credentials Secret exists but does not belong to the lease", "secret", existing.Name)
		return true, nil
	case !existing.DeletionTimestamp.IsZero():
		return false, apierrors.NewConflict(corev1.Resource("secrets"), existing.Name, fmt.Errorf("secret is being deleted"))
	case string(existing.Data[spawnpointv1alpha1.CredentialsKeyRCONPassword]) == password:
		return false, nil
	default:
		// Immutable: replace it.
		if err := r.Delete(ctx, existing, client.Preconditions{UID: &existing.UID}); client.IgnoreNotFound(err) != nil {
			return false, err
		}
		log.Info("Deleted outdated credentials Secret", "secret", existing.Name)
	}
	if err := controllerutil.SetControllerReference(lease, want, r.Scheme); err != nil {
		return false, err
	}
	if err := r.Create(ctx, want); err != nil {
		return false, err
	}
	log.Info("Created credentials Secret", "secret", want.Name)
	return false, nil
}

func newCredentialsSecret(lease *spawnpointv1alpha1.ServerLease, password string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      spawnpointv1alpha1.CredentialsSecretName(lease.Name),
			Namespace: lease.Namespace,
			Labels: map[string]string{
				spawnpointv1alpha1.LabelLease: lease.Name,
				labelName:                     appName,
				labelManagedBy:                appName,
			},
		},
		Immutable: new(true),
		Type:      corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			spawnpointv1alpha1.CredentialsKeyRCONPassword:   []byte(password),
			spawnpointv1alpha1.CredentialsKeyServerPassword: {},
		},
	}
}

// fail moves the lease to Failed. gs is the GameServer the event refers to, if any.
func (r *ServerLeaseReconciler) fail(run *leaseRun, reason, msg string, gs *agonesv1.GameServer) {
	run.st.Phase = spawnpointv1alpha1.LeasePhaseFailed
	run.st.FinishedAt = &metav1.Time{Time: run.now}
	run.st.CredentialsRef = ""
	r.setNotReady(run, reason, msg, reason, msg)
	var related runtime.Object
	if gs != nil {
		related = gs
	}
	run.event(corev1.EventTypeWarning, EventLeaseFailed, "Fail", msg, related)
}

// template returns the lease's ServerTemplate, or nil if it does not exist. A NotFound from the
// cache is confirmed with the API, a template created just before the lease may not be cached yet.
func (r *ServerLeaseReconciler) template(ctx context.Context, run *leaseRun) (*spawnpointv1alpha1.ServerTemplate, error) {
	if run.tplLoaded {
		return run.tpl, nil
	}
	tpl := &spawnpointv1alpha1.ServerTemplate{}
	key := types.NamespacedName{Namespace: run.lease.Namespace, Name: run.lease.Spec.TemplateRef}
	err := r.Get(ctx, key, tpl)
	if apierrors.IsNotFound(err) {
		err = r.APIReader.Get(ctx, key, tpl)
	}
	switch {
	case apierrors.IsNotFound(err):
		tpl = nil
	case err != nil:
		return nil, err
	}
	run.tpl, run.tplLoaded = tpl, true
	return tpl, nil
}

func maxTTLSeconds(tpl *spawnpointv1alpha1.ServerTemplate) int32 {
	if tpl.Spec.MaxTTLSeconds == nil {
		return defaultMaxTTLSeconds
	}
	return *tpl.Spec.MaxTTLSeconds
}

func allocationDeadline(lease *spawnpointv1alpha1.ServerLease) time.Duration {
	if lease.Spec.AllocationDeadlineSeconds == nil {
		return defaultAllocationDeadline
	}
	return time.Duration(*lease.Spec.AllocationDeadlineSeconds) * time.Second
}

// allocationRetry is the wait before the next allocation attempt: a quarter of the time waited so
// far, between allocationRetryMin and allocationRetryMax, and never past the deadline. It grows
// without any state in memory.
func allocationRetry(waited, remaining time.Duration) time.Duration {
	d := min(max(waited/4, allocationRetryMin), allocationRetryMax)
	if remaining > 0 && d > remaining {
		// Wake up just after the deadline to fail the lease.
		d = remaining + 100*time.Millisecond
	}
	return d
}

// allocationLabels are the labels the allocation puts on the GameServer: the lease label plus
// spec.labels.
func allocationLabels(lease *spawnpointv1alpha1.ServerLease) map[string]string {
	out := make(map[string]string, len(lease.Spec.Labels)+1)
	for k, v := range lease.Spec.Labels {
		out[k] = string(v)
	}
	out[spawnpointv1alpha1.LabelLease] = lease.Name
	return out
}

// setNotReady sets both conditions to False.
func (r *ServerLeaseReconciler) setNotReady(run *leaseRun, allocatedReason, allocatedMsg, readyReason, readyMsg string) {
	r.setCondition(run, spawnpointv1alpha1.ServerLeaseConditionAllocated, metav1.ConditionFalse, allocatedReason, allocatedMsg)
	r.setCondition(run, spawnpointv1alpha1.ServerLeaseConditionReady, metav1.ConditionFalse, readyReason, readyMsg)
}

func (r *ServerLeaseReconciler) setCondition(run *leaseRun, condType string, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&run.st.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: run.lease.Generation,
	})
}

// patchStatus writes status to the status subresource if it differs. The patch carries the
// resourceVersion, so a stale copy yields a conflict instead of overwriting newer status. On
// success lease holds the new status.
func (r *ServerLeaseReconciler) patchStatus(ctx context.Context, lease *spawnpointv1alpha1.ServerLease,
	status *spawnpointv1alpha1.ServerLeaseStatus) (bool, error) {
	status.ObservedGeneration = lease.Generation
	if equality.Semantic.DeepEqual(lease.Status, *status) {
		return false, nil
	}
	before := lease.DeepCopy()
	lease.Status = *status
	if err := r.Status().Patch(ctx, lease, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		lease.Status = before.Status
		return false, err
	}
	return true, nil
}

func (r *ServerLeaseReconciler) emit(lease *spawnpointv1alpha1.ServerLease, evs []leaseEvent) {
	for _, e := range evs {
		r.Recorder.Eventf(lease, e.related, e.eventType, e.reason, e.action, "%s", e.note)
	}
}

func (r *ServerLeaseReconciler) now() time.Time {
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	// Status times are stored with second precision; compute with what will be stored.
	return now.Truncate(time.Second)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ServerLeaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&spawnpointv1alpha1.ServerLease{}).
		Watches(&agonesv1.GameServer{}, handler.EnqueueRequestsFromMapFunc(r.leasesForGameServer)).
		// A webhook attempt may take up to its timeout; more workers keep other leases moving.
		WithOptions(controller.Options{MaxConcurrentReconciles: leaseWorkers}).
		Named("serverlease").
		Complete(r)
}

// leasesForGameServer maps a GameServer to its lease and, when it is Ready in a template's Fleet,
// to the leases of that template still waiting for a server.
func (r *ServerLeaseReconciler) leasesForGameServer(ctx context.Context, obj client.Object) []reconcile.Request {
	var out []reconcile.Request
	if name := obj.GetLabels()[spawnpointv1alpha1.LabelLease]; name != "" {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}})
	}
	gs, ok := obj.(*agonesv1.GameServer)
	if !ok || gs.Status.State != agonesv1.GameServerStateReady {
		return out
	}
	tpl := cmp.Or(gs.Labels[spawnpointv1alpha1.LabelTemplate], gs.Labels[agonesv1.FleetNameLabel])
	if tpl == "" {
		return out
	}
	leases := &spawnpointv1alpha1.ServerLeaseList{}
	if err := r.List(ctx, leases, client.InNamespace(gs.Namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list ServerLeases for a GameServer", "gameserver", gs.Name)
		return out
	}
	for _, l := range leases.Items {
		if l.Spec.TemplateRef == tpl && l.Status.Phase == spawnpointv1alpha1.LeasePhaseAllocating {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&l)})
		}
	}
	return out
}
