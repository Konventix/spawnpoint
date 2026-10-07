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

package ui

import (
	"cmp"
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/controller"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/versionwatch"
)

// snapshot is everything the pages show, read once per request from the cache. Only fields that
// are not credentials are copied out of the objects; the templates never see an object itself.
type snapshot struct {
	Now       time.Time
	Templates []templateView
	Servers   []serverView
	// ServerGroups are Servers by template (sorted by template name).
	ServerGroups []serverGroup
	Leases       []leaseView
	Builds       []buildView
	Accounts     []accountView
	Health       health

	LeasePhases   []phaseCount
	AccountPhases []phaseCount
	ServerStates  []phaseCount
	LatestBuild   *buildView
	BuildsRunning []buildView
	Addresses     addressUsage
	Leader        leaderView
	API           apiView
	GaveUp        []gaveUpView
	Watcher       watcherView
	// Banners are the warnings shown on top of every page: version watcher stale or missing, a
	// template serving a build Steam no longer accepts (clients cannot join).
	Banners []string
}

type phaseCount struct {
	Phase string `json:"phase"`
	Count int    `json:"count"`
}

type templateView struct {
	Name          string `json:"name"`
	Game          string `json:"game"`
	BuildPolicy   string `json:"buildPolicy"`
	PromotedBuild string `json:"promotedBuild,omitempty"`
	ActiveBuild   string `json:"activeBuild,omitempty"`
	// LatestVerified is the build buildPolicy auto would pick (newest Verified of the game).
	LatestVerified string `json:"latestVerified,omitempty"`
	BufferSize     int32  `json:"bufferSize"`
	Ready          int    `json:"ready"`
	Allocated      int    `json:"allocated"`
	Total          int    `json:"total"`
	FleetReplicas  int32  `json:"fleetReplicas"`
	// Drift: auto policy and the active build is not the newest Verified one.
	Drift         bool   `json:"drift"`
	Condition     string `json:"condition,omitempty"`
	ConditionOK   bool   `json:"conditionOk"`
	PoolExhausted bool   `json:"poolExhausted"`
	Leases        int    `json:"activeLeases"`
	// ReportedVersion is the active build's reportedVersion.
	ReportedVersion string `json:"reportedVersion,omitempty"`
	// Outdated: Steam requires a newer version than the active build's (condition UpToDate False);
	// OutdatedMessage is the condition's message ("Steam requires version ..., this build reports ...").
	Outdated        bool   `json:"outdated"`
	OutdatedMessage string `json:"outdatedMessage,omitempty"`
	// VersionChecked: the active build has the condition UpToDate (the controller's version check ran).
	VersionChecked bool `json:"versionChecked"`
}

type serverGroup struct {
	Template string
	Servers  []serverView
}

type serverView struct {
	Name     string
	Template string
	State    string
	Address  string
	Build    string
	Lease    string
	Labels   []kv
	Node     string
	Created  time.Time
}

type kv struct {
	Key, Value string
}

type leaseView struct {
	Name          string
	Phase         string
	Template      string
	Endpoint      string
	TVEndpoint    string
	GameServer    string
	Build         string
	Labels        []kv
	Created       time.Time
	AllocatedAt   *time.Time
	ExpiresAt     *time.Time
	FinishedAt    *time.Time
	NotifiedPhase string
	Reason        string
	Terminal      bool
}

type buildView struct {
	Name            string     `json:"name"`
	Game            string     `json:"game"`
	BuildID         string     `json:"buildId"`
	Branch          string     `json:"branch"`
	Phase           string     `json:"phase"`
	ReportedVersion string     `json:"reportedVersion,omitempty"`
	Created         time.Time  `json:"-"`
	StartedAt       *time.Time `json:"startedAt,omitempty"`
	FinishedAt      *time.Time `json:"finishedAt,omitempty"`
	NotifiedPhase   string     `json:"-"`
	ActiveIn        []string   `json:"activeIn,omitempty"`
	PromotedIn      []string   `json:"-"`
	Servers         int        `json:"-"`
	Reason          string     `json:"-"`
	InProgress      bool       `json:"inProgress"`
}

// Duration is the time from start to finish (or until now while it runs).
func (b buildView) Duration(now time.Time) time.Duration {
	if b.StartedAt == nil {
		return 0
	}
	end := now
	if b.FinishedAt != nil {
		end = *b.FinishedAt
	}
	return end.Sub(*b.StartedAt)
}

type accountView struct {
	Name          string
	AppID         int32
	Phase         string
	AssignedTo    string
	AssignedAt    *time.Time
	LastCheckedAt *time.Time
	TokenReady    string
	Created       time.Time
}

type addressUsage struct {
	Used     int `json:"used"`
	Pending  int `json:"pending"`
	PoolSize int `json:"poolSize"`
}

type leaderView struct {
	Found    bool       `json:"found"`
	Holder   string     `json:"holder,omitempty"`
	RenewAt  *time.Time `json:"renewTime,omitempty"`
	Expired  bool       `json:"expired"`
	Duration int32      `json:"leaseDurationSeconds,omitempty"`
}

type apiView struct {
	Found   bool  `json:"found"`
	Ready   int32 `json:"ready"`
	Desired int32 `json:"desired"`
}

// watcherView is the version watcher's heartbeat (ConfigMap spawnpoint-version-watcher).
type watcherView struct {
	Found       bool       `json:"found"`
	LastSuccess *time.Time `json:"lastSuccess,omitempty"`
	Branch      string     `json:"branch,omitempty"`
	BuildID     string     `json:"buildId,omitempty"`
	Stale       bool       `json:"stale"`
}

type gaveUpView struct {
	Kind    string    `json:"kind"`
	Name    string    `json:"name"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

var (
	leasePhaseOrder = []spawnpointv1alpha1.LeasePhase{
		spawnpointv1alpha1.LeasePhasePending, spawnpointv1alpha1.LeasePhaseAllocating, spawnpointv1alpha1.LeasePhaseReady,
		spawnpointv1alpha1.LeasePhaseReleased, spawnpointv1alpha1.LeasePhaseExpired, spawnpointv1alpha1.LeasePhaseFailed,
	}
	accountPhaseOrder = []spawnpointv1alpha1.SteamAccountPhase{
		spawnpointv1alpha1.SteamAccountPhaseFree, spawnpointv1alpha1.SteamAccountPhaseAssigned,
		spawnpointv1alpha1.SteamAccountPhaseExpired, spawnpointv1alpha1.SteamAccountPhaseFailed,
	}
	// accountPhaseNew is shown for accounts whose Steam account is not created yet (empty phase).
	accountPhaseNew = "Creating"
)

// reservedLabelPrefixes are left out of the label column: they are Spawnpoint's and Agones' own
// bookkeeping, the rest came from the lease (spec §5.2, e.g. konventix.match-id).
var reservedLabelPrefixes = []string{"spawnpoint.sxcs.de", "agones.dev", "kubernetes.io", "k8s.io", "app.kubernetes.io"}

func isReservedLabel(key string) bool {
	prefix, _, ok := strings.Cut(key, "/")
	if !ok {
		return false
	}
	for _, r := range reservedLabelPrefixes {
		if prefix == r || strings.HasSuffix(prefix, "."+r) {
			return true
		}
	}
	return false
}

func sortedKV[V ~string](m map[string]V, skipReserved bool) []kv {
	out := make([]kv, 0, len(m))
	for k, v := range m {
		if skipReserved && isReservedLabel(k) {
			continue
		}
		out = append(out, kv{Key: k, Value: string(v)})
	}
	slices.SortFunc(out, func(a, b kv) int { return strings.Compare(a.Key, b.Key) })
	return out
}

func timePtr(t *metav1.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	v := t.Time
	return &v
}

// compareBuildIDs compares Steam build IDs as numbers (spec §5.1).
func compareBuildIDs(a, b string) int {
	x, okA := new(big.Int).SetString(a, 10)
	y, okB := new(big.Int).SetString(b, 10)
	if !okA || !okB {
		return strings.Compare(a, b)
	}
	return x.Cmp(y)
}

func newerBuild(a, b *spawnpointv1alpha1.GameBuild) int {
	return cmp.Or(compareBuildIDs(a.Spec.BuildID, b.Spec.BuildID), strings.Compare(a.Name, b.Name))
}

func buildInProgress(p spawnpointv1alpha1.GameBuildPhase) bool {
	return p != spawnpointv1alpha1.GameBuildPhaseVerified && p != spawnpointv1alpha1.GameBuildPhaseFailed
}

func leaseTerminal(p spawnpointv1alpha1.LeasePhase) bool {
	return p == spawnpointv1alpha1.LeasePhaseReleased || p == spawnpointv1alpha1.LeasePhaseExpired ||
		p == spawnpointv1alpha1.LeasePhaseFailed
}

func conditionReason(conds []metav1.Condition, t string) string {
	if c := meta.FindStatusCondition(conds, t); c != nil {
		return c.Reason
	}
	return ""
}

// collect reads every object the pages show from r (the cache) and builds the snapshot.
func collect(ctx context.Context, r client.Reader, cfg Config, now time.Time) (*snapshot, error) {
	ns := client.InNamespace(cfg.Namespace)
	var (
		templates spawnpointv1alpha1.ServerTemplateList
		builds    spawnpointv1alpha1.GameBuildList
		leases    spawnpointv1alpha1.ServerLeaseList
		accounts  spawnpointv1alpha1.SteamServerAccountList
		gss       agonesv1.GameServerList
		fleets    agonesv1.FleetList
		services  corev1.ServiceList
		events    eventsv1.EventList
	)
	for _, l := range []struct {
		what string
		list client.ObjectList
		opts []client.ListOption
	}{
		{"ServerTemplates", &templates, nil},
		{"GameBuilds", &builds, nil},
		{"ServerLeases", &leases, nil},
		{"SteamServerAccounts", &accounts, nil},
		{"GameServers", &gss, nil},
		{"Fleets", &fleets, nil},
		{"Services", &services, []client.ListOption{client.MatchingLabels{labelComponent: ServiceComponent}}},
		{"Events", &events, nil},
	} {
		if err := r.List(ctx, l.list, append(l.opts, ns)...); err != nil {
			return nil, fmt.Errorf("list %s: %w", l.what, err)
		}
	}
	var leader coordinationv1.Lease
	leaderErr := r.Get(ctx, client.ObjectKey{Namespace: cfg.Release(), Name: cfg.LeaderLease}, &leader)
	if leaderErr != nil && !apierrors.IsNotFound(leaderErr) {
		return nil, fmt.Errorf("get Lease %s: %w", cfg.LeaderLease, leaderErr)
	}
	var heartbeat corev1.ConfigMap
	watcherErr := r.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: versionwatch.HeartbeatConfigMap}, &heartbeat)
	if watcherErr != nil && !apierrors.IsNotFound(watcherErr) {
		return nil, fmt.Errorf("get ConfigMap %s: %w", versionwatch.HeartbeatConfigMap, watcherErr)
	}
	var apiDeploy appsv1.Deployment
	apiErr := r.Get(ctx, client.ObjectKey{Namespace: cfg.Release(), Name: cfg.APIDeployment}, &apiDeploy)
	if apiErr != nil && !apierrors.IsNotFound(apiErr) {
		return nil, fmt.Errorf("get Deployment %s: %w", cfg.APIDeployment, apiErr)
	}

	s := &snapshot{Now: now}
	s.Leader = leaderOf(&leader, leaderErr == nil, now)
	if apiErr == nil {
		s.API = apiView{Found: true, Ready: apiDeploy.Status.ReadyReplicas, Desired: 1}
		if apiDeploy.Spec.Replicas != nil {
			s.API.Desired = *apiDeploy.Spec.Replicas
		}
	}
	s.Builds, s.LatestBuild, s.BuildsRunning = buildsOf(builds.Items)
	s.Servers, s.ServerStates = serversOf(gss.Items)
	for _, gs := range s.Servers {
		if n := len(s.ServerGroups); n == 0 || s.ServerGroups[n-1].Template != gs.Template {
			s.ServerGroups = append(s.ServerGroups, serverGroup{Template: gs.Template})
		}
		g := &s.ServerGroups[len(s.ServerGroups)-1]
		g.Servers = append(g.Servers, gs)
	}
	s.Leases, s.LeasePhases = leasesOf(leases.Items)
	s.Accounts, s.AccountPhases = accountsOf(accounts.Items)
	s.Templates = templatesOf(templates.Items, builds.Items, fleets.Items, s.Servers, s.Leases)
	for i := range s.Builds {
		b := &s.Builds[i]
		for _, t := range s.Templates {
			if t.ActiveBuild == b.Name {
				b.ActiveIn = append(b.ActiveIn, t.Name)
			}
			if t.PromotedBuild == b.Name {
				b.PromotedIn = append(b.PromotedIn, t.Name)
			}
		}
		for _, gs := range s.Servers {
			if gs.Build == b.Name {
				b.Servers++
			}
		}
	}
	s.Addresses = addressUsage{PoolSize: cfg.AddressPoolSize}
	for _, svc := range services.Items {
		if svc.DeletionTimestamp != nil {
			continue
		}
		if len(svc.Status.LoadBalancer.Ingress) > 0 && svc.Status.LoadBalancer.Ingress[0].IP != "" {
			s.Addresses.Used++
		} else {
			s.Addresses.Pending++
		}
	}
	s.GaveUp = gaveUpOf(events.Items, now.Add(-cfg.WebhookWindow))
	if watcherErr == nil {
		s.Watcher = watcherOf(&heartbeat, now, cfg.WatcherStaleAfter)
	}
	s.Health = evaluate(s)
	for _, c := range s.Health.Checks {
		if c.Status != StatusOK && (c.Name == checkNameWatcher || c.Name == checkNameSteamVersion) {
			s.Banners = append(s.Banners, c.Title+": "+c.Message)
		}
	}
	return s, nil
}

func watcherOf(cm *corev1.ConfigMap, now time.Time, staleAfter time.Duration) watcherView {
	v := watcherView{Found: true, Stale: true}
	if hb, ok := versionwatch.HeartbeatOf(cm); ok {
		t := hb.LastSuccess
		v.LastSuccess, v.Branch, v.BuildID = &t, hb.Branch, hb.BuildID
		v.Stale = now.Sub(t) > staleAfter
	}
	return v
}

func leaderOf(l *coordinationv1.Lease, found bool, now time.Time) leaderView {
	if !found {
		return leaderView{}
	}
	v := leaderView{Found: true}
	if l.Spec.HolderIdentity != nil {
		// controller-runtime writes <pod>_<uuid>; the pod name is what helps.
		v.Holder, _, _ = strings.Cut(*l.Spec.HolderIdentity, "_")
	}
	if l.Spec.LeaseDurationSeconds != nil {
		v.Duration = *l.Spec.LeaseDurationSeconds
	}
	if l.Spec.RenewTime != nil {
		t := l.Spec.RenewTime.Time
		v.RenewAt = &t
	}
	v.Expired = v.Holder == "" || v.RenewAt == nil ||
		now.After(v.RenewAt.Add(time.Duration(max(v.Duration, 1))*time.Second))
	return v
}

func buildsOf(items []spawnpointv1alpha1.GameBuild) ([]buildView, *buildView, []buildView) {
	sorted := make([]*spawnpointv1alpha1.GameBuild, 0, len(items))
	for i := range items {
		sorted = append(sorted, &items[i])
	}
	// Newest first.
	slices.SortFunc(sorted, func(a, b *spawnpointv1alpha1.GameBuild) int { return newerBuild(b, a) })
	out := make([]buildView, 0, len(sorted))
	var running []buildView
	for _, gb := range sorted {
		phase := gb.Status.Phase
		if phase == "" {
			phase = spawnpointv1alpha1.GameBuildPhasePending
		}
		v := buildView{
			Name: gb.Name, Game: string(gb.Spec.Game), BuildID: gb.Spec.BuildID, Branch: cmp.Or(gb.Spec.Branch, "public"),
			Phase: string(phase), ReportedVersion: gb.Status.ReportedVersion, Created: gb.CreationTimestamp.Time,
			StartedAt: timePtr(gb.Status.StartedAt), FinishedAt: timePtr(gb.Status.FinishedAt),
			NotifiedPhase: string(gb.Status.NotifiedPhase), InProgress: buildInProgress(phase),
		}
		if phase == spawnpointv1alpha1.GameBuildPhaseFailed {
			for _, c := range gb.Status.Conditions {
				if c.Status == metav1.ConditionFalse {
					v.Reason = c.Reason
					break
				}
			}
		}
		out = append(out, v)
		if v.InProgress {
			running = append(running, v)
		}
	}
	var latest *buildView
	if len(out) > 0 {
		latest = &out[0]
	}
	return out, latest, running
}

func serversOf(items []agonesv1.GameServer) ([]serverView, []phaseCount) {
	out := make([]serverView, 0, len(items))
	states := map[string]int{}
	for i := range items {
		gs := &items[i]
		state := string(gs.Status.State)
		if state == "" {
			state = string(agonesv1.GameServerStateCreating)
		}
		v := serverView{
			Name: gs.Name, Template: gs.Labels[spawnpointv1alpha1.LabelTemplate], State: state,
			Build: gs.Labels[spawnpointv1alpha1.LabelGameBuild], Lease: gs.Labels[spawnpointv1alpha1.LabelLease],
			Labels: sortedKV(gs.Labels, true), Node: gs.Status.NodeName, Created: gs.CreationTimestamp.Time,
		}
		// Only the public address annotation; never the other agones.dev/sdk-* ones (RCON password).
		if ip := gs.Annotations[spawnpointv1alpha1.AnnotationPublicAddress]; ip != "" {
			v.Address = fmt.Sprintf("%s:%d", ip, controller.GamePort)
		}
		if v.Template == "" {
			v.Template = gs.Labels[agonesv1.FleetNameLabel]
		}
		states[state]++
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b serverView) int {
		return cmp.Or(strings.Compare(a.Template, b.Template), stateRank(a.State)-stateRank(b.State), strings.Compare(a.Name, b.Name))
	})
	counts := make([]phaseCount, 0, len(states))
	for st, n := range states {
		counts = append(counts, phaseCount{Phase: st, Count: n})
	}
	slices.SortFunc(counts, func(a, b phaseCount) int { return stateRank(a.Phase) - stateRank(b.Phase) })
	return out, counts
}

func stateRank(s string) int {
	switch agonesv1.GameServerState(s) {
	case agonesv1.GameServerStateAllocated:
		return 0
	case agonesv1.GameServerStateReady:
		return 1
	case agonesv1.GameServerStateReserved:
		return 2
	case agonesv1.GameServerStateUnhealthy, agonesv1.GameServerStateError:
		return 4
	case agonesv1.GameServerStateShutdown:
		return 5
	default:
		return 3
	}
}

func leasesOf(items []spawnpointv1alpha1.ServerLease) ([]leaseView, []phaseCount) {
	out := make([]leaseView, 0, len(items))
	counts := map[spawnpointv1alpha1.LeasePhase]int{}
	for i := range items {
		l := &items[i]
		phase := l.Status.Phase
		if phase == "" {
			phase = spawnpointv1alpha1.LeasePhasePending
		}
		counts[phase]++
		v := leaseView{
			Name: l.Name, Phase: string(phase), Template: l.Spec.TemplateRef, GameServer: l.Status.GameServerName,
			Build: l.Status.Build, Labels: sortedKV(l.Spec.Labels, false), Created: l.CreationTimestamp.Time,
			AllocatedAt: timePtr(l.Status.AllocatedAt), ExpiresAt: timePtr(l.Status.ExpiresAt),
			FinishedAt: timePtr(l.Status.FinishedAt), NotifiedPhase: string(l.Status.NotifiedPhase),
			Terminal: leaseTerminal(phase),
		}
		if e := l.Status.Endpoint; e != nil && e.Host != "" {
			v.Endpoint = fmt.Sprintf("%s:%d", e.Host, e.Port)
			if e.TVPort != 0 {
				v.TVEndpoint = fmt.Sprintf("%s:%d", e.Host, e.TVPort)
			}
		}
		if phase != spawnpointv1alpha1.LeasePhaseReady {
			v.Reason = cmp.Or(conditionReason(l.Status.Conditions, "Ready"), conditionReason(l.Status.Conditions, "Allocated"))
		}
		out = append(out, v)
	}
	// Active leases first, newest first within each group.
	slices.SortFunc(out, func(a, b leaseView) int {
		if a.Terminal != b.Terminal {
			if a.Terminal {
				return 1
			}
			return -1
		}
		return cmp.Or(b.Created.Compare(a.Created), strings.Compare(a.Name, b.Name))
	})
	pc := make([]phaseCount, 0, len(leasePhaseOrder))
	for _, p := range leasePhaseOrder {
		pc = append(pc, phaseCount{Phase: string(p), Count: counts[p]})
	}
	return out, pc
}

func accountsOf(items []spawnpointv1alpha1.SteamServerAccount) ([]accountView, []phaseCount) {
	out := make([]accountView, 0, len(items))
	counts := map[string]int{}
	for i := range items {
		a := &items[i]
		phase := cmp.Or(string(a.Status.Phase), accountPhaseNew)
		counts[phase]++
		v := accountView{
			Name: a.Name, AppID: a.Spec.AppID, Phase: phase, AssignedTo: a.Status.AssignedTo,
			AssignedAt: timePtr(a.Status.AssignedAt), LastCheckedAt: timePtr(a.Status.LastCheckedAt),
			Created: a.CreationTimestamp.Time,
		}
		if c := meta.FindStatusCondition(a.Status.Conditions, "TokenReady"); c != nil {
			v.TokenReady = c.Reason
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b accountView) int { return strings.Compare(a.Name, b.Name) })
	pc := make([]phaseCount, 0, len(accountPhaseOrder)+1)
	for _, p := range accountPhaseOrder {
		pc = append(pc, phaseCount{Phase: string(p), Count: counts[string(p)]})
	}
	if n := counts[accountPhaseNew]; n > 0 {
		pc = append(pc, phaseCount{Phase: accountPhaseNew, Count: n})
	}
	return out, pc
}

func templatesOf(items []spawnpointv1alpha1.ServerTemplate, builds []spawnpointv1alpha1.GameBuild,
	fleets []agonesv1.Fleet, servers []serverView, leases []leaseView) []templateView {
	newestVerified := map[string]*spawnpointv1alpha1.GameBuild{}
	buildsByName := map[string]*spawnpointv1alpha1.GameBuild{}
	for i := range builds {
		gb := &builds[i]
		buildsByName[gb.Name] = gb
		if gb.Status.Phase != spawnpointv1alpha1.GameBuildPhaseVerified || gb.DeletionTimestamp != nil {
			continue
		}
		game := string(gb.Spec.Game)
		if cur := newestVerified[game]; cur == nil || newerBuild(gb, cur) > 0 {
			newestVerified[game] = gb
		}
	}
	fleetReplicas := map[string]int32{}
	for _, f := range fleets {
		fleetReplicas[f.Name] = f.Spec.Replicas
	}
	out := make([]templateView, 0, len(items))
	for i := range items {
		t := &items[i]
		v := templateView{
			Name: t.Name, Game: string(t.Spec.Game), BuildPolicy: cmp.Or(string(t.Spec.BuildPolicy), string(spawnpointv1alpha1.BuildPolicyAuto)),
			PromotedBuild: t.Spec.PromotedBuild, ActiveBuild: t.Status.ActiveBuild,
			FleetReplicas: fleetReplicas[cmp.Or(t.Status.FleetRef, t.Name)],
		}
		if t.Spec.BufferSize != nil {
			v.BufferSize = *t.Spec.BufferSize
		}
		if nv := newestVerified[v.Game]; nv != nil {
			v.LatestVerified = nv.Name
		}
		v.Drift = v.BuildPolicy == string(spawnpointv1alpha1.BuildPolicyAuto) && v.LatestVerified != "" &&
			v.ActiveBuild != v.LatestVerified
		if c := meta.FindStatusCondition(t.Status.Conditions, "Ready"); c != nil {
			v.Condition, v.ConditionOK = c.Reason, c.Status == metav1.ConditionTrue
		}
		v.PoolExhausted = meta.IsStatusConditionTrue(t.Status.Conditions, "PoolExhausted")
		if gb := buildsByName[v.ActiveBuild]; gb != nil {
			v.ReportedVersion = gb.Status.ReportedVersion
			if c := meta.FindStatusCondition(gb.Status.Conditions, spawnpointv1alpha1.GameBuildConditionUpToDate); c != nil {
				v.VersionChecked = true
				if c.Status == metav1.ConditionFalse {
					v.Outdated, v.OutdatedMessage = true, c.Message
				}
			}
		}
		for _, gs := range servers {
			if gs.Template != t.Name {
				continue
			}
			v.Total++
			switch agonesv1.GameServerState(gs.State) {
			case agonesv1.GameServerStateReady:
				v.Ready++
			case agonesv1.GameServerStateAllocated:
				v.Allocated++
			}
		}
		for _, l := range leases {
			if l.Template == t.Name && !l.Terminal {
				v.Leases++
			}
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b templateView) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func eventTime(e *eventsv1.Event) time.Time {
	switch {
	case e.Series != nil && !e.Series.LastObservedTime.IsZero():
		return e.Series.LastObservedTime.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	case !e.DeprecatedLastTimestamp.IsZero():
		return e.DeprecatedLastTimestamp.Time
	default:
		return e.CreationTimestamp.Time
	}
}

func gaveUpOf(items []eventsv1.Event, since time.Time) []gaveUpView {
	var out []gaveUpView
	for i := range items {
		e := &items[i]
		if e.Reason != EventWebhookGaveUp {
			continue
		}
		at := eventTime(e)
		if at.Before(since) {
			continue
		}
		out = append(out, gaveUpView{Kind: e.Regarding.Kind, Name: e.Regarding.Name, Message: e.Note, At: at})
	}
	slices.SortFunc(out, func(a, b gaveUpView) int { return b.At.Compare(a.At) })
	return out
}
