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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/steam"
)

// Condition reasons on SteamServerAccount (spec §5.4).
const (
	ReasonTokenValid          = "TokenValid"
	ReasonTokenExpired        = "TokenExpired"
	ReasonSteamAccountMissing = "SteamAccountMissing"
	ReasonSteamError          = "SteamError"
	ReasonInSync              = "InSync"
	ReasonAboveTarget         = "AboveTarget"
	ReasonWithinTarget        = "WithinTarget"
	ReasonFailedAccount       = "FailedAccount"
)

// Kubernetes event reasons of the token pool.
const (
	EventSteamAccountCreated  = "SteamAccountCreated"
	EventSteamAccountFailed   = "SteamAccountFailed"
	EventTokenReset           = "TokenReset"
	EventSteamAccountReleased = "SteamAccountReleased"
	EventSteamAccountDeleted  = "SteamAccountDeleted"
)

// Defaults of the token pool (spec §6.5).
const (
	DefaultSteamAppID        = 730
	DefaultPoolReserve       = 2
	DefaultPoolMax           = 100
	DefaultPoolShrinkDelay   = time.Hour
	DefaultSteamSyncInterval = 10 * time.Minute
	// MaxSteamAccounts is Valve's limit of game server accounts per Steam account.
	MaxSteamAccounts = 1000

	// poolKeyName is the request name every event of the pool maps to.
	poolKeyName = "steam-pool"
	// finalizerWait is how often a deleted account that is still assigned looks again.
	finalizerWait = 30 * time.Second
)

// SteamClient is the part of the Steam Web API the token pool uses (internal/steam.Client).
type SteamClient interface {
	GetAccountList(ctx context.Context) ([]steam.Account, error)
	CreateAccount(ctx context.Context, appID int32, memo string) (steam.Account, error)
	SetMemo(ctx context.Context, steamID, memo string) error
	ResetLoginToken(ctx context.Context, steamID string) (steam.Token, error)
	DeleteAccount(ctx context.Context, steamID string) error
}

// TokenPoolConfig configures the token pool. It is filled from flags in cmd/main.go.
type TokenPoolConfig struct {
	// AppID is the Steam app of the accounts the pool creates.
	AppID int32
	// Min, Reserve and Max bound the target size (spec §6.5).
	Min, Reserve, Max int32
	// ShrinkDelay is how long an account stays above the target before it is deleted.
	ShrinkDelay time.Duration
	// SyncInterval is how often every account is compared with GetAccountList.
	SyncInterval time.Duration
	// FleetMaxReplicas is --fleet-max-replicas: the autoscaler maximum and the cluster-wide bound of
	// concurrent servers (MetalLB pool).
	FleetMaxReplicas int32
	// SteamToken is the steamToken policy of templates without their own (--steam-token).
	SteamToken spawnpointv1alpha1.SteamTokenPolicy
}

// Validate reports configuration errors.
func (c TokenPoolConfig) Validate() error {
	var errs []string
	if c.AppID < 1 {
		errs = append(errs, "steam app id must be positive")
	}
	if c.Min < 0 || c.Reserve < 0 || c.Max < 1 || c.Max > MaxSteamAccounts || c.Min > c.Max {
		errs = append(errs, fmt.Sprintf("pool bounds must satisfy 0 <= min (%d) <= max (%d) <= %d, reserve (%d) >= 0",
			c.Min, c.Max, MaxSteamAccounts, c.Reserve))
	}
	if c.ShrinkDelay < 0 || c.SyncInterval <= 0 {
		errs = append(errs, "shrink delay must not be negative and the sync interval must be positive")
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid token pool config: %s", strings.Join(errs, "; "))
	}
	return nil
}

// SteamServerAccountReconciler keeps the token pool (spec §6.5): it sizes the pool, creates the
// Steam game server accounts and their token Secrets, releases accounts of deleted GameServers,
// compares every account with GetAccountList (resetting expired tokens, deleting orphaned Steam
// accounts) and deletes surplus accounts after a wait. All events of a namespace map to one
// request, so one pass sees the whole pool. Claims happen in the api role (internal endpoint).
type SteamServerAccountReconciler struct {
	client.Client
	// APIReader reads token Secrets (never cached), confirms that a GameServer is really gone and
	// lists the accounts for the orphan check.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  events.EventRecorder
	Steam     SteamClient
	Config    TokenPoolConfig
	// Now returns the current time. Nil means time.Now; tests override it.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=steamserveraccounts,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=steamserveraccounts/status,verbs=patch
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=steamserveraccounts/finalizers,verbs=update
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=servertemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=agones.dev,resources=gameservers,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;create;update
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile runs one pass over the pool of the request's namespace. The request name is ignored.
func (r *SteamServerAccountReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	res, err := r.reconcilePool(ctx, req.Namespace)
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		// A claim or a stale cache; look again with fresh data.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return res, err
}

// poolPass collects what one pass found.
type poolPass struct {
	r        *SteamServerAccountReconciler
	ns       string
	now      time.Time
	accounts []*spawnpointv1alpha1.SteamServerAccount
	// requeue is the earliest time the pool needs another look.
	requeue time.Time
}

func (p *poolPass) wakeAt(t time.Time) {
	if !t.After(p.now) {
		t = p.now.Add(time.Second)
	}
	if p.requeue.IsZero() || t.Before(p.requeue) {
		p.requeue = t
	}
}

func (r *SteamServerAccountReconciler) reconcilePool(ctx context.Context, ns string) (ctrl.Result, error) {
	list := &spawnpointv1alpha1.SteamServerAccountList{}
	if err := r.List(ctx, list, client.InNamespace(ns)); err != nil {
		return ctrl.Result{}, err
	}
	p := &poolPass{r: r, ns: ns, now: r.now()}
	for i := range list.Items {
		p.accounts = append(p.accounts, &list.Items[i])
	}
	slices.SortFunc(p.accounts, func(a, b *spawnpointv1alpha1.SteamServerAccount) int { return strings.Compare(a.Name, b.Name) })

	if err := p.finalize(ctx); err != nil {
		return ctrl.Result{}, err
	}
	live := p.live()
	if err := p.ensureFinalizers(ctx, live); err != nil {
		return ctrl.Result{}, err
	}
	if err := p.release(ctx, live); err != nil {
		return ctrl.Result{}, err
	}
	if err := p.sync(ctx, live); err != nil {
		return ctrl.Result{}, err
	}
	target, err := p.target(ctx, live)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := p.grow(ctx, live, target); err != nil {
		return ctrl.Result{}, err
	}
	if err := p.shrink(ctx, live, target); err != nil {
		return ctrl.Result{}, err
	}
	if p.requeue.IsZero() {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: p.requeue.Sub(p.now)}, nil
}

// live returns the accounts that are not being deleted.
func (p *poolPass) live() []*spawnpointv1alpha1.SteamServerAccount {
	var out []*spawnpointv1alpha1.SteamServerAccount
	for _, a := range p.accounts {
		if a.DeletionTimestamp.IsZero() {
			out = append(out, a)
		}
	}
	return out
}

// finalize deletes the Steam account of every account being deleted and removes the finalizer.
// An account still assigned to an existing GameServer waits: deleting the Steam account would
// disconnect the running server.
func (p *poolPass) finalize(ctx context.Context) error {
	log := logf.FromContext(ctx)
	for _, a := range p.accounts {
		if a.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(a, spawnpointv1alpha1.SteamAccountFinalizer) {
			continue
		}
		if a.Status.AssignedTo != "" {
			exists, err := p.r.gameServerExists(ctx, p.ns, a.Status.AssignedTo)
			if err != nil {
				return err
			}
			if exists {
				p.wakeAt(p.now.Add(finalizerWait))
				continue
			}
		}
		// A Failed account has no Steam account left to delete.
		if a.Status.SteamID != "" && a.Status.Phase != spawnpointv1alpha1.SteamAccountPhaseFailed {
			if err := p.r.Steam.DeleteAccount(ctx, a.Status.SteamID); err != nil {
				return err
			}
			log.Info("Deleted Steam account", "account", a.Name, "steamId", a.Status.SteamID)
			p.r.Recorder.Eventf(a, nil, corev1.EventTypeNormal, EventSteamAccountDeleted, "DeleteAccount",
				"Deleted Steam game server account %s", a.Status.SteamID)
		}
		patch := client.MergeFrom(a.DeepCopy())
		controllerutil.RemoveFinalizer(a, spawnpointv1alpha1.SteamAccountFinalizer)
		if err := p.r.Patch(ctx, a, patch); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// ensureFinalizers adds the finalizer to accounts created without it (by hand).
func (p *poolPass) ensureFinalizers(ctx context.Context, live []*spawnpointv1alpha1.SteamServerAccount) error {
	for _, a := range live {
		if controllerutil.ContainsFinalizer(a, spawnpointv1alpha1.SteamAccountFinalizer) {
			continue
		}
		patch := client.MergeFromWithOptions(a.DeepCopy(), client.MergeFromWithOptimisticLock{})
		controllerutil.AddFinalizer(a, spawnpointv1alpha1.SteamAccountFinalizer)
		if err := p.r.Patch(ctx, a, patch); err != nil {
			return err
		}
	}
	return nil
}

// release frees the accounts whose GameServer is gone. A GameServer that still exists, in any
// state, keeps its account: only then can no pod use the token any more (spec §6.5).
func (p *poolPass) release(ctx context.Context, live []*spawnpointv1alpha1.SteamServerAccount) error {
	log := logf.FromContext(ctx)
	for _, a := range live {
		if a.Status.AssignedTo == "" {
			continue
		}
		exists, err := p.r.gameServerExists(ctx, p.ns, a.Status.AssignedTo)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		gs := a.Status.AssignedTo
		expired := isExpiredToken(a)
		changed, err := p.r.patchStatus(ctx, a, func(s *spawnpointv1alpha1.SteamServerAccountStatus) {
			s.AssignedTo = ""
			s.AssignedAt = nil
			switch {
			case s.Phase == spawnpointv1alpha1.SteamAccountPhaseFailed:
			case expired:
				s.Phase = spawnpointv1alpha1.SteamAccountPhaseExpired
			default:
				s.Phase = spawnpointv1alpha1.SteamAccountPhaseFree
			}
		})
		if err != nil {
			return err
		}
		if changed {
			log.Info("Released Steam account, its GameServer is gone", "account", a.Name, "gameserver", gs)
			p.r.Recorder.Eventf(a, nil, corev1.EventTypeNormal, EventSteamAccountReleased, "Release",
				"Released from GameServer %s, which no longer exists", gs)
		}
	}
	return nil
}

// isExpiredToken reports whether Steam last reported the account's token as expired.
func isExpiredToken(a *spawnpointv1alpha1.SteamServerAccount) bool {
	c := meta.FindStatusCondition(a.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionTokenReady)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == ReasonTokenExpired
}

// syncDue reports whether the pool needs GetAccountList now and schedules the next regular sync.
func (p *poolPass) syncDue(live []*spawnpointv1alpha1.SteamServerAccount) bool {
	due := false
	for _, a := range live {
		switch {
		case a.Status.SteamID == "", a.Status.Phase == spawnpointv1alpha1.SteamAccountPhaseExpired,
			a.Status.LastCheckedAt == nil:
			due = true
		default:
			next := a.Status.LastCheckedAt.Add(p.r.Config.SyncInterval)
			if !next.After(p.now) {
				due = true
			} else {
				p.wakeAt(next)
			}
		}
	}
	return due
}

// sync compares the pool with GetAccountList (spec §6.5): it creates or adopts the Steam accounts
// of new CRs, marks CRs without Steam account Failed, follows regenerated tokens, resets expired
// free tokens and deletes Steam accounts with our memo prefix that belong to no CR.
func (p *poolPass) sync(ctx context.Context, live []*spawnpointv1alpha1.SteamServerAccount) error {
	if !p.syncDue(live) {
		return nil
	}
	steamAccounts, err := p.r.Steam.GetAccountList(ctx)
	if err != nil {
		return err
	}
	byID := map[string]steam.Account{}
	byMemo := map[string]steam.Account{}
	for _, sa := range steamAccounts {
		byID[sa.SteamID] = sa
		if !sa.IsDeleted {
			byMemo[sa.Memo] = sa
		}
	}
	var errs []error
	for _, a := range live {
		var err error
		if a.Status.SteamID == "" {
			err = p.create(ctx, a, byMemo)
		} else {
			err = p.check(ctx, a, byID)
		}
		if err != nil {
			if apierrors.IsConflict(err) {
				return err
			}
			errs = append(errs, err)
			if steamFailure(err) {
				// Steam is failing; the rest waits for the backoff.
				break
			}
		}
	}
	if len(errs) == 0 {
		if err := p.deleteOrphans(ctx, steamAccounts); err != nil {
			errs = append(errs, err)
		}
	}
	p.wakeAt(p.now.Add(p.r.Config.SyncInterval))
	return errors.Join(errs...)
}

func steamFailure(err error) bool {
	var se *steam.Error
	return errors.As(err, &se)
}

// create gives a new CR its Steam account: an existing one with the CR's memo (left over from a
// pass that crashed before writing the status), or a new one.
func (p *poolPass) create(ctx context.Context, a *spawnpointv1alpha1.SteamServerAccount, byMemo map[string]steam.Account) error {
	log := logf.FromContext(ctx)
	sa, adopted := byMemo[a.Spec.Memo]
	if !adopted {
		var err error
		if sa, err = p.r.Steam.CreateAccount(ctx, a.Spec.AppID, a.Spec.Memo); err != nil {
			p.steamError(ctx, a, err)
			return err
		}
	}
	if err := p.r.ensureTokenSecret(ctx, a, sa.LoginToken); err != nil {
		return err
	}
	now := metav1.NewTime(p.now)
	if _, err := p.r.patchStatus(ctx, a, func(s *spawnpointv1alpha1.SteamServerAccountStatus) {
		s.SteamID = sa.SteamID
		s.TokenSecretRef = spawnpointv1alpha1.SteamTokenSecretName(a.Name)
		s.LastCheckedAt = &now
		if s.AssignedTo == "" {
			s.Phase = spawnpointv1alpha1.SteamAccountPhaseFree
		} else {
			s.Phase = spawnpointv1alpha1.SteamAccountPhaseAssigned
		}
		p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionTokenReady, metav1.ConditionTrue, ReasonTokenValid,
			"the token Secret holds the account's current token")
		p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionSynced, metav1.ConditionTrue, ReasonInSync,
			"the account matches GetAccountList")
	}); err != nil {
		return err
	}
	if adopted {
		log.Info("Adopted existing Steam account with the account's memo", "account", a.Name, "steamId", sa.SteamID)
	} else {
		log.Info("Created Steam account", "account", a.Name, "steamId", sa.SteamID, "appId", a.Spec.AppID)
	}
	p.r.Recorder.Eventf(a, nil, corev1.EventTypeNormal, EventSteamAccountCreated, "CreateAccount",
		"Steam game server account %s for app %d", sa.SteamID, a.Spec.AppID)
	if sa.IsExpired {
		// An adopted account may already be expired; the next pass resets it.
		return p.check(ctx, a, map[string]steam.Account{sa.SteamID: sa})
	}
	return nil
}

// check compares one CR with its Steam account.
func (p *poolPass) check(ctx context.Context, a *spawnpointv1alpha1.SteamServerAccount, byID map[string]steam.Account) error {
	log := logf.FromContext(ctx)
	now := metav1.NewTime(p.now)
	sa, ok := byID[a.Status.SteamID]
	if !ok || sa.IsDeleted {
		wasFailed := a.Status.Phase == spawnpointv1alpha1.SteamAccountPhaseFailed
		_, err := p.r.patchStatus(ctx, a, func(s *spawnpointv1alpha1.SteamServerAccountStatus) {
			s.Phase = spawnpointv1alpha1.SteamAccountPhaseFailed
			s.LastCheckedAt = &now
			msg := fmt.Sprintf("Steam reports no game server account %s", a.Status.SteamID)
			p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionTokenReady, metav1.ConditionFalse, ReasonSteamAccountMissing, msg)
			p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionSynced, metav1.ConditionFalse, ReasonSteamAccountMissing, msg)
		})
		if err == nil && !wasFailed {
			log.Info("Steam account is gone, account failed", "account", a.Name, "steamId", a.Status.SteamID)
			p.r.Recorder.Eventf(a, nil, corev1.EventTypeWarning, EventSteamAccountFailed, "Sync",
				"Steam reports no game server account %s", a.Status.SteamID)
		}
		return err
	}
	if sa.Memo != a.Spec.Memo {
		if err := p.r.Steam.SetMemo(ctx, sa.SteamID, a.Spec.Memo); err != nil {
			p.steamError(ctx, a, err)
			return err
		}
		log.Info("Corrected memo of Steam account", "account", a.Name, "steamId", sa.SteamID)
	}
	token := sa.LoginToken
	reset := sa.IsExpired && a.Status.AssignedTo == ""
	if reset {
		// Mark it Expired first, so a claim cannot take it while the token is renewed.
		if _, err := p.r.patchStatus(ctx, a, func(s *spawnpointv1alpha1.SteamServerAccountStatus) {
			s.Phase = spawnpointv1alpha1.SteamAccountPhaseExpired
			p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionTokenReady, metav1.ConditionFalse, ReasonTokenExpired,
				"Steam reports the token as expired; it is reset")
		}); err != nil {
			return err
		}
		var err error
		if token, err = p.r.Steam.ResetLoginToken(ctx, sa.SteamID); err != nil {
			p.steamError(ctx, a, err)
			return err
		}
	}
	if token.Value() != "" {
		if err := p.r.ensureTokenSecret(ctx, a, token); err != nil {
			return err
		}
	}
	if reset {
		log.Info("Reset expired token", "account", a.Name, "steamId", sa.SteamID)
		p.r.Recorder.Eventf(a, nil, corev1.EventTypeNormal, EventTokenReset, "ResetLoginToken",
			"Steam reported the token as expired; reset it")
	}
	_, err := p.r.patchStatus(ctx, a, func(s *spawnpointv1alpha1.SteamServerAccountStatus) {
		s.LastCheckedAt = &now
		s.TokenSecretRef = spawnpointv1alpha1.SteamTokenSecretName(a.Name)
		switch {
		case s.AssignedTo != "":
			s.Phase = spawnpointv1alpha1.SteamAccountPhaseAssigned
		default:
			s.Phase = spawnpointv1alpha1.SteamAccountPhaseFree
		}
		if sa.IsExpired && !reset {
			p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionTokenReady, metav1.ConditionFalse, ReasonTokenExpired,
				"Steam reports the token as expired; it is reset once the GameServer is gone")
		} else {
			p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionTokenReady, metav1.ConditionTrue, ReasonTokenValid,
				"the token Secret holds the account's current token")
		}
		p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionSynced, metav1.ConditionTrue, ReasonInSync,
			"the account matches GetAccountList")
	})
	return err
}

// steamError records a failed Steam call on the account (best effort, the pass fails anyway).
func (p *poolPass) steamError(ctx context.Context, a *spawnpointv1alpha1.SteamServerAccount, callErr error) {
	if a.Status.AssignedTo != "" {
		// The assigned server keeps running with its token; nothing about it changed.
		return
	}
	reason := ReasonSteamError
	msg := callErr.Error()
	if a.Status.SteamID == "" {
		msg = "creating the Steam account failed: " + msg
	}
	_, err := p.r.patchStatus(ctx, a, func(s *spawnpointv1alpha1.SteamServerAccountStatus) {
		if s.SteamID == "" {
			p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionTokenReady, metav1.ConditionFalse, reason, msg)
		} else {
			p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionSynced, metav1.ConditionFalse, reason, msg)
		}
	})
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Could not record the Steam error on the account", "account", a.Name, "error", err.Error())
	}
}

// deleteOrphans deletes Steam accounts with this namespace's memo prefix that belong to no CR. The
// CRs are listed past the cache, so an account created a moment ago is never taken for an orphan.
func (p *poolPass) deleteOrphans(ctx context.Context, steamAccounts []steam.Account) error {
	prefix := spawnpointv1alpha1.SteamAccountMemo(p.ns, "")
	var candidates []steam.Account
	for _, sa := range steamAccounts {
		if !sa.IsDeleted && strings.HasPrefix(sa.Memo, prefix) {
			candidates = append(candidates, sa)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	current := &spawnpointv1alpha1.SteamServerAccountList{}
	if err := p.r.APIReader.List(ctx, current, client.InNamespace(p.ns)); err != nil {
		return err
	}
	ids := map[string]bool{}
	pending := map[string]bool{}
	for _, a := range current.Items {
		if a.Status.SteamID != "" {
			ids[a.Status.SteamID] = true
		} else {
			pending[a.Spec.Memo] = true
		}
	}
	log := logf.FromContext(ctx)
	for _, sa := range candidates {
		if ids[sa.SteamID] || pending[sa.Memo] {
			continue
		}
		if err := p.r.Steam.DeleteAccount(ctx, sa.SteamID); err != nil {
			return err
		}
		log.Info("Deleted orphaned Steam account (Spawnpoint memo, no SteamServerAccount)", "steamId", sa.SteamID, "memo", sa.Memo)
	}
	return nil
}

// target computes the pool's target size (spec §6.5): the largest autoscaler maximum over the
// templates that require a token (all fleets together are bound by the MetalLB pool, so the
// largest, not the sum), at least the assigned accounts, plus the reserve (if any of that is
// above zero), within min and max.
func (p *poolPass) target(ctx context.Context, live []*spawnpointv1alpha1.SteamServerAccount) (int, error) {
	templates := &spawnpointv1alpha1.ServerTemplateList{}
	if err := p.r.List(ctx, templates, client.InNamespace(p.ns)); err != nil {
		return 0, err
	}
	demand := int32(0)
	for i := range templates.Items {
		t := &templates.Items[i]
		if !t.DeletionTimestamp.IsZero() || EffectiveSteamToken(t, p.r.Config.SteamToken) != spawnpointv1alpha1.SteamTokenRequired {
			continue
		}
		if bufferSize(t) > 0 {
			demand = max(demand, maxServers(t, p.r.Config.FleetMaxReplicas))
		}
	}
	assigned := 0
	for _, a := range live {
		if a.Status.AssignedTo != "" {
			assigned++
		}
	}
	want := max(int(demand), assigned)
	if want > 0 {
		// No reserve while nothing needs tokens.
		want += int(p.r.Config.Reserve)
	}
	return min(max(want, int(p.r.Config.Min)), int(p.r.Config.Max)), nil
}

// usable reports whether an account counts towards the pool size.
func usable(a *spawnpointv1alpha1.SteamServerAccount) bool {
	return a.Status.Phase != spawnpointv1alpha1.SteamAccountPhaseFailed
}

// grow creates CRs up to the target. Their Steam accounts follow in the next pass.
func (p *poolPass) grow(ctx context.Context, live []*spawnpointv1alpha1.SteamServerAccount, target int) error {
	n := 0
	for _, a := range live {
		if usable(a) {
			n++
		}
	}
	if n >= target {
		return nil
	}
	taken := map[string]bool{}
	for _, a := range p.accounts {
		taken[a.Name] = true
	}
	log := logf.FromContext(ctx)
	next := 1
	for ; n < target; n++ {
		var name string
		for ; next <= 9999; next++ {
			if candidate := fmt.Sprintf("gslt-%d-%04d", p.r.Config.AppID, next); !taken[candidate] {
				name = candidate
				break
			}
		}
		if name == "" {
			return errors.New("no free SteamServerAccount name left")
		}
		taken[name] = true
		a := &spawnpointv1alpha1.SteamServerAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  p.ns,
				Labels:     map[string]string{spawnpointv1alpha1.LabelSteamAppID: fmt.Sprint(p.r.Config.AppID), labelName: appName, labelManagedBy: appName},
				Finalizers: []string{spawnpointv1alpha1.SteamAccountFinalizer},
			},
			Spec: spawnpointv1alpha1.SteamServerAccountSpec{AppID: p.r.Config.AppID, Memo: spawnpointv1alpha1.SteamAccountMemo(p.ns, name)},
		}
		if err := p.r.Create(ctx, a); err != nil {
			return err
		}
		log.Info("Created SteamServerAccount, the pool is below its target", "account", name, "target", target)
	}
	return nil
}

// shrink marks the accounts above the target with Surplus and deletes those that have been surplus
// for the shrink delay. Failed accounts without assignment are always surplus.
func (p *poolPass) shrink(ctx context.Context, live []*spawnpointv1alpha1.SteamServerAccount, target int) error {
	surplus := map[string]string{}
	var usableAccounts, candidates []*spawnpointv1alpha1.SteamServerAccount
	for _, a := range live {
		switch {
		case !usable(a):
			if a.Status.AssignedTo == "" {
				surplus[a.Name] = ReasonFailedAccount
			}
		default:
			usableAccounts = append(usableAccounts, a)
			if a.Status.AssignedTo == "" {
				candidates = append(candidates, a)
			}
		}
	}
	if extra := len(usableAccounts) - target; extra > 0 {
		// Not yet created first, then expired, then free; the largest names first.
		rank := func(a *spawnpointv1alpha1.SteamServerAccount) int {
			switch {
			case a.Status.SteamID == "":
				return 0
			case a.Status.Phase == spawnpointv1alpha1.SteamAccountPhaseExpired:
				return 1
			}
			return 2
		}
		slices.SortFunc(candidates, func(a, b *spawnpointv1alpha1.SteamServerAccount) int {
			return cmp.Or(cmp.Compare(rank(a), rank(b)), strings.Compare(b.Name, a.Name))
		})
		for _, a := range candidates[:min(extra, len(candidates))] {
			surplus[a.Name] = ReasonAboveTarget
		}
	}

	log := logf.FromContext(ctx)
	for _, a := range live {
		reason, isSurplus := surplus[a.Name]
		cond := meta.FindStatusCondition(a.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionSurplus)
		if !isSurplus {
			if cond != nil && cond.Status == metav1.ConditionTrue {
				if _, err := p.r.patchStatus(ctx, a, func(s *spawnpointv1alpha1.SteamServerAccountStatus) {
					p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionSurplus, metav1.ConditionFalse, ReasonWithinTarget,
						"the account is needed for the pool's target size")
				}); err != nil {
					return err
				}
			}
			continue
		}
		if cond == nil || cond.Status != metav1.ConditionTrue {
			msg := fmt.Sprintf("above the pool's target size %d; deleted after %s", target, p.r.Config.ShrinkDelay)
			if reason == ReasonFailedAccount {
				msg = fmt.Sprintf("the account failed; deleted after %s", p.r.Config.ShrinkDelay)
			}
			if _, err := p.r.patchStatus(ctx, a, func(s *spawnpointv1alpha1.SteamServerAccountStatus) {
				p.r.setCondition(a, s, spawnpointv1alpha1.SteamAccountConditionSurplus, metav1.ConditionTrue, reason, msg)
			}); err != nil {
				return err
			}
			cond = meta.FindStatusCondition(a.Status.Conditions, spawnpointv1alpha1.SteamAccountConditionSurplus)
		}
		deadline := cond.LastTransitionTime.Add(p.r.Config.ShrinkDelay)
		if deadline.After(p.now) {
			p.wakeAt(deadline)
			continue
		}
		// The resourceVersion precondition lets a concurrent claim win.
		if err := p.r.Delete(ctx, a, client.Preconditions{UID: new(a.UID), ResourceVersion: new(a.ResourceVersion)}); client.IgnoreNotFound(err) != nil {
			return err
		}
		log.Info("Deleted surplus SteamServerAccount", "account", a.Name, "reason", reason, "target", target)
	}
	return nil
}

// gameServerExists reports whether a GameServer exists. A miss in the cache is confirmed past the
// cache: a GameServer created a moment ago may not be cached yet.
func (r *SteamServerAccountReconciler) gameServerExists(ctx context.Context, ns, name string) (bool, error) {
	key := types.NamespacedName{Namespace: ns, Name: name}
	err := r.Get(ctx, key, &agonesv1.GameServer{})
	if err == nil {
		return true, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	err = r.APIReader.Get(ctx, key, &agonesv1.GameServer{})
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err):
		return false, nil
	}
	return false, err
}

// ensureTokenSecret writes the token into the account's Secret (created with an owner reference
// on the account). A foreign Secret of that name is never taken over.
func (r *SteamServerAccountReconciler) ensureTokenSecret(ctx context.Context, a *spawnpointv1alpha1.SteamServerAccount,
	token steam.Token) error {
	name := spawnpointv1alpha1.SteamTokenSecretName(a.Name)
	data := map[string][]byte{spawnpointv1alpha1.SteamTokenSecretKey: []byte(token.Value())}
	existing := &corev1.Secret{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: name}, existing)
	switch {
	case apierrors.IsNotFound(err):
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: a.Namespace,
				Labels:    map[string]string{spawnpointv1alpha1.LabelSteamAccount: a.Name, labelName: appName, labelManagedBy: appName},
			},
			Type: corev1.SecretTypeOpaque,
			Data: data,
		}
		if err := controllerutil.SetControllerReference(a, secret, r.Scheme); err != nil {
			return err
		}
		return r.Create(ctx, secret)
	case err != nil:
		return err
	case !metav1.IsControlledBy(existing, a):
		return fmt.Errorf("secret %s exists but does not belong to SteamServerAccount %s", name, a.Name)
	case maps.EqualFunc(existing.Data, data, func(x, y []byte) bool { return string(x) == string(y) }):
		return nil
	}
	existing.Data = data
	return r.Update(ctx, existing)
}

// patchStatus applies mutate to the status and writes it if it changed. The patch carries the
// resourceVersion, so a concurrent claim yields a conflict instead of being overwritten. On
// success a holds the new status.
func (r *SteamServerAccountReconciler) patchStatus(ctx context.Context, a *spawnpointv1alpha1.SteamServerAccount,
	mutate func(*spawnpointv1alpha1.SteamServerAccountStatus)) (bool, error) {
	before := a.DeepCopy()
	mutate(&a.Status)
	a.Status.ObservedGeneration = a.Generation
	if equality.Semantic.DeepEqual(before.Status, a.Status) {
		return false, nil
	}
	if err := r.Status().Patch(ctx, a, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		a.Status = before.Status
		return false, err
	}
	return true, nil
}

func (r *SteamServerAccountReconciler) setCondition(a *spawnpointv1alpha1.SteamServerAccount, s *spawnpointv1alpha1.SteamServerAccountStatus,
	condType string, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&s.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: a.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
	})
}

func (r *SteamServerAccountReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// toPool maps any object to the pool request of its namespace.
func toPool(_ context.Context, obj client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: poolKeyName}}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *SteamServerAccountReconciler) SetupWithManager(mgr ctrl.Manager) error {
	onlyDeletes := predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(e event.UpdateEvent) bool { return !e.ObjectNew.GetDeletionTimestamp().IsZero() },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("steamserveraccount").
		Watches(&spawnpointv1alpha1.SteamServerAccount{}, handler.EnqueueRequestsFromMapFunc(toPool)).
		// Size changes of the pool.
		Watches(&spawnpointv1alpha1.ServerTemplate{}, handler.EnqueueRequestsFromMapFunc(toPool),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// Releases: a GameServer going away frees its account.
		Watches(&agonesv1.GameServer{}, handler.EnqueueRequestsFromMapFunc(toPool), builder.WithPredicates(onlyDeletes)).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 1,
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Second, 5*time.Minute),
		}).
		Complete(r)
}
