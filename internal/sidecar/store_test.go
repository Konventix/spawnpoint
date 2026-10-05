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

package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
)

const storeTestPassword = "0123456789abcdef0123456789abcdef"

// fakeInternalAPI is the RCON password endpoint of the api role: it answers with the given statuses
// in turn (the last one repeats) and records the calls.
type fakeInternalAPI struct {
	t        *testing.T
	mu       sync.Mutex
	statuses []int
	calls    int
	auths    []string
	bodies   []map[string]string
	// rotate is rewritten with a new token after the first call, like the kubelet rotating it.
	rotate string
}

func (f *fakeInternalAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path != RCONPasswordPath || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
		http.NotFound(w, r)
		return
	}
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.t.Errorf("body: %v", err)
	}
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	f.bodies = append(f.bodies, body)
	status := f.statuses[min(f.calls, len(f.statuses)-1)]
	f.calls++
	if f.calls == 1 && f.rotate != "" {
		_ = os.WriteFile(f.rotate, []byte("sa-token-2"), 0o600)
	}
	switch status {
	case http.StatusOK:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"gameServer":"gs-1","secret":"gs-1-rcon"}`))
	case http.StatusConflict:
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"type":"https://spawnpoint.sxcs.de/problems/rcon-password-conflict","title":"x","status":409,"detail":"Secret gs-1-rcon holds another password"}`))
	case http.StatusServiceUnavailable:
		w.Header().Set("Content-Type", "application/problem+json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"type":"about:blank","title":"Service Unavailable","status":503}`))
	default:
		w.WriteHeader(status)
	}
}

func newStoreHarness(t *testing.T, statuses ...int) (*fakeInternalAPI, *HTTPStore, string) {
	t.Helper()
	api := &fakeInternalAPI{t: t, statuses: statuses}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("sa-token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return api, &HTTPStore{APIURL: srv.URL, TokenFile: tokenFile, MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond}, tokenFile
}

func logCtx(lines *[]string, mu *sync.Mutex) context.Context {
	log := funcr.New(func(prefix, args string) {
		mu.Lock()
		defer mu.Unlock()
		*lines = append(*lines, prefix+" "+args)
	}, funcr.Options{Verbosity: 1})
	return logr.NewContext(context.Background(), log)
}

func TestHTTPStoreRetriesUntilStored(t *testing.T) {
	// The api is not up yet (connection answered with 502 by a proxy, then 503), then it stores.
	api, store, tokenFile := newStoreHarness(t, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusOK)
	var lines []string
	var mu sync.Mutex
	ctx := logCtx(&lines, &mu)
	api.rotate = tokenFile
	if err := store.StorePassword(ctx, "gs-1", storeTestPassword); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.calls != 3 {
		t.Fatalf("%d calls, want 3", api.calls)
	}
	if api.auths[0] != "Bearer sa-token-1" || api.auths[2] != "Bearer sa-token-2" {
		t.Errorf("Authorization headers %v: the token is not read freshly", api.auths)
	}
	for _, b := range api.bodies {
		if b["gameServer"] != "gs-1" || b["password"] != storeTestPassword || len(b) != 2 {
			t.Errorf("body %v", b)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	text := strings.Join(lines, "\n")
	if strings.Contains(text, storeTestPassword) {
		t.Fatalf("the password was logged:\n%s", text)
	}
	if !strings.Contains(text, "Stored the RCON password") {
		t.Fatalf("no success line:\n%s", text)
	}
}

func TestHTTPStoreConflictIsFinal(t *testing.T) {
	api, store, _ := newStoreHarness(t, http.StatusConflict)
	err := store.StorePassword(context.Background(), "gs-1", storeTestPassword)
	if !errors.Is(err, ErrPasswordRejected) {
		t.Fatalf("StorePassword = %v, want ErrPasswordRejected", err)
	}
	if !strings.Contains(err.Error(), "rcon-password-conflict") || strings.Contains(err.Error(), storeTestPassword) {
		t.Fatalf("error %q", err)
	}
	if api.calls != 1 {
		t.Fatalf("%d calls, a conflict must not be retried", api.calls)
	}
}

func TestHTTPStoreStopsWithContext(t *testing.T) {
	_, store, _ := newStoreHarness(t, http.StatusServiceUnavailable)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := store.StorePassword(ctx, "gs-1", storeTestPassword); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StorePassword = %v, want the context's error", err)
	}
}

func TestHTTPStoreNeedsConfiguration(t *testing.T) {
	if err := (&HTTPStore{}).StorePassword(context.Background(), "gs-1", storeTestPassword); err == nil {
		t.Fatal("a store without URL and token file accepted the password")
	}
}
