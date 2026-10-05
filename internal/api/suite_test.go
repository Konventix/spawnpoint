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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/auth"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/oidctest"
)

const (
	testNamespace = "cs2"
	allScopes     = "spawnpoint:leases spawnpoint:credentials spawnpoint:builds"
)

var (
	testScheme = runtime.NewScheme()
	restCfg    *rest.Config
	k8s        client.Client
	issuer     *oidctest.Issuer
	verifier   *auth.Verifier
	contract   *openapi3.T
	router     routers.Router

	// seenProblems collects the problem types answered in the tests; TestMain checks that every
	// problem type of the contract was exercised.
	seenMu       sync.Mutex
	seenProblems = map[string]bool{}
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, spawnpointv1alpha1.AddToScheme, agonesv1.AddToScheme, snapshotv1.AddToScheme} {
		if err := add(testScheme); err != nil {
			panic(err)
		}
	}
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd", "bases"),
			// GameServers for the token claim; Agones CRDs from agones.dev/agones v1.61.0.
			filepath.Join("..", "..", "config", "crd", "external", "agones"),
			// VolumeSnapshots for promote (the build's snapshot must be ready).
			filepath.Join("..", "..", "config", "crd", "external", "external-snapshotter"),
		},
		ErrorIfCRDPathMissing: true,
	}
	if dir := envtestBinaryDir(); dir != "" && os.Getenv("KUBEBUILDER_ASSETS") == "" {
		env.BinaryAssetsDirectory = dir
	}
	var err error
	if restCfg, err = env.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "envtest:", err)
		return 1
	}
	defer func() { _ = env.Stop() }()
	if k8s, err = client.New(restCfg, client.Options{Scheme: testScheme}); err != nil {
		panic(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}); err != nil {
		panic(err)
	}
	if issuer, err = oidctest.Start(); err != nil {
		panic(err)
	}
	defer issuer.Close()
	if verifier, err = auth.New(auth.Config{IssuerURL: issuer.URL, Audience: oidctest.DefaultAudience}); err != nil {
		panic(err)
	}
	go func() { _ = verifier.Start(ctx) }()
	for !verifier.Ready() {
		time.Sleep(10 * time.Millisecond)
	}
	if contract, err = LoadContract(); err != nil {
		panic(err)
	}
	if router, err = legacy.NewRouter(contract); err != nil {
		panic(err)
	}

	code := m.Run()
	if code == 0 && os.Getenv("SPAWNPOINT_SKIP_PROBLEM_COVERAGE") == "" && !testing.Short() {
		var missing []string
		for _, pt := range allProblemTypes() {
			if !seenProblems[ProblemTypeBase+pt.name] {
				missing = append(missing, pt.name)
			}
		}
		if len(missing) > 0 {
			fmt.Fprintln(os.Stderr, "problem types of the contract not exercised by any test:", missing)
			code = 1
		}
	}
	return code
}

func envtestBinaryDir() string {
	base := filepath.Join("..", "..", "bin", "k8s")
	entries, err := os.ReadDir(base)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "1.35") {
			return filepath.Join(base, e.Name())
		}
	}
	return ""
}

func allProblemTypes() []problemType {
	return []problemType{
		ptIdempotencyKeyMissing, ptInvalidLabelSelector, ptInvalidContinue, ptInsufficientScope, ptLeaseReleasing,
		ptLeaseNotReady, ptLeaseTerminal, ptBuildNotVerified, ptTemplateNotManual, ptContinueExpired,
		ptIdempotencyKeyMismatch, ptUnknownTemplate, ptTTLExceedsMax, ptTTLDecrease, ptReservedLabel,
		ptPlacementUnsupported, ptGameMismatch, ptValidation, ptPayloadTooLarge,
	}
}

// logBuffer collects log lines (request log and audit log) for assertions.
type logBuffer struct {
	mu    sync.Mutex
	lines []string
}

func (b *logBuffer) logger(name string) logr.Logger {
	return funcr.New(func(prefix, args string) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.lines = append(b.lines, name+" "+prefix+" "+args)
	}, funcr.Options{Verbosity: 1})
}

func (b *logBuffer) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.lines, "\n")
}

// harness is one API server over envtest.
type harness struct {
	t      *testing.T
	server *Server
	http   *httptest.Server
	logs   *logBuffer
}

func newHarness(t *testing.T, opts ...func(*Server)) *harness {
	t.Helper()
	logs := &logBuffer{}
	s := &Server{
		Client:      k8s,
		APIReader:   k8s,
		Namespace:   testNamespace,
		Verifier:    verifier,
		Events:      NewHub(),
		CacheSynced: func() bool { return true },
		Log:         logs.logger("api"),
		Audit:       logs.logger("audit"),
	}
	for _, o := range opts {
		o(s)
	}
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return &harness{t: t, server: s, http: ts, logs: logs}
}

type request struct {
	method, path string
	body         any
	rawBody      *string
	chunked      bool
	headers      map[string]string
	scopes       string
	noToken      bool
	token        string
}

type reqOpt func(*request)

func withScopes(s string) reqOpt { return func(r *request) { r.scopes = s } }
func withoutToken() reqOpt       { return func(r *request) { r.noToken = true } }
func withToken(tok string) reqOpt {
	return func(r *request) { r.token = tok }
}
func withHeader(k, v string) reqOpt {
	return func(r *request) {
		if r.headers == nil {
			r.headers = map[string]string{}
		}
		r.headers[k] = v
	}
}
func withRawBody(s string) reqOpt { return func(r *request) { r.rawBody = &s } }

// withChunked sends the body without Content-Length (chunked).
func withChunked() reqOpt       { return func(r *request) { r.chunked = true } }
func withKey(key string) reqOpt { return withHeader("Idempotency-Key", key) }

type response struct {
	code    int
	header  http.Header
	body    []byte
	problem *gen.Problem
}

func (r *response) decode(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decoding %s: %v", r.body, err)
	}
}

func (r *response) problemType() string {
	if r.problem == nil {
		return ""
	}
	return strings.TrimPrefix(r.problem.Type, ProblemTypeBase)
}

// do sends a request and validates the response against the contract (status documented for the
// operation, headers, body schema).
func (h *harness) do(method, path string, body any, opts ...reqOpt) *response {
	h.t.Helper()
	r := &request{method: method, path: path, body: body, scopes: allScopes}
	for _, o := range opts {
		o(r)
	}
	var reader io.Reader
	switch {
	case r.rawBody != nil:
		reader = strings.NewReader(*r.rawBody)
	case body != nil:
		data, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	if r.chunked && reader != nil {
		reader = io.MultiReader(reader) // hides the length from http.NewRequest
	}
	req, err := http.NewRequest(method, h.http.URL+path, reader)
	if err != nil {
		h.t.Fatal(err)
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if !r.noToken {
		tok := r.token
		if tok == "" {
			if tok, err = issuer.Token(oidctest.TokenOptions{Subject: "test", ClientID: "test-client", Scope: r.scopes}); err != nil {
				h.t.Fatal(err)
			}
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for k, v := range r.headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	out := &response{code: resp.StatusCode, header: resp.Header, body: data}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/problem+json") {
		out.problem = &gen.Problem{}
		out.decode(h.t, out.problem)
		seenMu.Lock()
		seenProblems[out.problem.Type] = true
		seenMu.Unlock()
		if int(out.problem.Status) != resp.StatusCode {
			h.t.Errorf("problem status %d, HTTP status %d", out.problem.Status, resp.StatusCode)
		}
	}
	h.validate(req, out)
	return out
}

// validate checks a response against the contract. Requests outside the contract (404/405 of the
// router) have no operation to check against.
func (h *harness) validate(req *http.Request, resp *response) {
	h.t.Helper()
	route, params, err := router.FindRoute(req)
	if err != nil {
		return
	}
	input := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{Request: req, PathParams: params, Route: route},
		Status:                 resp.code,
		Header:                 resp.header,
		Options: &openapi3filter.Options{IncludeResponseStatus: true, MultiError: true,
			// The SSE stream has no JSON body to check; TestEventStream checks its frames.
			ExcludeResponseBody: resp.header.Get("Content-Type") == "text/event-stream"},
	}
	input.SetBodyBytes(resp.body)
	if err := openapi3filter.ValidateResponse(context.Background(), input); err != nil {
		h.t.Errorf("%s %s: response %d violates the contract: %v\nbody: %s", req.Method, req.URL.Path, resp.code, err, resp.body)
	}
}

func (h *harness) expect(resp *response, code int, problemType string) {
	h.t.Helper()
	if resp.code != code {
		h.t.Fatalf("status %d, want %d; body %s", resp.code, code, resp.body)
	}
	if got := resp.problemType(); got != problemType && (problemType != "about:blank" || resp.problem == nil || resp.problem.Type != "about:blank") {
		h.t.Fatalf("problem type %q, want %q; body %s", got, problemType, resp.body)
	}
}

// Fixtures.

func ctx() context.Context { return context.Background() }

type templateOpt func(*spawnpointv1alpha1.ServerTemplate)

func manual(promoted string) templateOpt {
	return func(t *spawnpointv1alpha1.ServerTemplate) {
		t.Spec.BuildPolicy = spawnpointv1alpha1.BuildPolicyManual
		t.Spec.PromotedBuild = promoted
	}
}

func createTemplate(t *testing.T, name string, opts ...templateOpt) *spawnpointv1alpha1.ServerTemplate {
	t.Helper()
	tpl := &spawnpointv1alpha1.ServerTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: spawnpointv1alpha1.ServerTemplateSpec{
			Game:              spawnpointv1alpha1.GameCS2,
			DefaultTTLSeconds: new(int32(3600)),
			MaxTTLSeconds:     new(int32(7200)),
			Resources:         spawnpointv1alpha1.ServerResources{CPU: mustQuantity("1"), Memory: mustQuantity("1Gi")},
		},
	}
	for _, o := range opts {
		o(tpl)
	}
	if err := k8s.Create(ctx(), tpl); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), tpl) })
	return tpl
}

func setTemplateStatus(t *testing.T, tpl *spawnpointv1alpha1.ServerTemplate, active string, ready, allocated int32) {
	t.Helper()
	tpl.Status.ActiveBuild = active
	tpl.Status.ReadyReplicas = ready
	tpl.Status.AllocatedReplicas = allocated
	if err := k8s.Status().Update(ctx(), tpl); err != nil {
		t.Fatal(err)
	}
}

func createBuild(t *testing.T, buildID string, phase spawnpointv1alpha1.GameBuildPhase, started *time.Time) {
	t.Helper()
	gb := &spawnpointv1alpha1.GameBuild{
		ObjectMeta: metav1.ObjectMeta{Name: spawnpointv1alpha1.GameBuildName(spawnpointv1alpha1.GameCS2, buildID), Namespace: testNamespace},
		Spec:       spawnpointv1alpha1.GameBuildSpec{Game: spawnpointv1alpha1.GameCS2, SteamAppID: 730, BuildID: buildID},
	}
	if err := k8s.Create(ctx(), gb); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), gb) })
	if phase != "" {
		gb.Status.Phase = phase
		if started != nil {
			gb.Status.StartedAt = &metav1.Time{Time: *started}
		}
		if phase == spawnpointv1alpha1.GameBuildPhaseVerified || phase == spawnpointv1alpha1.GameBuildPhaseFailed {
			gb.Status.FinishedAt = &metav1.Time{Time: time.Now().Truncate(time.Second)}
		}
		if phase == spawnpointv1alpha1.GameBuildPhaseVerified {
			gb.Status.ReportedVersion = "1.0.0." + buildID
		}
		if err := k8s.Status().Update(ctx(), gb); err != nil {
			t.Fatal(err)
		}
	}
}

// createSnapshot creates the VolumeSnapshot name (of a build) with status.readyToUse ready.
func createSnapshot(t *testing.T, name string, ready bool) *snapshotv1.VolumeSnapshot {
	t.Helper()
	pvc := "golden"
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec:       snapshotv1.VolumeSnapshotSpec{Source: snapshotv1.VolumeSnapshotSource{PersistentVolumeClaimName: &pvc}},
	}
	if err := k8s.Create(ctx(), snap); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(ctx(), snap) })
	snap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: &ready}
	if err := k8s.Status().Update(ctx(), snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

func getLease(t *testing.T, name string) *spawnpointv1alpha1.ServerLease {
	t.Helper()
	l := &spawnpointv1alpha1.ServerLease{}
	if err := k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: name}, l); err != nil {
		t.Fatal(err)
	}
	return l
}

// deleteLeaseNow removes a lease including foreign finalizers (there is no controller in these
// tests).
func deleteLeaseNow(name string) {
	l := &spawnpointv1alpha1.ServerLease{}
	if err := k8s.Get(ctx(), client.ObjectKey{Namespace: testNamespace, Name: name}, l); err != nil {
		return
	}
	if len(l.Finalizers) > 0 {
		l.Finalizers = nil
		_ = k8s.Update(ctx(), l)
	}
	_ = k8s.Delete(ctx(), l)
}

func setLeaseStatus(t *testing.T, name string, mutate func(*spawnpointv1alpha1.ServerLeaseStatus)) *spawnpointv1alpha1.ServerLease {
	t.Helper()
	l := getLease(t, name)
	mutate(&l.Status)
	if err := k8s.Status().Update(ctx(), l); err != nil {
		t.Fatal(err)
	}
	return l
}

func containsAll(s string, parts ...string) bool {
	return !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(s, p) })
}
