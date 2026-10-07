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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/versionwatch"
)

// Values that must never appear on a page: the RCON password annotation of a GameServer, the
// credentials Secret of its lease and a GSLT token Secret.
const (
	rconPassword = "rcon-SECRET-7f3a9c"
	serverPass   = "server-SECRET-41b2"
	gsltToken    = "GSLT-SECRET-0123456789ABCDEF"
)

// recordingReader records the type of every object the server reads.
type recordingReader struct {
	client.Reader
	mu    sync.Mutex
	types map[string]bool
}

func (r *recordingReader) record(obj any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.types == nil {
		r.types = map[string]bool{}
	}
	r.types[fmt.Sprintf("%T", obj)] = true
}

func (r *recordingReader) Get(c2 context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.record(obj)
	return r.Reader.Get(c2, key, obj, opts...)
}

func (r *recordingReader) List(c2 context.Context, list client.ObjectList, opts ...client.ListOption) error {
	r.record(list)
	return r.Reader.List(c2, list, opts...)
}

func newNamespace(t *testing.T) string {
	t.Helper()
	ns := "ui-" + rand.String(6)
	if err := k8s.Create(ctx(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatal(err)
	}
	return ns
}

func create(t *testing.T, obj client.Object) {
	t.Helper()
	if err := k8s.Create(ctx(), obj); err != nil {
		t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

func updateStatus(t *testing.T, obj client.Object) {
	t.Helper()
	if err := k8s.Status().Update(ctx(), obj); err != nil {
		t.Fatalf("status %T %s: %v", obj, obj.GetName(), err)
	}
}

func mt(t time.Time) *metav1.Time { return &metav1.Time{Time: t} }

func build(t *testing.T, ns, id string, phase spawnpointv1alpha1.GameBuildPhase, started time.Time) {
	t.Helper()
	gb := &spawnpointv1alpha1.GameBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "cs2-" + id, Namespace: ns},
		Spec:       spawnpointv1alpha1.GameBuildSpec{Game: spawnpointv1alpha1.GameCS2, SteamAppID: 730, BuildID: id},
	}
	create(t, gb)
	gb.Status.Phase = phase
	gb.Status.StartedAt = mt(started)
	if !buildInProgress(phase) {
		gb.Status.FinishedAt = mt(started.Add(7 * time.Minute))
	}
	if phase == spawnpointv1alpha1.GameBuildPhaseVerified {
		gb.Status.ReportedVersion = "1.40." + id
	}
	updateStatus(t, gb)
}

func gameServer(t *testing.T, ns, name, tpl, buildName string, state agonesv1.GameServerState, extraLabels map[string]string, ip string) {
	t.Helper()
	labels := map[string]string{
		spawnpointv1alpha1.LabelTemplate:  tpl,
		agonesv1.FleetNameLabel:           tpl,
		spawnpointv1alpha1.LabelGameBuild: buildName,
	}
	maps.Copy(labels, extraLabels)
	gs := &agonesv1.GameServer{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, Labels: labels,
			Annotations: map[string]string{
				spawnpointv1alpha1.AnnotationRCONPassword:  rconPassword,
				spawnpointv1alpha1.AnnotationPublicAddress: ip,
			},
		},
		Spec: agonesv1.GameServerSpec{
			Container: "cs2",
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "cs2", Image: "cs2:test",
				Env: []corev1.EnvVar{{Name: "CS2_RCONPW", Value: rconPassword}},
			}}}},
		},
		Status: agonesv1.GameServerStatus{State: state, NodeName: "node-gs-1"},
	}
	create(t, gs)
}

// seed creates one of everything the pages show in ns, plus the Secrets they must never show.
func seed(t *testing.T, ns string, now time.Time) {
	t.Helper()
	seedIn(t, ns, ns, now)
}

// seedIn fills game namespace ns and puts the controller's Lease and the api Deployment into the
// release namespace rel.
func seedIn(t *testing.T, ns, rel string, now time.Time) {
	t.Helper()
	build(t, ns, "100", spawnpointv1alpha1.GameBuildPhaseVerified, now.Add(-48*time.Hour))
	build(t, ns, "200", spawnpointv1alpha1.GameBuildPhaseVerified, now.Add(-2*time.Hour))
	build(t, ns, "300", spawnpointv1alpha1.GameBuildPhaseDownloading, now.Add(-3*time.Minute))
	// The controller's version check found the active build outdated.
	outdated := &spawnpointv1alpha1.GameBuild{}
	if err := k8s.Get(ctx(), client.ObjectKey{Namespace: ns, Name: "cs2-100"}, outdated); err != nil {
		t.Fatal(err)
	}
	outdated.Status.Conditions = []metav1.Condition{{Type: spawnpointv1alpha1.GameBuildConditionUpToDate,
		Status: metav1.ConditionFalse, Reason: "SteamRequiresNewer", LastTransitionTime: metav1.NewTime(now),
		Message: "Steam requires version 1.40.200, this build reports 1.40.100"}}
	updateStatus(t, outdated)
	// The version watcher ran 2 minutes ago; a decoy ConfigMap the cache must not pick up.
	if err := versionwatch.RecordHeartbeat(ctx(), k8s, ns, versionwatch.Heartbeat{LastSuccess: now.Add(-2 * time.Minute),
		Game: spawnpointv1alpha1.GameCS2, AppID: 730, Branch: "public", BuildID: "300"}); err != nil {
		t.Fatal(err)
	}
	create(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: ns}, Data: map[string]string{"k": "v"}})

	tpl := &spawnpointv1alpha1.ServerTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "cs2-competitive", Namespace: ns},
		Spec: spawnpointv1alpha1.ServerTemplateSpec{
			Game: spawnpointv1alpha1.GameCS2, BufferSize: new(int32(2)),
			Resources: spawnpointv1alpha1.ServerResources{CPU: resource.MustParse("2"), Memory: resource.MustParse("4Gi")},
			Env:       map[string]string{"CS2_SERVER_HIBERNATE": "env-SECRET-should-not-show"},
		},
	}
	create(t, tpl)
	tpl.Status.ActiveBuild = "cs2-100" // drift: cs2-200 is the newest Verified
	tpl.Status.FleetRef = tpl.Name
	tpl.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "FleetUpToDate",
		LastTransitionTime: metav1.Now(), Message: "ok"}}
	updateStatus(t, tpl)
	create(t, &agonesv1.Fleet{
		ObjectMeta: metav1.ObjectMeta{Name: tpl.Name, Namespace: ns},
		Spec: agonesv1.FleetSpec{Replicas: 3, Scheduling: "Packed", Template: agonesv1.GameServerTemplateSpec{Spec: agonesv1.GameServerSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "cs2", Image: "cs2:test"}}}},
		}}},
	})

	gameServer(t, ns, "cs2-competitive-abcde-11111", tpl.Name, "cs2-100", agonesv1.GameServerStateReady, nil, "10.99.142.111")
	gameServer(t, ns, "cs2-competitive-abcde-22222", tpl.Name, "cs2-100", agonesv1.GameServerStateAllocated,
		map[string]string{spawnpointv1alpha1.LabelLease: "lease-aaaaaaaaaaaaaaaa", "konventix.match-id": "4711"}, "10.99.142.112")
	gameServer(t, ns, "cs2-competitive-abcde-33333", tpl.Name, "cs2-100", agonesv1.GameServerStateScheduled, nil, "")

	ready := &spawnpointv1alpha1.ServerLease{
		ObjectMeta: metav1.ObjectMeta{Name: "lease-aaaaaaaaaaaaaaaa", Namespace: ns},
		Spec: spawnpointv1alpha1.ServerLeaseSpec{TemplateRef: tpl.Name, IdempotencyKey: "konventix-match-4711", TTLSeconds: 7200,
			Labels: map[string]spawnpointv1alpha1.LabelValue{"konventix.match-id": "4711"}},
	}
	create(t, ready)
	ready.Status = spawnpointv1alpha1.ServerLeaseStatus{
		Phase: spawnpointv1alpha1.LeasePhaseReady, GameServerName: "cs2-competitive-abcde-22222", Build: "cs2-100",
		Endpoint:       &spawnpointv1alpha1.LeaseEndpoint{Host: "10.99.142.112", Port: 27015, TVPort: 27020},
		CredentialsRef: "lease-aaaaaaaaaaaaaaaa-credentials", AllocatedAt: mt(now.Add(-10 * time.Minute)),
		ExpiresAt: mt(now.Add(110 * time.Minute)), NotifiedPhase: spawnpointv1alpha1.LeasePhaseReady,
	}
	updateStatus(t, ready)
	expired := &spawnpointv1alpha1.ServerLease{
		ObjectMeta: metav1.ObjectMeta{Name: "lease-bbbbbbbbbbbbbbbb", Namespace: ns},
		Spec:       spawnpointv1alpha1.ServerLeaseSpec{TemplateRef: tpl.Name, IdempotencyKey: "konventix-match-4000", TTLSeconds: 600},
	}
	create(t, expired)
	expired.Status = spawnpointv1alpha1.ServerLeaseStatus{
		Phase: spawnpointv1alpha1.LeasePhaseExpired, AllocatedAt: mt(now.Add(-3 * time.Hour)),
		ExpiresAt: mt(now.Add(-170 * time.Minute)), FinishedAt: mt(now.Add(-170 * time.Minute)),
		NotifiedPhase: spawnpointv1alpha1.LeasePhaseReady,
	}
	updateStatus(t, expired)
	create(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "lease-aaaaaaaaaaaaaaaa-credentials", Namespace: ns},
		Data: map[string][]byte{spawnpointv1alpha1.CredentialsKeyRCONPassword: []byte(rconPassword),
			"serverPassword": []byte(serverPass)},
	})

	for i, phase := range []spawnpointv1alpha1.SteamAccountPhase{spawnpointv1alpha1.SteamAccountPhaseFree, spawnpointv1alpha1.SteamAccountPhaseAssigned} {
		name := fmt.Sprintf("gslt-730-%04d", i+1)
		a := &spawnpointv1alpha1.SteamServerAccount{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       spawnpointv1alpha1.SteamServerAccountSpec{AppID: 730, Memo: "spawnpoint/" + ns + "/" + name},
		}
		create(t, a)
		a.Status = spawnpointv1alpha1.SteamServerAccountStatus{Phase: phase, SteamID: "90000000000000001", TokenSecretRef: name + "-token",
			LastCheckedAt: mt(now.Add(-time.Minute))}
		if phase == spawnpointv1alpha1.SteamAccountPhaseAssigned {
			a.Status.AssignedTo, a.Status.AssignedAt = "cs2-competitive-abcde-22222", mt(now.Add(-15*time.Minute))
		}
		updateStatus(t, a)
		create(t, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-token", Namespace: ns},
			Data: map[string][]byte{"token": []byte(gsltToken)}})
	}

	for i, ip := range []string{"10.99.142.111", "10.99.142.112", ""} {
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("gs-svc-%d", i), Namespace: ns,
				Labels: map[string]string{labelComponent: ServiceComponent}},
			Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, Ports: []corev1.ServicePort{{Name: "game-udp", Port: 27015, Protocol: corev1.ProtocolUDP}}},
		}
		create(t, svc)
		if ip != "" {
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ip}}
			updateStatus(t, svc)
		}
	}
	// A Service of something else is not counted.
	create(t, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "tmt2", Namespace: ns},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8080}}}})

	create(t, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: DefaultLeaderLease, Namespace: rel},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: new("spawnpoint-controller-7d9f-x2x_5b6c"),
			LeaseDurationSeconds: new(int32(15)), RenewTime: &metav1.MicroTime{Time: now.Add(-3 * time.Second)}},
	})
	labels := map[string]string{"app": "api"}
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: DefaultAPIDeployment, Namespace: rel},
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(2)), Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "spawnpoint:test"}}}}},
	}
	create(t, deploy)
	deploy.Status.Replicas, deploy.Status.ReadyReplicas = 2, 2
	updateStatus(t, deploy)

	create(t, gaveUpEvent(ns, "gave-up-1", "ServerLease", "lease-bbbbbbbbbbbbbbbb", EventWebhookGaveUp, now.Add(-5*time.Minute)))
	create(t, gaveUpEvent(ns, "gave-up-old", "GameBuild", "cs2-100", EventWebhookGaveUp, now.Add(-3*time.Hour)))
	create(t, gaveUpEvent(ns, "other-event", "GameBuild", "cs2-200", "BuildVerified", now.Add(-time.Minute)))
}

func gaveUpEvent(ns, name, kind, obj, reason string, at time.Time) *eventsv1.Event {
	return &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		EventTime:  metav1.MicroTime{Time: at}, ReportingController: "spawnpoint.sxcs.de/controller",
		ReportingInstance: "controller-0", Action: "Notify", Reason: reason, Type: corev1.EventTypeWarning,
		Regarding: corev1.ObjectReference{Kind: kind, Name: obj, Namespace: ns},
		Note:      "webhook not acknowledged within 1h0m0s",
	}
}

type harness struct {
	t      *testing.T
	http   *httptest.Server
	reader *recordingReader
	now    time.Time
}

func newHarness(t *testing.T, ns string, reader client.Reader, now time.Time) *harness {
	t.Helper()
	return newHarnessWith(t, DefaultConfig(ns), reader, now)
}

func newHarnessWith(t *testing.T, cfg Config, reader client.Reader, now time.Time) *harness {
	t.Helper()
	rec := &recordingReader{Reader: reader}
	s := &Server{Reader: rec, Config: cfg, Now: func() time.Time { return now }}
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return &harness{t: t, http: ts, reader: rec, now: now}
}

func (h *harness) get(method, path string) (int, http.Header, string) {
	h.t.Helper()
	req, err := http.NewRequest(method, h.http.URL+path, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(body)
}

func assertNoSecrets(t *testing.T, what, body string) {
	t.Helper()
	for _, secret := range []string{rconPassword, serverPass, gsltToken, "env-SECRET", "-token", spawnpointv1alpha1.AnnotationRCONPassword} {
		if strings.Contains(body, secret) {
			t.Errorf("%s contains %q", what, secret)
		}
	}
}

func TestPages(t *testing.T) {
	ns := newNamespace(t)
	now := time.Now().Truncate(time.Second)
	seed(t, ns, now)
	h := newHarness(t, ns, k8s, now)

	for _, tc := range []struct {
		path string
		want []string
	}{
		{"/", []string{"Degraded", "cs2-competitive", "leader spawnpoint-controller-7d9f-x2x", "2 of 2 api pods ready",
			"cs2-competitive runs cs2-100, newest is cs2-200", "build cs2-300 in progress (Downloading)",
			"1 recent give-ups (ServerLease lease-bbbbbbbbbbbbbbbb)", "2 of 41 in use, 1 waiting", "1 Free, 1 Assigned",
			`<span class="n">1</span><span class="l">Ready</span>`, `<span class="n">3</span><span class="l">Total</span>`,
			`<progress value="2" max="41">`, "last successful run 2m 00s ago, Steam build 300 (public)",
			`<p class="alert warn" role="alert" data-banner>Steam version: cs2-competitive serves cs2-100 (Steam requires version ` +
				`1.40.200, this build reports 1.40.100): clients with the current version cannot join</p>`,
			`<span class="tag warn" title="Steam requires version 1.40.200, this build reports 1.40.100">outdated</span>`}},
		{"/servers", []string{"cs2-competitive-abcde-22222", "10.99.142.112:27015", "konventix.match-id=4711",
			"lease-aaaaaaaaaaaaaaaa", "node-gs-1", "waiting for IP", "Allocated"}},
		{"/leases", []string{"lease-aaaaaaaaaaaaaaaa", "lease-bbbbbbbbbbbbbbbb", "10.99.142.112:27015", "TV 10.99.142.112:27020",
			"konventix.match-id=4711", "Expired", `class="rel countdown"`, "in 1h 50m"}},
		{"/builds", []string{"cs2-300", "Downloading", "1.40.200", "active in cs2-competitive", "drift", "7m 00s"}},
		{"/steam", []string{"gslt-730-0001", "gslt-730-0002", "Assigned", "cs2-competitive-abcde-22222"}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			code, header, body := h.get(http.MethodGet, tc.path)
			if code != http.StatusOK {
				t.Fatalf("status %d: %s", code, body)
			}
			if ct := header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
				t.Errorf("Content-Type %q", ct)
			}
			for _, w := range tc.want {
				if !strings.Contains(body, w) {
					t.Errorf("page lacks %q", w)
				}
			}
			assertNoSecrets(t, tc.path, body)
			checkSecurityHeaders(t, header)
			// No inline script or style (the CSP would block them anyway).
			for _, bad := range []string{"<script>", " style=", "<style", "onclick=", "http://", "https://"} {
				if strings.Contains(body, bad) {
					t.Errorf("page contains %q", bad)
				}
			}
		})
	}

	// Only the watched types were read, never a Secret.
	allowed := map[string]bool{}
	for _, o := range WatchedObjects() {
		allowed[fmt.Sprintf("%T", o)] = true
		list := reflect.TypeOf(o).Elem().Name() + "List"
		allowed[strings.Replace(fmt.Sprintf("%T", o), reflect.TypeOf(o).Elem().Name(), list, 1)] = true
	}
	for typ := range h.reader.types {
		if strings.Contains(typ, "Secret") || !allowed[typ] {
			t.Errorf("the server read %s", typ)
		}
	}
	if len(h.reader.types) == 0 {
		t.Error("nothing was read")
	}
}

func checkSecurityHeaders(t *testing.T, header http.Header) {
	t.Helper()
	for k, want := range map[string]string{
		"Content-Security-Policy": ContentSecurityPolicy,
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "no-referrer",
		"X-Content-Type-Options":  "nosniff",
	} {
		if got := header.Get(k); got != want {
			t.Errorf("%s %q, want %q", k, got, want)
		}
	}
	csp := header.Get("Content-Security-Policy")
	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") || !strings.HasPrefix(csp, "default-src 'self'") {
		t.Errorf("CSP %q", csp)
	}
}

func TestLeaseFilter(t *testing.T) {
	ns := newNamespace(t)
	now := time.Now().Truncate(time.Second)
	seed(t, ns, now)
	h := newHarness(t, ns, k8s, now)
	for _, tc := range []struct {
		query        string
		want, absent string
	}{
		{"?phase=Expired", "lease-bbbbbbbbbbbbbbbb", "lease-aaaaaaaaaaaaaaaa"},
		{"?phase=active", "lease-aaaaaaaaaaaaaaaa", "lease-bbbbbbbbbbbbbbbb"},
		{"?phase=Ready", "lease-aaaaaaaaaaaaaaaa", "lease-bbbbbbbbbbbbbbbb"},
		{"?phase=Failed", "No leases in Failed.", "lease-aaaaaaaaaaaaaaaa"},
		// Unknown values show everything (and are never echoed).
		{"?phase=%3Cscript%3E", "lease-bbbbbbbbbbbbbbbb", "<script>"},
	} {
		_, _, body := h.get(http.MethodGet, "/leases"+tc.query)
		if !strings.Contains(body, tc.want) {
			t.Errorf("%s: page lacks %q", tc.query, tc.want)
		}
		if strings.Contains(body, `id="`+tc.absent+`"`) || strings.Contains(body, tc.absent+">") {
			t.Errorf("%s: page shows %q", tc.query, tc.absent)
		}
	}
}

func TestSummary(t *testing.T) {
	ns := newNamespace(t)
	now := time.Now().Truncate(time.Second)
	seed(t, ns, now)
	h := newHarness(t, ns, k8s, now)
	code, header, body := h.get(http.MethodGet, "/api/ui/summary")
	if code != http.StatusOK || header.Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, Content-Type %q: %s", code, header.Get("Content-Type"), body)
	}
	assertNoSecrets(t, "summary", body)
	var s summaryJSON
	if err := json.Unmarshal([]byte(body), &s); err != nil {
		t.Fatal(err)
	}
	status := map[string]Status{}
	for _, c := range s.Health.Checks {
		status[c.Name] = c.Status
	}
	want := map[string]Status{"controller": StatusOK, "api": StatusOK, "servers": StatusOK, "steam": StatusOK,
		"builds": StatusWarn, "webhooks": StatusWarn, "addresses": StatusOK, "watcher": StatusOK, "steamversion": StatusWarn}
	if !reflect.DeepEqual(status, want) || s.Health.Status != StatusWarn {
		t.Errorf("health %s %v, want warn %v", s.Health.Status, status, want)
	}
	if len(s.Templates) != 1 || s.Templates[0].Ready != 1 || s.Templates[0].Allocated != 1 || s.Templates[0].Total != 3 ||
		!s.Templates[0].Drift || s.Templates[0].LatestVerified != "cs2-200" || s.Templates[0].FleetReplicas != 3 ||
		s.Templates[0].Leases != 1 {
		t.Errorf("templates %+v", s.Templates)
	}
	if s.Builds.Total != 3 || s.Builds.Latest == nil || s.Builds.Latest.Name != "cs2-300" || len(s.Builds.InProgress) != 1 {
		t.Errorf("builds %+v", s.Builds)
	}
	if s.Addresses != (addressUsage{Used: 2, Pending: 1, PoolSize: 41}) {
		t.Errorf("addresses %+v", s.Addresses)
	}
	leases := map[string]int{}
	for _, p := range s.LeasesByPhase {
		leases[p.Phase] = p.Count
	}
	if leases["Ready"] != 1 || leases["Expired"] != 1 || leases["Pending"] != 0 || len(s.LeasesByPhase) != 6 {
		t.Errorf("leases %v", s.LeasesByPhase)
	}
	if len(s.WebhookGiveUps) != 1 || s.WebhookGiveUps[0].Name != "lease-bbbbbbbbbbbbbbbb" {
		t.Errorf("give-ups %+v", s.WebhookGiveUps)
	}
	if !s.Leader.Found || s.Leader.Expired || s.Leader.Holder != "spawnpoint-controller-7d9f-x2x" {
		t.Errorf("leader %+v", s.Leader)
	}
	checkSummaryVersions(t, s)
}

// checkSummaryVersions checks the version watcher heartbeat and the outdated active build of seed.
func checkSummaryVersions(t *testing.T, s summaryJSON) {
	t.Helper()
	if !s.VersionWatcher.Found || s.VersionWatcher.Stale || s.VersionWatcher.BuildID != "300" || len(s.Banners) != 1 {
		t.Errorf("version watcher %+v, banners %q", s.VersionWatcher, s.Banners)
	}
	if len(s.Templates) != 1 || !s.Templates[0].Outdated || !s.Templates[0].VersionChecked || s.Templates[0].ReportedVersion != "1.40.100" {
		t.Errorf("template versions %+v", s.Templates)
	}
}

// An empty namespace renders (no controller, no api: critical) without errors.
func TestEmptyNamespace(t *testing.T) {
	ns := newNamespace(t)
	h := newHarness(t, ns, k8s, time.Now())
	for _, p := range pages {
		code, _, body := h.get(http.MethodGet, p.Path)
		if code != http.StatusOK {
			t.Errorf("%s: status %d: %s", p.Path, code, body)
		}
	}
	_, _, body := h.get(http.MethodGet, "/")
	for _, w := range []string{"Action needed", "no leader election Lease", "api Deployment not found", "No ServerTemplate", "no GameBuild yet",
		`data-banner>Version watcher: no successful run recorded: no updater is running`} {
		if !strings.Contains(body, w) {
			t.Errorf("overview lacks %q", w)
		}
	}
	_, _, body = h.get(http.MethodGet, "/api/ui/summary")
	var s summaryJSON
	if err := json.Unmarshal([]byte(body), &s); err != nil || s.Health.Status != StatusCrit || s.Templates == nil {
		t.Errorf("summary %s (%v)", body, err)
	}
}

func TestReadOnlyAndProbes(t *testing.T) {
	ns := newNamespace(t)
	ready := false
	s := &Server{Reader: k8s, Config: DefaultConfig(ns), Ready: func() bool { return ready }}
	handler, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()
	h := &harness{t: t, http: ts}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
		for _, p := range []string{"/", "/leases", "/api/ui/summary", "/static/style.css", "/nope"} {
			code, header, _ := h.get(m, p)
			if code != http.StatusMethodNotAllowed || header.Get("Allow") != "GET, HEAD" {
				t.Errorf("%s %s: %d, Allow %q", m, p, code, header.Get("Allow"))
			}
			checkSecurityHeaders(t, header)
		}
	}
	if code, _, _ := h.get(http.MethodHead, "/"); code != http.StatusOK {
		t.Errorf("HEAD / %d", code)
	}
	if code, _, _ := h.get(http.MethodGet, "/nope"); code != http.StatusNotFound {
		t.Errorf("GET /nope %d", code)
	}
	if code, _, _ := h.get(http.MethodGet, "/healthz"); code != http.StatusOK {
		t.Errorf("/healthz %d", code)
	}
	if code, _, _ := h.get(http.MethodGet, "/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("/readyz before sync %d", code)
	}
	ready = true
	if code, _, _ := h.get(http.MethodGet, "/readyz"); code != http.StatusOK {
		t.Errorf("/readyz after sync %d", code)
	}
	for path, ct := range map[string]string{"/static/style.css": "text/css", "/static/app.js": "javascript",
		"/static/light-ok.svg": "image/svg+xml"} {
		code, header, _ := h.get(http.MethodGet, path)
		if code != http.StatusOK || !strings.Contains(header.Get("Content-Type"), ct) {
			t.Errorf("%s: %d %q", path, code, header.Get("Content-Type"))
		}
	}
}

func TestSecretGuard(t *testing.T) {
	g := secretGuard{k8s}
	if err := g.Get(ctx(), client.ObjectKey{Namespace: "default", Name: "x"}, &corev1.Secret{}); !errors.Is(err, errSecret) {
		t.Errorf("Get Secret: %v", err)
	}
	if err := g.List(ctx(), &corev1.SecretList{}); !errors.Is(err, errSecret) {
		t.Errorf("List Secrets: %v", err)
	}
}

// The cache of the ui role (CacheOptions, as cmd/ui.go builds it) in the deployed layout: game
// objects in the game namespace, the controller's Lease and the api Deployment in the release
// namespace. Field and label selectors work against a real API server, the RCON password never
// reaches the cache, and of the release namespace only the Lease and the Deployment are cached.
func TestCache(t *testing.T) {
	ns, rel := newNamespace(t), newNamespace(t)
	now := time.Now().Truncate(time.Second)
	seedIn(t, ns, rel, now)
	// Decoys: a Lease of the same name in the game namespace, a CR in the release namespace. The
	// cache must pick up neither.
	create(t, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: DefaultLeaderLease, Namespace: ns}})
	create(t, &spawnpointv1alpha1.GameBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "cs2-999", Namespace: rel},
		Spec:       spawnpointv1alpha1.GameBuildSpec{Game: spawnpointv1alpha1.GameCS2, SteamAppID: 730, Branch: "public", BuildID: "999"},
	})
	cfg := DefaultConfig(ns)
	cfg.ReleaseNamespace = rel
	opts := CacheOptions(cfg)
	opts.Scheme = testScheme
	c, err := cache.New(restCfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx())
	defer cancel()
	for _, o := range WatchedObjects() {
		if _, err := c.GetInformer(cctx, o); err != nil {
			t.Fatal(err)
		}
	}
	go func() { _ = c.Start(cctx) }()
	if !c.WaitForCacheSync(cctx) {
		t.Fatal("cache did not sync")
	}

	var events eventsv1.EventList
	if err := c.List(cctx, &events); err != nil {
		t.Fatal(err)
	}
	reasons := make([]string, 0, len(events.Items))
	for _, e := range events.Items {
		reasons = append(reasons, e.Reason)
	}
	if len(reasons) != 2 || slices.ContainsFunc(reasons, func(r string) bool { return r != EventWebhookGaveUp }) {
		t.Errorf("cached events %v, want the two WebhookGaveUp", reasons)
	}
	var svcs corev1.ServiceList
	if err := c.List(cctx, &svcs); err != nil || len(svcs.Items) != 3 {
		t.Errorf("cached Services %d (%v), want the 3 game server Services", len(svcs.Items), err)
	}
	var gss agonesv1.GameServerList
	if err := c.List(cctx, &gss); err != nil || len(gss.Items) != 3 {
		t.Fatalf("cached GameServers %d (%v)", len(gss.Items), err)
	}
	for _, gs := range gss.Items {
		if _, ok := gs.Annotations[spawnpointv1alpha1.AnnotationRCONPassword]; ok || len(gs.Spec.Template.Spec.Containers) > 0 {
			t.Errorf("cached GameServer %s keeps the RCON password or its pod template", gs.Name)
		}
		if gs.Annotations[spawnpointv1alpha1.AnnotationPublicAddress] == "" && gs.Status.State != agonesv1.GameServerStateScheduled {
			t.Errorf("cached GameServer %s lost its public address", gs.Name)
		}
	}

	var leases coordinationv1.LeaseList
	if err := c.List(cctx, &leases); err != nil || len(leases.Items) != 1 || leases.Items[0].Namespace != rel {
		t.Errorf("cached Leases %v (%v), want only the leader Lease in the release namespace", leases.Items, err)
	}
	checkCachedConfigMaps(t, cctx, c)
	var builds spawnpointv1alpha1.GameBuildList
	if err := c.List(cctx, &builds); err != nil {
		t.Fatal(err)
	}
	for _, b := range builds.Items {
		if b.Namespace != ns {
			t.Errorf("cached GameBuild %s/%s outside the game namespace", b.Namespace, b.Name)
		}
	}

	h := newHarnessWith(t, cfg, c, now)
	for _, p := range append(pages, struct{ Path, Name, Title string }{"/api/ui/summary", "", ""}) {
		code, _, body := h.get(http.MethodGet, p.Path)
		if code != http.StatusOK {
			t.Errorf("%s from the cache: %d", p.Path, code)
		}
		assertNoSecrets(t, p.Path, body)
	}
	_, _, body := h.get(http.MethodGet, "/")
	if !strings.Contains(body, "leader spawnpoint-controller-7d9f-x2x") || !strings.Contains(body, "2 of 2 api pods ready") {
		t.Errorf("overview from the cache lacks leader or api")
	}
}

// checkCachedConfigMaps: of the ConfigMaps the cache holds only the version watcher's heartbeat.
func checkCachedConfigMaps(t *testing.T, cctx context.Context, c client.Reader) {
	t.Helper()
	var cms corev1.ConfigMapList
	if err := c.List(cctx, &cms); err != nil || len(cms.Items) != 1 || cms.Items[0].Name != versionwatch.HeartbeatConfigMap {
		t.Errorf("cached ConfigMaps %v (%v), want only the version watcher's heartbeat", cms.Items, err)
	}
}

func TestStripCached(t *testing.T) {
	gs := &agonesv1.GameServer{ObjectMeta: metav1.ObjectMeta{
		Annotations:   map[string]string{spawnpointv1alpha1.AnnotationRCONPassword: "x", spawnpointv1alpha1.AnnotationPublicAddress: "10.0.0.1"},
		ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "m"}},
	}}
	gs.Spec.Template.Spec.Containers = []corev1.Container{{Name: "cs2"}}
	out, err := StripCached(gs)
	if err != nil || out != gs {
		t.Fatal(err)
	}
	if len(gs.Annotations) != 1 || gs.ManagedFields != nil || len(gs.Spec.Template.Spec.Containers) != 0 {
		t.Errorf("stripped GameServer %+v", gs.ObjectMeta)
	}
	// Anything else passes through.
	if out, err := StripCached("tombstone"); err != nil || out != "tombstone" {
		t.Errorf("StripCached(string) = %v, %v", out, err)
	}
}
