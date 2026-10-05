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

package tokenclaim

import (
	"context"
	"encoding/json"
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

func TestRunRetriesAndWritesToken(t *testing.T) {
	dir := t.TempDir()
	saFile := filepath.Join(dir, "sa")
	tokenFile := filepath.Join(dir, "srcds_token")
	if err := os.WriteFile(saFile, []byte("sa-token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls int
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		auths = append(auths, r.Header.Get("Authorization"))
		if r.URL.Path != ClaimPath || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["gameServer"] != "gs-1" {
			t.Errorf("body %v", body)
		}
		switch calls {
		case 1:
			w.Header().Set("Content-Type", "application/problem+json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"type":"https://spawnpoint.sxcs.de/problems/token-pool-exhausted","title":"x","status":503}`))
			// The kubelet rotates the token between attempts.
			_ = os.WriteFile(saFile, []byte("sa-token-2"), 0o600)
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"gameServer":"gs-1","account":"gslt-730-0001","appId":730,"token":"SECRETGSLT"}`))
		}
	}))
	defer srv.Close()

	var logs strings.Builder
	log := funcr.New(func(prefix, args string) { logs.WriteString(prefix + args + "\n") }, funcr.Options{})
	ctx, cancel := context.WithTimeout(logr.NewContext(context.Background(), log), 20*time.Second)
	defer cancel()
	err := Run(ctx, Options{APIURL: srv.URL, ServiceAccountTokenFile: saFile, GameServer: "gs-1", TokenFile: tokenFile,
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(tokenFile)
	if err != nil || string(got) != "SECRETGSLT" {
		t.Fatalf("token file %q, %v", got, err)
	}
	if fi, _ := os.Stat(tokenFile); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if calls != 3 || auths[0] != "Bearer sa-token-1" || auths[2] != "Bearer sa-token-2" {
		t.Fatalf("calls %d, auth %v", calls, auths)
	}
	if strings.Contains(logs.String(), "SECRETGSLT") || strings.Contains(logs.String(), "sa-token") {
		t.Fatalf("a secret was logged: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "token-pool-exhausted") {
		t.Fatalf("the problem type is not logged: %s", logs.String())
	}

	// A restarted init phase keeps the file without calling again.
	if err := Run(ctx, Options{APIURL: srv.URL, ServiceAccountTokenFile: saFile, GameServer: "gs-1", TokenFile: tokenFile}); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("called again with an existing token file (%d calls)", calls)
	}
}

func TestRunStopsWithContext(t *testing.T) {
	dir := t.TempDir()
	saFile := filepath.Join(dir, "sa")
	_ = os.WriteFile(saFile, []byte("x"), 0o600)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := Run(ctx, Options{APIURL: srv.URL, ServiceAccountTokenFile: saFile, GameServer: "gs", TokenFile: filepath.Join(dir, "t"),
		MinBackoff: 10 * time.Millisecond})
	if err == nil {
		t.Fatal("Run ended without a token")
	}
	if _, err := os.Stat(filepath.Join(dir, "t")); !os.IsNotExist(err) {
		t.Fatal("a token file was written")
	}
}

func TestRunValidatesOptions(t *testing.T) {
	if err := Run(context.Background(), Options{}); err == nil {
		t.Fatal("empty options accepted")
	}
}
