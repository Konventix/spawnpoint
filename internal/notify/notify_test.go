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

package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

func TestEventIDMatchesContractExample(t *testing.T) {
	// The example of the contract (schema EventId) and spec §7.
	got := EventID("lease-d74377905d39a64b", "3f1c2a9e-7b4d-4e8a-9c61-2d5f0b8e4a17", "Ready")
	if got != "evt-4d626fb99c8e25d5" {
		t.Fatalf("EventID = %s, want evt-4d626fb99c8e25d5", got)
	}
}

func readyLease() *spawnpointv1alpha1.ServerLease {
	allocated := metav1.NewTime(time.Date(2026, 10, 4, 18, 0, 3, 0, time.UTC))
	return &spawnpointv1alpha1.ServerLease{
		ObjectMeta: metav1.ObjectMeta{Name: "lease-d74377905d39a64b", UID: types.UID("3f1c2a9e-7b4d-4e8a-9c61-2d5f0b8e4a17"),
			CreationTimestamp: metav1.NewTime(allocated.Add(-5 * time.Second))},
		Spec:   spawnpointv1alpha1.ServerLeaseSpec{Labels: map[string]spawnpointv1alpha1.LabelValue{"konventix.match-id": "4711"}},
		Status: spawnpointv1alpha1.ServerLeaseStatus{Phase: spawnpointv1alpha1.LeasePhaseReady, AllocatedAt: &allocated},
	}
}

func TestLeaseEventIsTheContractExample(t *testing.T) {
	ev, at, ok := LeaseEvent(readyLease())
	if !ok {
		t.Fatal("no event for Ready")
	}
	body, err := ev.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":"evt-4d626fb99c8e25d5","type":"lease.ready","occurredAt":"2026-10-04T18:00:03Z",` +
		`"lease":"lease-d74377905d39a64b","labels":{"konventix.match-id":"4711"}}`
	if string(body) != want {
		t.Fatalf("body\n got %s\nwant %s", body, want)
	}
	if !at.Equal(time.Date(2026, 10, 4, 18, 0, 3, 0, time.UTC)) {
		t.Fatalf("occurred = %v", at)
	}
}

func TestLeaseAndBuildEventPhases(t *testing.T) {
	finished := metav1.NewTime(time.Date(2026, 10, 4, 20, 0, 0, 0, time.UTC))
	for phase, want := range map[spawnpointv1alpha1.LeasePhase]EventType{
		spawnpointv1alpha1.LeasePhasePending: "", spawnpointv1alpha1.LeasePhaseAllocating: "",
		spawnpointv1alpha1.LeasePhaseReady: LeaseReady, spawnpointv1alpha1.LeasePhaseFailed: LeaseFailed,
		spawnpointv1alpha1.LeasePhaseExpired: LeaseExpired, spawnpointv1alpha1.LeasePhaseReleased: LeaseReleased,
	} {
		l := readyLease()
		l.Status.Phase = phase
		l.Status.FinishedAt = &finished
		ev, at, ok := LeaseEvent(l)
		if ok != (want != "") || ev.Type != want {
			t.Errorf("phase %s: event %q ok=%v, want %q", phase, ev.Type, ok, want)
		}
		if ok && phase != spawnpointv1alpha1.LeasePhaseReady && (!at.Equal(finished.Time) || ev.OccurredAt != "2026-10-04T20:00:00Z") {
			t.Errorf("phase %s: occurredAt %s, want finishedAt", phase, ev.OccurredAt)
		}
	}
	for phase, want := range map[spawnpointv1alpha1.GameBuildPhase]EventType{
		spawnpointv1alpha1.GameBuildPhaseVerifying: "", spawnpointv1alpha1.GameBuildPhaseVerified: BuildVerified,
		spawnpointv1alpha1.GameBuildPhaseFailed: BuildFailed,
	} {
		b := &spawnpointv1alpha1.GameBuild{ObjectMeta: metav1.ObjectMeta{Name: "cs2-1", UID: "u"},
			Status: spawnpointv1alpha1.GameBuildStatus{Phase: phase, FinishedAt: &finished}}
		ev, _, ok := BuildEvent(b)
		if ok != (want != "") || ev.Type != want {
			t.Errorf("build phase %s: event %q, want %q", phase, ev.Type, want)
		}
		if ok && (ev.Build != "cs2-1" || ev.Lease != "" || ev.Labels != nil || ev.ID != EventID("cs2-1", "u", string(phase))) {
			t.Errorf("build event %+v", ev)
		}
	}
}

// receiver is a webhook endpoint that checks the signature like Konventix must.
type receiver struct {
	t      *testing.T
	secret []byte
	mu     sync.Mutex
	status int
	delay  time.Duration
	bodies [][]byte
	ids    []string
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	mac := hmac.New(sha256.New, r.secret)
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := req.Header.Get(HeaderSignature); got != want {
		r.t.Errorf("signature %q, want %q", got, want)
	}
	if req.Header.Get("Content-Type") != "application/json" || req.Method != http.MethodPost {
		r.t.Errorf("request %s %s", req.Method, req.Header.Get("Content-Type"))
	}
	r.mu.Lock()
	r.bodies = append(r.bodies, body)
	r.ids = append(r.ids, req.Header.Get(HeaderEventID))
	status, delay := r.status, r.delay
	r.mu.Unlock()
	time.Sleep(delay)
	w.WriteHeader(status)
}

func newReceiver(t *testing.T, status int) (*receiver, *httptest.Server) {
	r := &receiver{t: t, secret: []byte("s3cret"), status: status}
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return r, srv
}

func TestSendSignsAndAcknowledges(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusAccepted, http.StatusNoContent} {
		r, srv := newReceiver(t, status)
		n, err := New(Config{URL: srv.URL, Secret: r.secret})
		if err != nil {
			t.Fatal(err)
		}
		ev, _, _ := LeaseEvent(readyLease())
		if err := n.Send(context.Background(), ev); err != nil {
			t.Fatalf("status %d: %v", status, err)
		}
		if len(r.ids) != 1 || r.ids[0] != ev.ID {
			t.Fatalf("event id header %v", r.ids)
		}
		if !Verify(r.secret, r.bodies[0], Sign(r.secret, r.bodies[0])) || Verify([]byte("other"), r.bodies[0], Sign(r.secret, r.bodies[0])) {
			t.Fatal("Verify does not match Sign")
		}
	}
}

func TestDeliverRetriesIdenticalBytesOnFailure(t *testing.T) {
	r, srv := newReceiver(t, http.StatusServiceUnavailable)
	n, _ := New(Config{URL: srv.URL, Secret: r.secret, GiveUp: time.Hour})
	ev, occurred, _ := LeaseEvent(readyLease())
	before := testutil.ToFloat64(webhookFailures.WithLabelValues(KindLease, "retry"))

	out := n.Deliver(context.Background(), KindLease, ev, occurred, occurred.Add(3*time.Second))
	if out.Done || out.Err == nil || !strings.Contains(out.Err.Error(), "503") {
		t.Fatalf("5xx: %+v", out)
	}
	if out.RetryAfter != 3*time.Second {
		t.Fatalf("retry after %s, want 3s (time since the transition)", out.RetryAfter)
	}
	// Second attempt later: wait doubles, body is byte-identical.
	out = n.Deliver(context.Background(), KindLease, ev, occurred, occurred.Add(6*time.Second))
	if out.RetryAfter != 6*time.Second {
		t.Fatalf("retry after %s, want 6s", out.RetryAfter)
	}
	if string(r.bodies[0]) != string(r.bodies[1]) || r.ids[0] != r.ids[1] {
		t.Fatal("retries differ")
	}
	if got := testutil.ToFloat64(webhookFailures.WithLabelValues(KindLease, "retry")) - before; got != 2 {
		t.Fatalf("failure metric grew by %v, want 2", got)
	}

	// Close to the give-up time the wait is capped at it; after it the event is given up.
	out = n.Deliver(context.Background(), KindLease, ev, occurred, occurred.Add(time.Hour-10*time.Second))
	if out.Done || out.RetryAfter != 10*time.Second {
		t.Fatalf("near give-up: %+v", out)
	}
	gaveUp := testutil.ToFloat64(webhookFailures.WithLabelValues(KindLease, "gave_up"))
	out = n.Deliver(context.Background(), KindLease, ev, occurred, occurred.Add(time.Hour))
	if !out.Done || !out.GaveUp || out.Err == nil {
		t.Fatalf("after give-up: %+v", out)
	}
	if testutil.ToFloat64(webhookFailures.WithLabelValues(KindLease, "gave_up"))-gaveUp != 1 {
		t.Fatal("gave_up metric not counted")
	}

	// The receiver recovers: acknowledged.
	r.mu.Lock()
	r.status = http.StatusOK
	r.mu.Unlock()
	if out := n.Deliver(context.Background(), KindLease, ev, occurred, occurred.Add(time.Minute)); !out.Done || out.GaveUp {
		t.Fatalf("ack: %+v", out)
	}
	// Even past the give-up time a successful attempt counts as delivered.
	if out := n.Deliver(context.Background(), KindLease, ev, occurred, occurred.Add(2*time.Hour)); !out.Done || out.GaveUp {
		t.Fatalf("late ack: %+v", out)
	}
}

func TestDeliverTimeout(t *testing.T) {
	r, srv := newReceiver(t, http.StatusOK)
	r.delay = 500 * time.Millisecond
	n, _ := New(Config{URL: srv.URL, Secret: r.secret, Timeout: 50 * time.Millisecond})
	ev, occurred, _ := LeaseEvent(readyLease())
	start := time.Now()
	out := n.Deliver(context.Background(), KindLease, ev, occurred, occurred)
	if out.Done || out.Err == nil {
		t.Fatalf("timeout not a failure: %+v", out)
	}
	if time.Since(start) > 400*time.Millisecond {
		t.Fatal("attempt did not time out")
	}
	if out.RetryAfter != time.Second {
		t.Fatalf("first retry after %s, want 1s", out.RetryAfter)
	}
}

func TestDeliverConnectionError(t *testing.T) {
	_, srv := newReceiver(t, http.StatusOK)
	url := srv.URL
	srv.Close()
	n, _ := New(Config{URL: url, Secret: []byte("x")})
	ev, occurred, _ := LeaseEvent(readyLease())
	if out := n.Deliver(context.Background(), KindLease, ev, occurred, occurred); out.Done || out.Err == nil {
		t.Fatalf("connection error not a failure: %+v", out)
	}
}

func TestRetryAfterBounds(t *testing.T) {
	for since, want := range map[time.Duration]time.Duration{
		0: time.Second, 500 * time.Millisecond: time.Second, 4 * time.Second: 4 * time.Second,
		time.Hour: 5 * time.Minute,
	} {
		if got := RetryAfter(since); got != want {
			t.Errorf("RetryAfter(%s) = %s, want %s", since, got, want)
		}
	}
}

func TestNewAndSecret(t *testing.T) {
	if n, err := New(Config{}); n != nil || err != nil || n.Enabled() {
		t.Fatalf("empty URL must disable webhooks: %v %v", n, err)
	}
	if _, err := New(Config{URL: "konventix/webhook", Secret: []byte("x")}); err == nil {
		t.Fatal("relative URL accepted")
	}
	if _, err := New(Config{URL: "http://konventix/webhook"}); err == nil {
		t.Fatal("empty secret accepted")
	}
	file := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(file, []byte("  from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadSecret(file); err != nil || string(s) != "from-file" {
		t.Fatalf("LoadSecret(file) = %q, %v", s, err)
	}
	t.Setenv(SecretEnv, "from-env")
	if s, err := LoadSecret(""); err != nil || string(s) != "from-env" {
		t.Fatalf("LoadSecret(env) = %q, %v", s, err)
	}
	if _, err := LoadSecret(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
}
