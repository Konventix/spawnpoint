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

package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/auth"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/oidctest"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/notify"
)

func mustQuantity(s string) resource.Quantity { return resource.MustParse(s) }

func leaseName(key string) string { return spawnpointv1alpha1.LeaseNameForIdempotencyKey(key) }

func TestProblemTypesMatchTheContract(t *testing.T) {
	data, err := os.ReadFile("../../api/openapi/spawnpoint.yaml")
	if err != nil {
		t.Fatal(err)
	}
	inContract := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?:\.\.\./|problems/)([a-z][a-z-]+)`).FindAllStringSubmatch(string(data), -1) {
		inContract[m[1]] = true
	}
	ours := map[string]bool{}
	for _, pt := range allProblemTypes() {
		ours[pt.name] = true
		if !inContract[pt.name] {
			t.Errorf("problem type %s is not in the contract", pt.name)
		}
	}
	for name := range inContract {
		if !ours[name] {
			t.Errorf("problem type %s of the contract is not implemented", name)
		}
	}
}

func TestHealthReadinessMetrics(t *testing.T) {
	synced := false
	h := newHarness(t, func(s *Server) { s.CacheSynced = func() bool { return synced } })
	unready := testutil.ToFloat64(requestsTotal.WithLabelValues("getReadyz", "503"))
	healthz := testutil.CollectAndCount(requestDuration, "spawnpoint_api_request_duration_seconds")
	h.expect(h.do(http.MethodGet, "/healthz", nil, withoutToken()), http.StatusOK, "")
	resp := h.do(http.MethodGet, "/readyz", nil, withoutToken())
	if resp.code != http.StatusServiceUnavailable || !strings.Contains(string(resp.body), "caches") {
		t.Fatalf("readyz before sync: %d %s", resp.code, resp.body)
	}
	synced = true
	h.expect(h.do(http.MethodGet, "/readyz", nil, withoutToken()), http.StatusOK, "")

	resp = h.do(http.MethodGet, "/metrics", nil, withoutToken())
	if resp.code != http.StatusOK || !strings.Contains(string(resp.body), "spawnpoint_api_requests_total") {
		t.Fatalf("metrics: %d", resp.code)
	}
	// spawnpoint_api_requests_total{operation,code} and the duration histogram (spec §13).
	if got := testutil.ToFloat64(requestsTotal.WithLabelValues("getReadyz", "503")); got != unready+1 {
		t.Errorf("spawnpoint_api_requests_total{operation=getReadyz,code=503} = %v, want %v", got, unready+1)
	}
	if !strings.Contains(string(resp.body), `spawnpoint_api_request_duration_seconds_count{operation="getHealthz"}`) {
		t.Errorf("no duration histogram for getHealthz")
	}
	if got := testutil.CollectAndCount(requestDuration, "spawnpoint_api_request_duration_seconds"); got < max(healthz, 2) {
		t.Errorf("duration histogram has %d series, want getHealthz and getReadyz", got)
	}

	notLoaded := newHarness(t, func(s *Server) { s.Verifier = &stubVerifier{} })
	resp = notLoaded.do(http.MethodGet, "/readyz", nil, withoutToken())
	if resp.code != http.StatusServiceUnavailable || !strings.Contains(string(resp.body), "OIDC") {
		t.Fatalf("readyz without keys: %d %s", resp.code, resp.body)
	}
}

type stubVerifier struct{}

func (stubVerifier) Verify(context.Context, string) (*auth.Principal, error) {
	return nil, errors.New("no")
}
func (stubVerifier) Ready() bool { return false }

func newTestCache() (cache.Cache, error) {
	return cache.New(restCfg, cache.Options{Scheme: testScheme, DefaultNamespaces: map[string]cache.Config{testNamespace: {}}})
}

func TestUnknownRoutes(t *testing.T) {
	h := newHarness(t)
	h.expect(h.do(http.MethodGet, "/v1/nope", nil), http.StatusNotFound, "about:blank")
	h.expect(h.do(http.MethodPut, "/v1/templates", nil), http.StatusMethodNotAllowed, "about:blank")
}

func TestAuthentication(t *testing.T) {
	h := newHarness(t)
	resp := h.do(http.MethodGet, "/v1/templates", nil, withoutToken())
	h.expect(resp, http.StatusUnauthorized, "about:blank")
	if !strings.HasPrefix(resp.header.Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("WWW-Authenticate %q", resp.header.Get("WWW-Authenticate"))
	}
	resp = h.do(http.MethodGet, "/v1/templates", nil, withToken("not-a-jwt"))
	h.expect(resp, http.StatusUnauthorized, "about:blank")
	if !strings.Contains(resp.header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("WWW-Authenticate %q", resp.header.Get("WWW-Authenticate"))
	}
	expired, _ := issuer.Token(oidctest.TokenOptions{Scope: allScopes, IssuedAt: time.Now().Add(-3 * time.Hour)})
	h.expect(h.do(http.MethodGet, "/v1/templates", nil, withToken(expired)), http.StatusUnauthorized, "about:blank")
	wrongAud, _ := issuer.Token(oidctest.TokenOptions{Scope: allScopes, Audience: []string{"other"}})
	h.expect(h.do(http.MethodGet, "/v1/templates", nil, withToken(wrongAud)), http.StatusUnauthorized, "about:blank")
	resp = h.do(http.MethodGet, "/v1/templates", nil, withHeader("Authorization", "Basic dXNlcjpwYXNz"), withoutToken())
	h.expect(resp, http.StatusUnauthorized, "about:blank")
}

func TestScopes(t *testing.T) {
	h := newHarness(t)
	for _, tc := range []struct {
		method, path string
		body         any
		scope        string
	}{
		{http.MethodGet, "/v1/templates", nil, "spawnpoint:leases"},
		{http.MethodGet, "/v1/templates/x", nil, "spawnpoint:leases"},
		{http.MethodGet, "/v1/capacity", nil, "spawnpoint:leases"},
		{http.MethodGet, "/v1/builds", nil, "spawnpoint:leases"},
		{http.MethodGet, "/v1/builds/cs2-1", nil, "spawnpoint:leases"},
		{http.MethodGet, "/v1/leases", nil, "spawnpoint:leases"},
		{http.MethodPost, "/v1/leases", map[string]any{"template": "x"}, "spawnpoint:leases"},
		{http.MethodGet, "/v1/leases/lease-0000000000000000", nil, "spawnpoint:leases"},
		{http.MethodDelete, "/v1/leases/lease-0000000000000000", nil, "spawnpoint:leases"},
		{http.MethodPost, "/v1/leases/lease-0000000000000000/renew", map[string]any{"ttlSeconds": 600}, "spawnpoint:leases"},
		{http.MethodGet, "/v1/events", nil, "spawnpoint:leases"},
		{http.MethodGet, "/v1/leases/lease-0000000000000000/credentials", nil, "spawnpoint:credentials"},
		{http.MethodPost, "/v1/builds/cs2-1/promote", map[string]any{"template": "x"}, "spawnpoint:builds"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			var others []string
			for s := range strings.FieldsSeq(allScopes) {
				if s != tc.scope {
					others = append(others, s)
				}
			}
			resp := h.do(tc.method, tc.path, tc.body, withScopes(strings.Join(others, " ")), withKey("scope-test"))
			h.expect(resp, http.StatusForbidden, ptInsufficientScope.name)
			want := fmt.Sprintf(`error="insufficient_scope", scope="%s"`, tc.scope)
			if !strings.Contains(resp.header.Get("WWW-Authenticate"), want) {
				t.Fatalf("WWW-Authenticate %q, want %s", resp.header.Get("WWW-Authenticate"), want)
			}
			if !strings.Contains(*resp.problem.Detail, tc.scope) || *resp.problem.Instance != tc.path {
				t.Fatalf("problem %+v", resp.problem)
			}
		})
	}
}

func TestTemplatesAndCapacity(t *testing.T) {
	h := newHarness(t)
	tpl := createTemplate(t, "tpl-read", manual(""))
	setTemplateStatus(t, tpl, "cs2-100", 3, 2)
	createTemplate(t, "tpl-read-auto")

	var list gen.TemplateList
	resp := h.do(http.MethodGet, "/v1/templates", nil, withScopes("spawnpoint:leases"))
	h.expect(resp, http.StatusOK, "")
	resp.decode(t, &list)
	idx := slices.IndexFunc(list.Items, func(x gen.Template) bool { return x.Name == "tpl-read" })
	if idx < 0 {
		t.Fatalf("template missing: %s", resp.body)
	}
	got := list.Items[idx]
	if got.BuildPolicy != "manual" || got.ActiveBuild == nil || *got.ActiveBuild != "cs2-100" || got.ReadyServers != 3 ||
		got.DefaultTTLSeconds != 3600 || got.MaxTTLSeconds != 7200 || got.Game != "cs2" {
		t.Fatalf("template %+v", got)
	}
	if !slices.IsSortedFunc(list.Items, func(a, b gen.Template) int { return strings.Compare(a.Name, b.Name) }) {
		t.Fatal("templates not sorted by name")
	}

	var one gen.Template
	resp = h.do(http.MethodGet, "/v1/templates/tpl-read-auto", nil)
	h.expect(resp, http.StatusOK, "")
	resp.decode(t, &one)
	if one.BuildPolicy != "auto" || one.ActiveBuild != nil || one.ReadyServers != 0 {
		t.Fatalf("template %+v", one)
	}
	h.expect(h.do(http.MethodGet, "/v1/templates/does-not-exist", nil), http.StatusNotFound, "about:blank")
	h.expect(h.do(http.MethodGet, "/v1/templates/Not_A_Name", nil), http.StatusBadRequest, "about:blank")

	var capacity gen.Capacity
	resp = h.do(http.MethodGet, "/v1/capacity", nil)
	h.expect(resp, http.StatusOK, "")
	resp.decode(t, &capacity)
	if !slices.Contains(capacity.Templates, gen.TemplateCapacity{Template: "tpl-read", ReadyServers: 3, AllocatedServers: 2}) {
		t.Fatalf("capacity %+v", capacity)
	}
}

func TestBuilds(t *testing.T) {
	h := newHarness(t)
	older := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	newer := time.Now().Add(-time.Hour).Truncate(time.Second)
	createBuild(t, "201", spawnpointv1alpha1.GameBuildPhaseVerified, &older)
	createBuild(t, "202", spawnpointv1alpha1.GameBuildPhaseFailed, &newer)
	createBuild(t, "203", "", nil)

	var list gen.BuildList
	resp := h.do(http.MethodGet, "/v1/builds", nil)
	h.expect(resp, http.StatusOK, "")
	resp.decode(t, &list)
	var names []string
	for _, b := range list.Items {
		if slices.Contains([]string{"cs2-201", "cs2-202", "cs2-203"}, b.Name) {
			names = append(names, b.Name)
		}
	}
	if !slices.Equal(names, []string{"cs2-203", "cs2-202", "cs2-201"}) {
		t.Fatalf("order %v, want builds without startedAt first, then newest first", names)
	}

	var b gen.Build
	resp = h.do(http.MethodGet, "/v1/builds/cs2-201", nil)
	h.expect(resp, http.StatusOK, "")
	resp.decode(t, &b)
	if b.Phase != "Verified" || b.BuildId != "201" || b.ReportedVersion == nil || b.StartedAt == nil || b.FinishedAt == nil {
		t.Fatalf("build %+v", b)
	}
	resp = h.do(http.MethodGet, "/v1/builds/cs2-203", nil)
	resp.decode(t, &b)
	if b.Phase != "Pending" {
		t.Fatalf("build without status: %+v", b)
	}
	h.expect(h.do(http.MethodGet, "/v1/builds/cs2-999", nil), http.StatusNotFound, "about:blank")
}

func TestPromote(t *testing.T) {
	h := newHarness(t)
	createBuild(t, "301", spawnpointv1alpha1.GameBuildPhaseVerified, nil)
	createSnapshot(t, "cs2-301", true)
	createBuild(t, "302", spawnpointv1alpha1.GameBuildPhaseVerifying, nil)
	createTemplate(t, "tpl-promote", manual(""))
	createTemplate(t, "tpl-promote-auto")

	resp := h.do(http.MethodPost, "/v1/builds/cs2-301/promote", map[string]any{"template": "tpl-promote"},
		withScopes("spawnpoint:builds"))
	h.expect(resp, http.StatusAccepted, "")
	tpl := &spawnpointv1alpha1.ServerTemplate{}
	if err := k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: "tpl-promote"}, tpl); err != nil {
		t.Fatal(err)
	}
	if tpl.Spec.PromotedBuild != "cs2-301" {
		t.Fatalf("promotedBuild %q", tpl.Spec.PromotedBuild)
	}
	// Again: no-op, still 202.
	rv := tpl.ResourceVersion
	h.expect(h.do(http.MethodPost, "/v1/builds/cs2-301/promote", map[string]any{"template": "tpl-promote"}), http.StatusAccepted, "")
	_ = k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: "tpl-promote"}, tpl)
	if tpl.ResourceVersion != rv {
		t.Fatal("repeated promote changed the template")
	}

	h.expect(h.do(http.MethodPost, "/v1/builds/cs2-302/promote", map[string]any{"template": "tpl-promote"}),
		http.StatusConflict, ptBuildNotVerified.name)
	h.expect(h.do(http.MethodPost, "/v1/builds/cs2-301/promote", map[string]any{"template": "tpl-promote-auto"}),
		http.StatusConflict, ptTemplateNotManual.name)
	h.expect(h.do(http.MethodPost, "/v1/builds/cs2-301/promote", map[string]any{"template": "missing"}),
		http.StatusUnprocessableEntity, ptUnknownTemplate.name)
	h.expect(h.do(http.MethodPost, "/v1/builds/cs2-999/promote", map[string]any{"template": "tpl-promote"}),
		http.StatusNotFound, "about:blank")
	h.expect(h.do(http.MethodPost, "/v1/builds/cs2-301/promote", map[string]any{"template": "tpl-promote", "extra": 1}),
		http.StatusUnprocessableEntity, ptValidation.name)
	h.expect(h.do(http.MethodPost, "/v1/builds/cs2-301/promote", map[string]any{}),
		http.StatusUnprocessableEntity, ptValidation.name)
}

// TestPromoteUnpromotableBuild: a Verified build whose snapshot is missing or not ready, or that is
// being deleted (build retention), is answered 409 build-not-verified and the template stays.
func TestPromoteUnpromotableBuild(t *testing.T) {
	h := newHarness(t)
	createTemplate(t, "tpl-unpromotable", manual(""))
	createBuild(t, "311", spawnpointv1alpha1.GameBuildPhaseVerified, nil) // no snapshot
	createBuild(t, "312", spawnpointv1alpha1.GameBuildPhaseVerified, nil)
	createSnapshot(t, "cs2-312", false)
	createBuild(t, "313", spawnpointv1alpha1.GameBuildPhaseVerified, nil)
	createSnapshot(t, "cs2-313", true)
	// cs2-313 is being deleted; a finalizer holds it.
	gb := &spawnpointv1alpha1.GameBuild{}
	key := client.ObjectKey{Namespace: testNamespace, Name: "cs2-313"}
	if err := k8s.Get(ctx(), key, gb); err != nil {
		t.Fatal(err)
	}
	gb.Finalizers = []string{"spawnpoint.sxcs.de/test"}
	if err := k8s.Update(ctx(), gb); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := k8s.Get(ctx(), key, gb); err == nil {
			gb.Finalizers = nil
			_ = k8s.Update(ctx(), gb)
		}
	})
	if err := k8s.Delete(ctx(), gb); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"cs2-311", "cs2-312", "cs2-313"} {
		resp := h.do(http.MethodPost, "/v1/builds/"+b+"/promote", map[string]any{"template": "tpl-unpromotable"})
		h.expect(resp, http.StatusConflict, ptBuildNotVerified.name)
	}
	tpl := &spawnpointv1alpha1.ServerTemplate{}
	if err := k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: "tpl-unpromotable"}, tpl); err != nil {
		t.Fatal(err)
	}
	if tpl.Spec.PromotedBuild != "" {
		t.Fatalf("promotedBuild %q", tpl.Spec.PromotedBuild)
	}
}

// TestPromoteGameMismatch uses a fake client: the CRDs only know the game cs2 so far.
func TestPromoteGameMismatch(t *testing.T) {
	gb := &spawnpointv1alpha1.GameBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "other-1", Namespace: testNamespace},
		Spec:       spawnpointv1alpha1.GameBuildSpec{Game: "other", SteamAppID: 1, BuildID: "1"},
		Status:     spawnpointv1alpha1.GameBuildStatus{Phase: spawnpointv1alpha1.GameBuildPhaseVerified},
	}
	tpl := &spawnpointv1alpha1.ServerTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "tpl", Namespace: testNamespace},
		Spec:       spawnpointv1alpha1.ServerTemplateSpec{Game: spawnpointv1alpha1.GameCS2, BuildPolicy: spawnpointv1alpha1.BuildPolicyManual},
	}
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(gb, tpl).Build()
	h := newHarness(t, func(s *Server) { s.Client, s.APIReader = c, c })
	resp := h.do(http.MethodPost, "/v1/builds/other-1/promote", map[string]any{"template": "tpl"})
	h.expect(resp, http.StatusUnprocessableEntity, ptGameMismatch.name)
}

func TestCreateLease(t *testing.T) {
	h := newHarness(t)
	createTemplate(t, "tpl-create")
	key := "konventix-match-create"
	name := leaseName(key)
	t.Cleanup(func() { deleteLeaseNow(name) })
	body := map[string]any{"template": "tpl-create", "labels": map[string]string{"konventix.match-id": "4711"}}

	resp := h.do(http.MethodPost, "/v1/leases", body, withKey(key), withScopes("spawnpoint:leases"))
	h.expect(resp, http.StatusAccepted, "")
	if resp.header.Get("Location") != "/v1/leases/"+name {
		t.Fatalf("Location %q", resp.header.Get("Location"))
	}
	var lease gen.Lease
	resp.decode(t, &lease)
	if lease.Id != name || lease.Phase != "Pending" || lease.TtlSeconds != 3600 || lease.Labels["konventix.match-id"] != "4711" ||
		lease.Template != "tpl-create" {
		t.Fatalf("lease %+v", lease)
	}
	stored := getLease(t, name)
	if stored.Labels[spawnpointv1alpha1.LabelTemplate] != "tpl-create" || stored.Spec.IdempotencyKey != key ||
		stored.Annotations[spawnpointv1alpha1.RequestHashAnnotation] == "" || stored.Spec.TTLSeconds != 3600 ||
		stored.Spec.AllocationDeadlineSeconds == nil || *stored.Spec.AllocationDeadlineSeconds != 300 {
		t.Fatalf("stored lease %+v", stored)
	}

	// Replay: 200 with the current state, also once Ready and after a renew.
	setLeaseStatus(t, name, func(s *spawnpointv1alpha1.ServerLeaseStatus) {
		s.Phase = spawnpointv1alpha1.LeasePhaseReady
		now := metav1.NewTime(time.Now().Truncate(time.Second))
		s.AllocatedAt = &now
		s.ExpiresAt = &metav1.Time{Time: now.Add(time.Hour)}
		s.Endpoint = &spawnpointv1alpha1.LeaseEndpoint{Host: "10.99.142.111", Port: 27015, TVPort: 27020}
		s.Build = "cs2-1"
	})
	h.expect(h.do(http.MethodPost, "/v1/leases/"+name+"/renew", map[string]any{"ttlSeconds": 7000}), http.StatusOK, "")
	resp = h.do(http.MethodPost, "/v1/leases", body, withKey(key))
	h.expect(resp, http.StatusOK, "")
	resp.decode(t, &lease)
	if lease.Phase != "Ready" || lease.Endpoint == nil || lease.Endpoint.Host != "10.99.142.111" || lease.TtlSeconds != 7000 {
		t.Fatalf("replayed lease %+v", lease)
	}

	// Same key, different body (also: a field given explicitly that was absent before).
	h.expect(h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-create"}, withKey(key)),
		http.StatusUnprocessableEntity, ptIdempotencyKeyMismatch.name)
	body2 := map[string]any{"template": "tpl-create", "labels": map[string]string{"konventix.match-id": "4711"}, "allocationDeadlineSeconds": 300}
	h.expect(h.do(http.MethodPost, "/v1/leases", body2, withKey(key)), http.StatusUnprocessableEntity, ptIdempotencyKeyMismatch.name)
}

func TestCreateLeaseConcurrentIdenticalRequests(t *testing.T) {
	h := newHarness(t)
	createTemplate(t, "tpl-concurrent")
	key := "concurrent-key"
	t.Cleanup(func() { deleteLeaseNow(leaseName(key)) })
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Go(func() {
			codes[i] = h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-concurrent", "ttlSeconds": 600},
				withKey(key)).code
		})
	}
	wg.Wait()
	slices.Sort(codes)
	if codes[0] != http.StatusOK || codes[len(codes)-1] != http.StatusAccepted || slices.Index(codes, http.StatusAccepted) != len(codes)-1 {
		t.Fatalf("codes %v, want one 202 and 200 for the rest", codes)
	}
}

func TestCreateLeaseErrors(t *testing.T) {
	h := newHarness(t)
	createTemplate(t, "tpl-errors")
	ok := map[string]any{"template": "tpl-errors"}
	for name, tc := range map[string]struct {
		body    any
		raw     string
		opts    []reqOpt
		code    int
		problem string
	}{
		"missing key":           {body: ok, code: 400, problem: ptIdempotencyKeyMissing.name},
		"key with space":        {body: ok, opts: []reqOpt{withKey("a b")}, code: 400, problem: ptIdempotencyKeyMissing.name},
		"key too long":          {body: ok, opts: []reqOpt{withKey(strings.Repeat("k", 256))}, code: 400, problem: ptIdempotencyKeyMissing.name},
		"unknown template":      {body: map[string]any{"template": "nope"}, code: 422, problem: ptUnknownTemplate.name},
		"ttl above max":         {body: map[string]any{"template": "tpl-errors", "ttlSeconds": 7201}, code: 422, problem: ptTTLExceedsMax.name},
		"ttl below schema":      {body: map[string]any{"template": "tpl-errors", "ttlSeconds": 30}, code: 422, problem: ptValidation.name},
		"deadline above max":    {body: map[string]any{"template": "tpl-errors", "allocationDeadlineSeconds": 3601}, code: 422, problem: ptValidation.name},
		"unknown field":         {body: map[string]any{"template": "tpl-errors", "foo": 1}, code: 422, problem: ptValidation.name},
		"missing template":      {body: map[string]any{"ttlSeconds": 600}, code: 422, problem: ptValidation.name},
		"bad label value":       {body: map[string]any{"template": "tpl-errors", "labels": map[string]string{"a": "-x-"}}, code: 422, problem: ptValidation.name},
		"bad label key":         {body: map[string]any{"template": "tpl-errors", "labels": map[string]string{"a/b/c": "x"}}, code: 422, problem: ptValidation.name},
		"reserved label":        {body: map[string]any{"template": "tpl-errors", "labels": map[string]string{"spawnpoint.sxcs.de/lease": "x"}}, code: 422, problem: ptReservedLabel.name},
		"reserved subdomain":    {body: map[string]any{"template": "tpl-errors", "labels": map[string]string{"foo.k8s.io/x": "x"}}, code: 422, problem: ptReservedLabel.name},
		"placement":             {body: map[string]any{"template": "tpl-errors", "placement": map[string]any{"site": "a"}}, code: 422, problem: ptPlacementUnsupported.name},
		"malformed json":        {raw: `{"template":`, code: 400, problem: "about:blank"},
		"no body":               {raw: "", code: 400, problem: "about:blank"},
		"wrong type of a field": {body: map[string]any{"template": "tpl-errors", "ttlSeconds": "long"}, code: 422, problem: ptValidation.name},
	} {
		t.Run(name, func(t *testing.T) {
			opts := tc.opts
			if !strings.HasPrefix(name, "missing key") && len(opts) == 0 {
				opts = append(opts, withKey("errors-"+strings.ReplaceAll(name, " ", "-")))
			}
			if tc.raw != "" || tc.body == nil {
				opts = append(opts, withRawBody(tc.raw))
			}
			resp := h.do(http.MethodPost, "/v1/leases", tc.body, opts...)
			h.expect(resp, tc.code, tc.problem)
			if tc.problem == ptValidation.name && (resp.problem.InvalidParams == nil || len(*resp.problem.InvalidParams) == 0) {
				t.Fatalf("validation problem without invalidParams: %s", resp.body)
			}
		})
	}
	// Nothing was created; an empty placement is fine.
	resp := h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-errors", "placement": map[string]any{}}, withKey("errors-empty-placement"))
	h.expect(resp, http.StatusAccepted, "")
	deleteLeaseNow(leaseName("errors-empty-placement"))
}

func TestLeaseLifecycleEndpoints(t *testing.T) {
	h := newHarness(t)
	createTemplate(t, "tpl-life")
	key := "life-key"
	name := leaseName(key)
	t.Cleanup(func() { deleteLeaseNow(name) })
	h.expect(h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-life", "ttlSeconds": 600}, withKey(key)),
		http.StatusAccepted, "")

	var lease gen.Lease
	resp := h.do(http.MethodGet, "/v1/leases/"+name, nil)
	h.expect(resp, http.StatusOK, "")
	resp.decode(t, &lease)
	if lease.Phase != "Pending" || lease.AllocatedAt != nil {
		t.Fatalf("lease %+v", lease)
	}
	h.expect(h.do(http.MethodGet, "/v1/leases/lease-ffffffffffffffff", nil), http.StatusNotFound, "about:blank")
	h.expect(h.do(http.MethodGet, "/v1/leases/not-a-lease", nil), http.StatusBadRequest, "about:blank")

	// Credentials before Ready.
	resp = h.do(http.MethodGet, "/v1/leases/"+name+"/credentials", nil)
	h.expect(resp, http.StatusConflict, ptLeaseNotReady.name)

	// Renew: no-op, decrease, above max, raise.
	h.expect(h.do(http.MethodPost, "/v1/leases/"+name+"/renew", map[string]any{"ttlSeconds": 600}), http.StatusOK, "")
	h.expect(h.do(http.MethodPost, "/v1/leases/"+name+"/renew", map[string]any{"ttlSeconds": 300}),
		http.StatusUnprocessableEntity, ptTTLDecrease.name)
	h.expect(h.do(http.MethodPost, "/v1/leases/"+name+"/renew", map[string]any{"ttlSeconds": 7201}),
		http.StatusUnprocessableEntity, ptTTLExceedsMax.name)
	h.expect(h.do(http.MethodPost, "/v1/leases/"+name+"/renew", map[string]any{"ttlSeconds": 10}),
		http.StatusUnprocessableEntity, ptValidation.name)
	resp = h.do(http.MethodPost, "/v1/leases/"+name+"/renew", map[string]any{"ttlSeconds": 1200})
	h.expect(resp, http.StatusOK, "")
	resp.decode(t, &lease)
	if lease.TtlSeconds != 1200 || getLease(t, name).Spec.TTLSeconds != 1200 {
		t.Fatalf("renew did not raise the TTL: %+v", lease)
	}
	h.expect(h.do(http.MethodPost, "/v1/leases/lease-ffffffffffffffff/renew", map[string]any{"ttlSeconds": 1200}),
		http.StatusNotFound, "about:blank")

	// Ready with credentials.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: spawnpointv1alpha1.CredentialsSecretName(name), Namespace: testNamespace},
		Data: map[string][]byte{
			spawnpointv1alpha1.CredentialsKeyRCONPassword:   []byte("rcon-pw-0123456789abcdef"),
			spawnpointv1alpha1.CredentialsKeyServerPassword: {},
		},
	}
	l := getLease(t, name)
	secret.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(l, spawnpointv1alpha1.GroupVersion.WithKind("ServerLease"))}
	if err := k8s.Create(ctx(), secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), secret) })
	setLeaseStatus(t, name, func(s *spawnpointv1alpha1.ServerLeaseStatus) {
		s.Phase = spawnpointv1alpha1.LeasePhaseReady
		now := metav1.NewTime(time.Now().Truncate(time.Second))
		s.AllocatedAt = &now
		s.ExpiresAt = &metav1.Time{Time: now.Add(20 * time.Minute)}
		s.Endpoint = &spawnpointv1alpha1.LeaseEndpoint{Host: "10.99.142.112", Port: 27015, TVPort: 27020}
		s.Build = "cs2-1"
	})
	// Ready but without credentialsRef yet.
	h.expect(h.do(http.MethodGet, "/v1/leases/"+name+"/credentials", nil), http.StatusConflict, ptLeaseNotReady.name)
	setLeaseStatus(t, name, func(s *spawnpointv1alpha1.ServerLeaseStatus) { s.CredentialsRef = secret.Name })
	resp = h.do(http.MethodGet, "/v1/leases/"+name+"/credentials", nil, withScopes("spawnpoint:credentials"))
	h.expect(resp, http.StatusOK, "")
	var creds gen.Credentials
	resp.decode(t, &creds)
	if creds.RconPassword != "rcon-pw-0123456789abcdef" || creds.ServerPassword != "" {
		t.Fatalf("credentials %+v", creds)
	}
	if resp.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control %q", resp.header.Get("Cache-Control"))
	}
	logs := h.logs.text()
	if strings.Contains(logs, "rcon-pw-0123456789abcdef") {
		t.Fatal("the RCON password is in the logs")
	}
	if !containsAll(logs, "audit", "Credentials requested", "test-client", name, "granted") {
		t.Fatalf("no audit line: %s", logs)
	}

	// GET shows endpoint and expiry.
	resp = h.do(http.MethodGet, "/v1/leases/"+name, nil)
	resp.decode(t, &lease)
	if lease.Phase != "Ready" || lease.Endpoint == nil || lease.Endpoint.TvPort != 27020 || lease.ExpiresAt == nil || lease.Build == nil {
		t.Fatalf("ready lease %+v", lease)
	}

	// Release: 202 while it exists (also a second time while the finalizer holds it), then 204.
	l = getLease(t, name)
	l.Finalizers = append(l.Finalizers, "test.spawnpoint.sxcs.de/hold")
	if err := k8s.Update(ctx(), l); err != nil {
		t.Fatal(err)
	}
	h.expect(h.do(http.MethodDelete, "/v1/leases/"+name, nil), http.StatusAccepted, "")
	h.expect(h.do(http.MethodDelete, "/v1/leases/"+name, nil), http.StatusAccepted, "")
	h.expect(h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-life", "ttlSeconds": 600}, withKey(key)),
		http.StatusConflict, ptLeaseReleasing.name)
	h.expect(h.do(http.MethodPost, "/v1/leases/"+name+"/renew", map[string]any{"ttlSeconds": 1800}),
		http.StatusConflict, ptLeaseTerminal.name)
	h.expect(h.do(http.MethodGet, "/v1/leases/"+name+"/credentials", nil), http.StatusConflict, ptLeaseNotReady.name)
	deleteLeaseNow(name)
	h.expect(h.do(http.MethodDelete, "/v1/leases/"+name, nil), http.StatusNoContent, "")
	h.expect(h.do(http.MethodGet, "/v1/leases/"+name, nil), http.StatusNotFound, "about:blank")
	h.expect(h.do(http.MethodGet, "/v1/leases/"+name+"/credentials", nil), http.StatusNotFound, "about:blank")

	// The same key creates a new lease with the same id once the old one is gone.
	h.expect(h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-life", "ttlSeconds": 600}, withKey(key)),
		http.StatusAccepted, "")
}

func TestRenewTerminalLease(t *testing.T) {
	h := newHarness(t)
	createTemplate(t, "tpl-terminal")
	for _, phase := range []spawnpointv1alpha1.LeasePhase{spawnpointv1alpha1.LeasePhaseExpired, spawnpointv1alpha1.LeasePhaseFailed} {
		key := "terminal-" + string(phase)
		name := leaseName(key)
		t.Cleanup(func() { deleteLeaseNow(name) })
		h.expect(h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-terminal"}, withKey(key)), http.StatusAccepted, "")
		setLeaseStatus(t, name, func(s *spawnpointv1alpha1.ServerLeaseStatus) {
			s.Phase = phase
			s.FinishedAt = &metav1.Time{Time: time.Now().Truncate(time.Second)}
			s.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Gone",
				Message: "lease " + strings.ToLower(string(phase)), LastTransitionTime: metav1.Now()}}
		})
		h.expect(h.do(http.MethodPost, "/v1/leases/"+name+"/renew", map[string]any{"ttlSeconds": 4000}),
			http.StatusConflict, ptLeaseTerminal.name)
		// A replay still answers 200 with the terminal state and its message.
		resp := h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-terminal"}, withKey(key))
		h.expect(resp, http.StatusOK, "")
		var lease gen.Lease
		resp.decode(t, &lease)
		if string(lease.Phase) != string(phase) || lease.Message == nil {
			t.Fatalf("lease %+v", lease)
		}
		h.expect(h.do(http.MethodGet, "/v1/leases/"+name+"/credentials", nil), http.StatusConflict, ptLeaseNotReady.name)
		h.expect(h.do(http.MethodDelete, "/v1/leases/"+name, nil), http.StatusAccepted, "")
	}
}

func TestListLeases(t *testing.T) {
	h := newHarness(t)
	createTemplate(t, "tpl-list")
	names := make([]string, 0, 7)
	for i := range 7 {
		key := fmt.Sprintf("list-%d", i)
		names = append(names, leaseName(key))
		labels := map[string]string{"test": "list", "konventix.match-id": fmt.Sprint(i)}
		h.expect(h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-list", "labels": labels}, withKey(key)),
			http.StatusAccepted, "")
	}
	t.Cleanup(func() {
		for _, n := range names {
			deleteLeaseNow(n)
		}
	})
	slices.Sort(names)
	// Two Ready, one Failed.
	for i, phase := range []spawnpointv1alpha1.LeasePhase{"Ready", "Ready", "Failed"} {
		setLeaseStatus(t, leaseName(fmt.Sprintf("list-%d", i)), func(s *spawnpointv1alpha1.ServerLeaseStatus) { s.Phase = phase })
	}

	list := func(query string, opts ...reqOpt) (gen.LeaseList, *response) {
		t.Helper()
		resp := h.do(http.MethodGet, "/v1/leases?"+query, nil, opts...)
		var out gen.LeaseList
		if resp.code == http.StatusOK {
			resp.decode(t, &out)
		}
		return out, resp
	}
	ids := func(l gen.LeaseList) []string {
		out := make([]string, 0, len(l.Items))
		for _, x := range l.Items {
			out = append(out, x.Id)
		}
		return out
	}

	all, resp := list("label=" + url.QueryEscape("test=list"))
	h.expect(resp, http.StatusOK, "")
	if !slices.Equal(ids(all), names) || all.Continue != nil {
		t.Fatalf("all: %v, want %v", ids(all), names)
	}
	one, _ := list("label=" + url.QueryEscape("test==list,konventix.match-id=3"))
	if !slices.Equal(ids(one), []string{leaseName("list-3")}) {
		t.Fatalf("AND selector: %v", ids(one))
	}
	byPhase, _ := list("label=test%3Dlist&phase=Ready&phase=Failed")
	if len(byPhase.Items) != 3 {
		t.Fatalf("phase filter: %v", ids(byPhase))
	}
	pending, _ := list("label=test%3Dlist&phase=Pending")
	if len(pending.Items) != 4 {
		t.Fatalf("leases without status count as Pending: %v", ids(pending))
	}

	// Pagination: pages of 3 over the same snapshot.
	var paged []string
	query := "label=test%3Dlist&limit=3"
	for page := 0; ; page++ {
		l, resp := list(query)
		h.expect(resp, http.StatusOK, "")
		if len(l.Items) > 3 {
			t.Fatalf("page with %d items", len(l.Items))
		}
		paged = append(paged, ids(l)...)
		if l.Continue == nil {
			break
		}
		if page > 5 {
			t.Fatal("pagination does not end")
		}
		// A lease created mid-list is not part of the snapshot.
		if page == 0 {
			h.expect(h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-list", "labels": map[string]string{"test": "list"}},
				withKey("list-late")), http.StatusAccepted, "")
			names2 := leaseName("list-late")
			t.Cleanup(func() { deleteLeaseNow(names2) })
		}
		query = "label=test%3Dlist&limit=3&continue=" + url.QueryEscape(*l.Continue)
	}
	if !slices.Equal(paged, names) {
		t.Fatalf("paged %v, want %v", paged, names)
	}
	// Paginated with a phase filter: full pages of matching leases.
	var readyOrFailed []string
	query = "label=test%3Dlist&phase=Ready&phase=Failed&limit=2"
	for range 5 {
		l, _ := list(query)
		readyOrFailed = append(readyOrFailed, ids(l)...)
		if l.Continue == nil {
			break
		}
		query = "label=test%3Dlist&phase=Ready&phase=Failed&limit=2&continue=" + url.QueryEscape(*l.Continue)
	}
	if len(readyOrFailed) != 3 {
		t.Fatalf("paged phase filter: %v", readyOrFailed)
	}

	first, _ := list("label=test%3Dlist&limit=2")
	// The token only works with its filters.
	_, resp = list("label=test%3Dlist&phase=Ready&limit=2&continue=" + url.QueryEscape(*first.Continue))
	h.expect(resp, http.StatusBadRequest, ptInvalidContinue.name)
	_, resp = list("continue=not-a-token")
	h.expect(resp, http.StatusBadRequest, ptInvalidContinue.name)
	broken := encodeContinue(continueToken{V: continueTokenVersion, Kube: "garbage", Filter: filterHash("", nil)})
	_, resp = list("continue=" + url.QueryEscape(broken))
	h.expect(resp, http.StatusBadRequest, ptInvalidContinue.name)

	for _, sel := range []string{"test!=list", "test in (list)", "test", "!test", "=x", "a=b=c"} {
		_, resp = list("label=" + url.QueryEscape(sel))
		h.expect(resp, http.StatusBadRequest, ptInvalidLabelSelector.name)
	}
	_, resp = list("phase=Running")
	h.expect(resp, http.StatusBadRequest, "about:blank")
	_, resp = list("limit=0")
	h.expect(resp, http.StatusBadRequest, "about:blank")
	_, resp = list("limit=501")
	h.expect(resp, http.StatusBadRequest, "about:blank")
}

// expiringReader answers lists that carry a continue token like Kubernetes after the token's
// snapshot was compacted.
type expiringReader struct{ client.Reader }

func (r expiringReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	o := &client.ListOptions{}
	o.ApplyOptions(opts)
	if o.Continue != "" {
		return apierrors.NewResourceExpired("The provided continue parameter is too old")
	}
	return r.Reader.List(ctx, list, opts...)
}

func TestListLeasesContinueExpired(t *testing.T) {
	h := newHarness(t, func(s *Server) { s.APIReader = expiringReader{k8s} })
	createTemplate(t, "tpl-expired")
	for i := range 3 {
		key := fmt.Sprintf("expired-%d", i)
		t.Cleanup(func() { deleteLeaseNow(leaseName(key)) })
		h.expect(h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-expired", "labels": map[string]string{"test": "expired"}},
			withKey(key)), http.StatusAccepted, "")
	}
	resp := h.do(http.MethodGet, "/v1/leases?label=test%3Dexpired&limit=1", nil)
	var l gen.LeaseList
	resp.decode(t, &l)
	if l.Continue == nil {
		t.Fatal("no continue token")
	}
	resp = h.do(http.MethodGet, "/v1/leases?label=test%3Dexpired&limit=1&continue="+url.QueryEscape(*l.Continue), nil)
	h.expect(resp, http.StatusGone, ptContinueExpired.name)
}

// failingClient fails every call like an unreachable API server.
type failingClient struct{ client.Client }

var errUnreachable = errors.New("dial tcp 10.43.0.1:443: connect: connection refused")

func (failingClient) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errUnreachable
}
func (failingClient) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errUnreachable
}

func TestKubernetesUnavailable(t *testing.T) {
	h := newHarness(t, func(s *Server) { s.Client, s.APIReader = failingClient{k8s}, failingClient{k8s} })
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/templates", nil},
		{http.MethodGet, "/v1/templates/x", nil},
		{http.MethodGet, "/v1/capacity", nil},
		{http.MethodGet, "/v1/builds", nil},
		{http.MethodGet, "/v1/builds/cs2-1", nil},
		{http.MethodPost, "/v1/builds/cs2-1/promote", map[string]any{"template": "x"}},
		{http.MethodGet, "/v1/leases", nil},
		{http.MethodPost, "/v1/leases", map[string]any{"template": "x"}},
		{http.MethodGet, "/v1/leases/lease-0000000000000000", nil},
		{http.MethodDelete, "/v1/leases/lease-0000000000000000", nil},
		{http.MethodPost, "/v1/leases/lease-0000000000000000/renew", map[string]any{"ttlSeconds": 600}},
		{http.MethodGet, "/v1/leases/lease-0000000000000000/credentials", nil},
	} {
		resp := h.do(tc.method, tc.path, tc.body, withKey("unavailable"))
		h.expect(resp, http.StatusServiceUnavailable, "about:blank")
		if resp.header.Get("Retry-After") == "" {
			t.Fatalf("%s %s: no Retry-After", tc.method, tc.path)
		}
	}
}

func TestEventStream(t *testing.T) {
	h := newHarness(t, func(s *Server) { s.KeepAlive = 100 * time.Millisecond })
	req, _ := http.NewRequest(http.MethodGet, h.http.URL+"/v1/events", nil)
	tok, _ := issuer.Token(oidctest.TokenOptions{Scope: "spawnpoint:leases"})
	req.Header.Set("Authorization", "Bearer "+tok)
	reqCtx := t.Context()
	resp, err := http.DefaultClient.Do(req.WithContext(reqCtx))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" ||
		resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("stream: %d %v", resp.StatusCode, resp.Header)
	}
	h.validate(req, &response{code: resp.StatusCode, header: resp.Header})
	lines := make(chan string, 100)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	next := func() string {
		t.Helper()
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("stream closed")
			}
			return l
		case <-time.After(5 * time.Second):
			t.Fatal("no line from the stream")
		}
		return ""
	}
	if l := next(); l != ": keepalive" {
		t.Fatalf("first line %q, want the keepalive", l)
	}

	// A lease moving Allocating -> Ready emits lease.ready; Pending -> Allocating emits nothing.
	allocated := metav1.NewTime(time.Date(2026, 10, 4, 18, 0, 3, 0, time.UTC))
	old := &spawnpointv1alpha1.ServerLease{ObjectMeta: metav1.ObjectMeta{Name: "lease-d74377905d39a64b", UID: "3f1c2a9e-7b4d-4e8a-9c61-2d5f0b8e4a17"},
		Spec:   spawnpointv1alpha1.ServerLeaseSpec{Labels: map[string]spawnpointv1alpha1.LabelValue{"konventix.match-id": "4711"}},
		Status: spawnpointv1alpha1.ServerLeaseStatus{Phase: spawnpointv1alpha1.LeasePhasePending}}
	cur := old.DeepCopy()
	cur.Status.Phase = spawnpointv1alpha1.LeasePhaseAllocating
	h.server.Events.LeaseChanged(old, cur)
	old = cur.DeepCopy()
	cur.Status.Phase = spawnpointv1alpha1.LeasePhaseReady
	cur.Status.AllocatedAt = &allocated
	h.server.Events.LeaseChanged(old, cur)
	h.server.Events.LeaseChanged(cur, cur) // no phase change, no event

	var frame []string
	for len(frame) < 3 {
		if l := next(); l != ": keepalive" && l != "" {
			frame = append(frame, l)
		}
	}
	want := []string{
		"id: evt-4d626fb99c8e25d5",
		"event: lease.ready",
		`data: {"id":"evt-4d626fb99c8e25d5","type":"lease.ready","occurredAt":"2026-10-04T18:00:03Z",` +
			`"lease":"lease-d74377905d39a64b","labels":{"konventix.match-id":"4711"}}`,
	}
	if !slices.Equal(frame, want) {
		t.Fatalf("frame\n%s\nwant\n%s", strings.Join(frame, "\n"), strings.Join(want, "\n"))
	}
	var ev notify.Event
	if err := json.Unmarshal([]byte(strings.TrimPrefix(frame[2], "data: ")), &ev); err != nil {
		t.Fatal(err)
	}
	// The data line is an Event of the contract.
	schemaRef := contract.Components.Schemas["Event"]
	var asMap any
	_ = json.Unmarshal([]byte(strings.TrimPrefix(frame[2], "data: ")), &asMap)
	if err := schemaRef.Value.VisitJSON(asMap); err != nil {
		t.Fatalf("event violates the contract schema: %v", err)
	}

	// Build events.
	gbOld := &spawnpointv1alpha1.GameBuild{ObjectMeta: metav1.ObjectMeta{Name: "cs2-5", UID: "u5"},
		Status: spawnpointv1alpha1.GameBuildStatus{Phase: spawnpointv1alpha1.GameBuildPhaseVerifying}}
	gbNew := gbOld.DeepCopy()
	gbNew.Status.Phase = spawnpointv1alpha1.GameBuildPhaseVerified
	gbNew.Status.FinishedAt = &allocated
	h.server.Events.BuildChanged(gbOld, gbNew)
	frame = nil
	for len(frame) < 3 {
		if l := next(); l != ": keepalive" && l != "" {
			frame = append(frame, l)
		}
	}
	if frame[1] != "event: build.verified" || !strings.Contains(frame[2], `"build":"cs2-5"`) {
		t.Fatalf("build frame %v", frame)
	}
}

// TestEventStreamFromInformers checks the event derivation from a real informer cache.
func TestEventStreamFromInformers(t *testing.T) {
	hub := NewHub()
	c, err := newTestCache()
	if err != nil {
		t.Fatal(err)
	}
	cacheCtx := t.Context()
	if err := hub.Watch(cacheCtx, c); err != nil {
		t.Fatal(err)
	}
	go func() { _ = c.Start(cacheCtx) }()
	if !c.WaitForCacheSync(cacheCtx) {
		t.Fatal("cache not synced")
	}
	events, unsubscribe := hub.Subscribe()
	defer unsubscribe()

	h := newHarness(t)
	createTemplate(t, "tpl-informer")
	key := "informer-key"
	name := leaseName(key)
	t.Cleanup(func() { deleteLeaseNow(name) })
	h.expect(h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-informer"}, withKey(key)), http.StatusAccepted, "")
	setLeaseStatus(t, name, func(s *spawnpointv1alpha1.ServerLeaseStatus) { s.Phase = spawnpointv1alpha1.LeasePhaseAllocating })
	l := setLeaseStatus(t, name, func(s *spawnpointv1alpha1.ServerLeaseStatus) {
		s.Phase = spawnpointv1alpha1.LeasePhaseFailed
		s.FinishedAt = &metav1.Time{Time: time.Now().Truncate(time.Second)}
	})
	select {
	case ev := <-events:
		if ev.Type != notify.LeaseFailed || ev.Lease != name || ev.ID != notify.EventID(name, string(l.UID), "Failed") {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no event from the informer")
	}
}

// countingReader counts List calls.
type countingReader struct {
	client.Reader
	lists atomic.Int64
}

func (r *countingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	r.lists.Add(1)
	return r.Reader.List(ctx, list, opts...)
}

// TestListLeasesBoundsKubernetesPages: limit=1 with a filter that matches nothing must not walk all
// leases in pages of one; after maxKubePagesPerList Kubernetes pages the answer is a short (here
// empty) page with a continue token, and following the tokens ends the list.
func TestListLeasesBoundsKubernetesPages(t *testing.T) {
	reader := &countingReader{Reader: k8s}
	h := newHarness(t, func(s *Server) { s.APIReader = reader })
	createTemplate(t, "tpl-pages")
	n := 2*maxKubePagesPerList + 3
	for i := range n {
		key := fmt.Sprintf("pages-%d", i)
		t.Cleanup(func() { deleteLeaseNow(leaseName(key)) })
		h.expect(h.do(http.MethodPost, "/v1/leases", map[string]any{"template": "tpl-pages", "labels": map[string]string{"test": "pages"}},
			withKey(key)), http.StatusAccepted, "")
	}
	query := "label=test%3Dnothing-matches&limit=1"
	requests := 0
	for {
		reader.lists.Store(0)
		resp := h.do(http.MethodGet, "/v1/leases?"+query, nil)
		h.expect(resp, http.StatusOK, "")
		requests++
		if got := reader.lists.Load(); got > maxKubePagesPerList {
			t.Fatalf("one request made %d Kubernetes list calls, want at most %d", got, maxKubePagesPerList)
		}
		var l gen.LeaseList
		resp.decode(t, &l)
		if len(l.Items) != 0 {
			t.Fatalf("items %v", l.Items)
		}
		if l.Continue == nil {
			break
		}
		if requests > n {
			t.Fatal("pagination does not end")
		}
		query = "label=test%3Dnothing-matches&limit=1&continue=" + url.QueryEscape(*l.Continue)
	}
	if requests < 3 {
		t.Fatalf("%d requests for at least %d leases in pages of one, want the list split", requests, n)
	}
}

// TestRequestBodyLimit: bodies above 64 KiB are 413 payload-too-large before validation, with
// and without Content-Length; a body just below the limit reaches validation.
func TestRequestBodyLimit(t *testing.T) {
	h := newHarness(t)
	createTemplate(t, "tpl-body")
	huge := `{"template":"tpl-body","labels":{"a":"` + strings.Repeat("x", maxRequestBody) + `"}}`
	for _, chunked := range []bool{false, true} {
		opts := []reqOpt{withRawBody(huge)}
		if chunked {
			opts = append(opts, withChunked())
		}
		key := withKey(fmt.Sprintf("body-limit-%t", chunked))
		h.expect(h.do(http.MethodPost, "/v1/leases", nil, append(opts, key)...), http.StatusRequestEntityTooLarge, ptPayloadTooLarge.name)
		h.expect(h.do(http.MethodPost, "/v1/leases/lease-0000000000000000/renew", nil, opts...),
			http.StatusRequestEntityTooLarge, ptPayloadTooLarge.name)
		h.expect(h.do(http.MethodPost, "/v1/builds/cs2-1/promote", nil, opts...),
			http.StatusRequestEntityTooLarge, ptPayloadTooLarge.name)
	}
	// Below the limit: validation answers (the label value is too long for the schema).
	below := `{"template":"tpl-body","labels":{"a":"` + strings.Repeat("x", maxRequestBody-100) + `"}}`
	resp := h.do(http.MethodPost, "/v1/leases", nil, withKey("body-limit-below"), withRawBody(below), withChunked())
	if resp.code == http.StatusRequestEntityTooLarge {
		t.Fatalf("a body below the limit was rejected: %s", resp.body)
	}
}

// openStream opens GET /v1/events with tok and returns the response (status checked by the caller).
func openStream(t *testing.T, h *harness, ctx context.Context, tok string) *http.Response {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.http.URL+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// TestEventStreamEndsAtTokenExpiry: the stream closes when the token it was opened with expires.
func TestEventStreamEndsAtTokenExpiry(t *testing.T) {
	h := newHarness(t, func(s *Server) { s.KeepAlive = 100 * time.Millisecond })
	tok, err := issuer.Token(oidctest.TokenOptions{Scope: "spawnpoint:leases", TTL: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	resp := openStream(t, h, t.Context(), tok)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		close(done)
	}()
	select {
	case <-done:
		if d := time.Since(start); d < time.Second {
			t.Fatalf("stream ended after %s, before the token expired", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stream outlived its token")
	}
}

// TestEventStreamCap: beyond MaxStreams open streams the replica answers 503 with Retry-After;
// a closed stream frees its slot.
func TestEventStreamCap(t *testing.T) {
	h := newHarness(t, func(s *Server) { s.MaxStreams = 1; s.KeepAlive = 100 * time.Millisecond })
	tok, _ := issuer.Token(oidctest.TokenOptions{Scope: "spawnpoint:leases"})
	ctx1, cancel1 := context.WithCancel(t.Context())
	first := openStream(t, h, ctx1, tok)
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first stream: %d", first.StatusCode)
	}
	resp := h.do(http.MethodGet, "/v1/events", nil, withScopes("spawnpoint:leases"))
	h.expect(resp, http.StatusServiceUnavailable, "about:blank")
	if resp.header.Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
	cancel1()
	deadline := time.Now().Add(5 * time.Second)
	for h.server.Events.Streams() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the closed stream keeps its slot")
		}
		time.Sleep(20 * time.Millisecond)
	}
	second := openStream(t, h, t.Context(), tok)
	if second.StatusCode != http.StatusOK {
		t.Fatalf("stream after the first closed: %d", second.StatusCode)
	}
}
