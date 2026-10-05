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

package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/oidctest"
)

// clock is a settable time source.
type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

func setup(t *testing.T) (*oidctest.Issuer, *Verifier, *clock) {
	t.Helper()
	iss, err := oidctest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(iss.Close)
	c := &clock{now: time.Now()}
	v, err := New(Config{IssuerURL: iss.URL, Audience: oidctest.DefaultAudience, Now: c.Now, MinRefetchInterval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if v.Ready() {
		t.Fatal("ready before the keys are loaded")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = v.Start(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for !v.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("keys not loaded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return iss, v, c
}

func token(t *testing.T, iss *oidctest.Issuer, o oidctest.TokenOptions) string {
	t.Helper()
	tok, err := iss.Token(o)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestVerifyValidToken(t *testing.T) {
	iss, v, _ := setup(t)
	p, err := v.Verify(context.Background(), token(t, iss, oidctest.TokenOptions{
		Subject: "konventix", Scope: "spawnpoint:leases spawnpoint:credentials", ClientID: "konventix-client"}))
	if err != nil {
		t.Fatal(err)
	}
	if !p.HasScope("spawnpoint:leases") || !p.HasScope("spawnpoint:credentials") || p.HasScope("spawnpoint:builds") {
		t.Fatalf("scopes wrong: %+v", p)
	}
	if p.ClientID != "konventix-client" || p.Subject != "konventix" {
		t.Fatalf("principal %+v", p)
	}
	// Without client_id the subject identifies the client.
	p, err = v.Verify(context.Background(), token(t, iss, oidctest.TokenOptions{Subject: "ops"}))
	if err != nil || p.ClientID != "ops" || p.HasScope("spawnpoint:leases") {
		t.Fatalf("principal %+v, %v", p, err)
	}
	// Audience as one of several values.
	if _, err := v.Verify(context.Background(), token(t, iss, oidctest.TokenOptions{
		Audience: []string{"other", oidctest.DefaultAudience}})); err != nil {
		t.Fatalf("audience list: %v", err)
	}
}

func TestVerifyRejects(t *testing.T) {
	iss, v, c := setup(t)
	now := c.now
	cases := map[string]oidctest.TokenOptions{
		"expired":              {IssuedAt: now.Add(-2 * time.Hour), TTL: time.Hour},
		"not yet valid":        {NotBefore: now.Add(5 * time.Minute)},
		"issued in the future": {IssuedAt: now.Add(10 * time.Minute)},
		"wrong issuer":         {Issuer: "https://evil.example/"},
		"wrong audience":       {Audience: []string{"someone-else"}},
		"no expiry":            {NoExpiry: true},
	}
	for name, o := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := v.Verify(context.Background(), token(t, iss, o))
			if !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("accepted (err %v)", err)
			}
		})
	}
	t.Run("leeway", func(t *testing.T) {
		// Expired 10s ago and not before 10s from now are within the 30s leeway.
		o := oidctest.TokenOptions{IssuedAt: now.Add(-time.Hour - 10*time.Second), TTL: time.Hour}
		if _, err := v.Verify(context.Background(), token(t, iss, o)); err != nil {
			t.Fatalf("exp within leeway rejected: %v", err)
		}
		o = oidctest.TokenOptions{NotBefore: now.Add(10 * time.Second)}
		if _, err := v.Verify(context.Background(), token(t, iss, o)); err != nil {
			t.Fatalf("nbf within leeway rejected: %v", err)
		}
	})
	t.Run("garbage", func(t *testing.T) {
		for _, raw := range []string{"", "abc", "a.b.c"} {
			if _, err := v.Verify(context.Background(), raw); !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("%q accepted", raw)
			}
		}
	})
	t.Run("HS256 with the public key as secret", func(t *testing.T) {
		raw, err := oidctest.Sign([]byte("0123456789abcdef0123456789abcdef"), jose.HS256, "key-1", iss.Claims(oidctest.TokenOptions{}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Verify(context.Background(), raw); !errors.Is(err, ErrInvalidToken) {
			t.Fatal("HS256 accepted")
		}
	})
	t.Run("alg none", func(t *testing.T) {
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"key-1"}`))
		claims, _ := json.Marshal(iss.Claims(oidctest.TokenOptions{}))
		raw := header + "." + base64.RawURLEncoding.EncodeToString(claims) + "."
		if _, err := v.Verify(context.Background(), raw); !errors.Is(err, ErrInvalidToken) {
			t.Fatal("alg none accepted")
		}
	})
	t.Run("signed by a foreign key with a known kid", func(t *testing.T) {
		raw, err := iss.SignWithNewKey(jose.RS256, "key-1", oidctest.TokenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Verify(context.Background(), raw); !errors.Is(err, ErrInvalidToken) {
			t.Fatal("foreign signature accepted")
		}
	})
	t.Run("tampered payload", func(t *testing.T) {
		parts := strings.Split(token(t, iss, oidctest.TokenOptions{Scope: "spawnpoint:leases"}), ".")
		claims := iss.Claims(oidctest.TokenOptions{Scope: "spawnpoint:leases spawnpoint:builds"})
		data, _ := json.Marshal(claims)
		parts[1] = base64.RawURLEncoding.EncodeToString(data)
		if _, err := v.Verify(context.Background(), strings.Join(parts, ".")); !errors.Is(err, ErrInvalidToken) {
			t.Fatal("tampered token accepted")
		}
	})
}

func TestUnknownKidRefetchIsRateLimited(t *testing.T) {
	iss, v, c := setup(t)
	fetches := iss.JWKSFetches()
	// The issuer rotates to an ES256 key: its first token triggers one refetch.
	if _, err := iss.Rotate(jose.ES256); err != nil {
		t.Fatal(err)
	}
	c.now = c.now.Add(2 * time.Minute)
	if _, err := v.Verify(context.Background(), token(t, iss, oidctest.TokenOptions{IssuedAt: c.now})); err != nil {
		t.Fatalf("token with the rotated ES256 key: %v", err)
	}
	if got := iss.JWKSFetches() - fetches; got != 1 {
		t.Fatalf("JWKS fetched %d times, want 1", got)
	}
	// Unknown kids right after: no further fetch within MinRefetchInterval.
	for range 5 {
		raw, _ := iss.SignWithNewKey(jose.RS256, "random-kid", oidctest.TokenOptions{IssuedAt: c.now})
		if _, err := v.Verify(context.Background(), raw); !errors.Is(err, ErrInvalidToken) {
			t.Fatal("unknown key accepted")
		}
	}
	if got := iss.JWKSFetches() - fetches; got != 1 {
		t.Fatalf("JWKS fetched %d times after unknown kids, want 1", got)
	}
	// After the interval an unknown kid may fetch again.
	c.now = c.now.Add(2 * time.Minute)
	raw, _ := iss.SignWithNewKey(jose.RS256, "random-kid", oidctest.TokenOptions{IssuedAt: c.now})
	_, _ = v.Verify(context.Background(), raw)
	if got := iss.JWKSFetches() - fetches; got != 2 {
		t.Fatalf("JWKS fetched %d times, want 2", got)
	}
}

// TestUnknownKidRefetchIsRateLimitedWhileTheIssuerFails: with the JWKS endpoint answering 503,
// tokens with random kids cause at most one JWKS request per MinRefetchInterval (failed attempts
// count), and concurrent callers do not queue behind the failing fetch.
func TestUnknownKidRefetchIsRateLimitedWhileTheIssuerFails(t *testing.T) {
	iss, err := oidctest.New()
	if err != nil {
		t.Fatal(err)
	}
	var failing atomic.Bool
	var jwksRequests atomic.Int64
	h := iss.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/jwks" {
			jwksRequests.Add(1)
			if failing.Load() {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	iss.URL = srv.URL
	c := &clock{now: time.Now()}
	v, _ := New(Config{IssuerURL: srv.URL, Audience: oidctest.DefaultAudience, Now: c.Now})
	if err := v.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	failing.Store(true)
	c.now = c.now.Add(time.Minute)
	start := jwksRequests.Load()
	verifyRandom := func() {
		raw, err := iss.SignWithNewKey(jose.RS256, rand.Text(), oidctest.TokenOptions{IssuedAt: c.now})
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := v.Verify(context.Background(), raw); !errors.Is(err, ErrInvalidToken) {
			t.Error("unknown key accepted")
		}
	}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(verifyRandom)
	}
	wg.Wait()
	if got := jwksRequests.Load() - start; got != 1 {
		t.Fatalf("JWKS requested %d times for 50 unknown kids while failing, want 1", got)
	}
	// Still within the window: no further attempt.
	c.now = c.now.Add(DefaultMinRefetchInterval / 2)
	for range 10 {
		verifyRandom()
	}
	if got := jwksRequests.Load() - start; got != 1 {
		t.Fatalf("JWKS requested %d times within the window, want 1", got)
	}
	// After the window one more attempt.
	c.now = c.now.Add(DefaultMinRefetchInterval)
	for range 10 {
		verifyRandom()
	}
	if got := jwksRequests.Load() - start; got != 2 {
		t.Fatalf("JWKS requested %d times after the window, want 2", got)
	}
}

// TestUnknownKidIsNegativelyCached: a kid still unknown after a refetch does not trigger another
// one for UnknownKidTTL, even after MinRefetchInterval.
func TestUnknownKidIsNegativelyCached(t *testing.T) {
	iss, v, c := setup(t)
	v.cfg.MinRefetchInterval = time.Second
	c.now = c.now.Add(time.Minute)
	fetches := iss.JWKSFetches()
	raw, _ := iss.SignWithNewKey(jose.RS256, "gone-kid", oidctest.TokenOptions{IssuedAt: c.now})
	_, _ = v.Verify(context.Background(), raw)
	c.now = c.now.Add(5 * time.Second)
	_, _ = v.Verify(context.Background(), raw)
	if got := iss.JWKSFetches() - fetches; got != 1 {
		t.Fatalf("JWKS fetched %d times, want 1", got)
	}
	c.now = c.now.Add(UnknownKidTTL)
	_, _ = v.Verify(context.Background(), raw)
	if got := iss.JWKSFetches() - fetches; got != 2 {
		t.Fatalf("JWKS fetched %d times after the TTL, want 2", got)
	}
}

func TestDiscoveryMustNameTheIssuer(t *testing.T) {
	iss, err := oidctest.New()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(iss.Handler())
	defer srv.Close()
	iss.URL = "https://someone-else.example"
	v, _ := New(Config{IssuerURL: srv.URL, Audience: "a"})
	if err := v.refresh(context.Background()); err == nil || !strings.Contains(err.Error(), "names issuer") {
		t.Fatalf("issuer mismatch not detected: %v", err)
	}
	if v.Ready() {
		t.Fatal("ready without keys")
	}
	if _, err := v.Verify(context.Background(), "x.y.z"); !errors.Is(err, ErrInvalidToken) {
		t.Fatal("verify without keys")
	}
}

func TestStartRetriesUntilTheIssuerAnswers(t *testing.T) {
	iss, err := oidctest.New()
	if err != nil {
		t.Fatal(err)
	}
	up := make(chan struct{})
	h := iss.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-up:
			h.ServeHTTP(w, r)
		default:
			http.Error(w, "down", http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	iss.URL = srv.URL
	v, _ := New(Config{IssuerURL: srv.URL, Audience: "a"})
	ctx := t.Context()
	go func() { _ = v.Start(ctx) }()
	time.Sleep(100 * time.Millisecond)
	if v.Ready() {
		t.Fatal("ready while the issuer is down")
	}
	close(up)
	deadline := time.Now().Add(5 * time.Second)
	for !v.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("not ready after the issuer came up")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNewRequiresIssuerAndAudience(t *testing.T) {
	if _, err := New(Config{Audience: "a"}); err == nil {
		t.Fatal("missing issuer accepted")
	}
	if _, err := New(Config{IssuerURL: "https://x"}); err == nil {
		t.Fatal("missing audience accepted")
	}
}

func TestScopeClaimAsList(t *testing.T) {
	var s scopeClaim
	if err := json.Unmarshal([]byte(`["a","b"]`), &s); err != nil || len(s) != 2 {
		t.Fatalf("%v %v", s, err)
	}
	if err := json.Unmarshal([]byte(`42`), &s); err == nil {
		t.Fatal("number accepted")
	}
}
