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

// Package auth validates the bearer JWTs of the REST API locally (spec §7, §12): signature against
// the JWKS from the issuer's OIDC discovery document, iss, aud, exp and nbf, and the scopes of the
// space-separated scope claim. Authentik is the only issuer and is never called per request.
//
// JWT parsing and signature checks use github.com/go-jose/go-jose/v4. The JWKS cache is our own,
// small piece: it is loaded at start (readiness), refreshed periodically and refetched on an
// unknown kid at most once per MinRefetchInterval, whether the previous attempt succeeded or not,
// so tokens with random kids cannot make Spawnpoint hammer the issuer (not even while it fails). A
// kid that is still unknown after a refetch is remembered for UnknownKidTTL and rejected without
// another attempt.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// Defaults of Config.
const (
	DefaultLeeway             = 30 * time.Second
	DefaultRefreshInterval    = 15 * time.Minute
	DefaultMinRefetchInterval = 10 * time.Second
	// UnknownKidTTL is how long a kid that was still unknown after a refetch attempt is rejected
	// without another attempt.
	UnknownKidTTL = 30 * time.Second
	// maxUnknownKids bounds the negative cache; when full it is cleared.
	maxUnknownKids  = 1024
	discoveryPath   = "/.well-known/openid-configuration"
	maxDocumentSize = 1 << 20
)

// Algorithms are the accepted signature algorithms. Everything else (none, HS*, ...) is rejected
// before any key is looked at.
var Algorithms = []jose.SignatureAlgorithm{jose.RS256, jose.ES256}

// ErrInvalidToken wraps every reason a token is rejected. The reason is for logs only; clients get
// a plain 401.
var ErrInvalidToken = errors.New("invalid token")

// Config configures the Verifier.
type Config struct {
	// IssuerURL is the issuer; its discovery document is IssuerURL + /.well-known/openid-configuration
	// (without a trailing slash of IssuerURL) and must name exactly this issuer.
	IssuerURL string
	// Audience must be contained in the aud claim (client id of the Authentik provider).
	Audience string
	// Leeway for exp, nbf and iat. 0 means DefaultLeeway.
	Leeway time.Duration
	// RefreshInterval between periodic JWKS refreshes. 0 means DefaultRefreshInterval.
	RefreshInterval time.Duration
	// MinRefetchInterval is the minimum time between two JWKS fetch attempts caused by unknown
	// kids, counted from the start of the last attempt (failed attempts count too).
	// 0 means DefaultMinRefetchInterval.
	MinRefetchInterval time.Duration
	// Client fetches discovery and JWKS. Nil means a client with a 10 s timeout.
	Client *http.Client
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// Principal is an authenticated client.
type Principal struct {
	// Subject is the sub claim.
	Subject string
	// ClientID is the client_id or azp claim, falling back to sub. Used for the audit log.
	ClientID string
	// ExpiresAt is the exp claim. Long-lived responses (the SSE stream) end there.
	ExpiresAt time.Time
	scopes    map[string]bool
}

// HasScope reports whether the token grants scope.
func (p *Principal) HasScope(scope string) bool { return p != nil && p.scopes[scope] }

// Verifier validates bearer tokens.
type Verifier struct {
	cfg Config

	mu      sync.RWMutex
	keys    jose.JSONWebKeySet
	jwksURL string
	// lastAttempt is the start of the last fetch attempt, successful or not.
	lastAttempt time.Time
	// unknownKids maps kids that were still unknown after a refetch attempt to when that was.
	unknownKids map[string]time.Time
	fetchMu     sync.Mutex
	ready       atomic.Bool
}

// New returns a Verifier. Run must load the keys before tokens can be validated.
func New(cfg Config) (*Verifier, error) {
	if cfg.IssuerURL == "" {
		return nil, errors.New("OIDC issuer URL is required")
	}
	if cfg.Audience == "" {
		return nil, errors.New("OIDC audience is required")
	}
	if cfg.Leeway <= 0 {
		cfg.Leeway = DefaultLeeway
	}
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = DefaultRefreshInterval
	}
	if cfg.MinRefetchInterval <= 0 {
		cfg.MinRefetchInterval = DefaultMinRefetchInterval
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Verifier{cfg: cfg}, nil
}

// Ready reports whether signing keys are loaded.
func (v *Verifier) Ready() bool { return v.ready.Load() }

// Start loads discovery and keys, retrying until it succeeds, then refreshes the keys every
// RefreshInterval until ctx ends. It implements manager.Runnable.
func (v *Verifier) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("oidc")
	backoff := time.Second
	for {
		err := v.refresh(ctx)
		if err == nil {
			break
		}
		log.Info("Loading the OIDC signing keys failed, retrying", "issuer", v.cfg.IssuerURL, "error", err.Error(),
			"retryAfter", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, time.Minute)
	}
	log.Info("Loaded OIDC signing keys", "issuer", v.cfg.IssuerURL, "keys", v.keyCount())
	ticker := time.NewTicker(v.cfg.RefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := v.refresh(ctx); err != nil {
				// Keep the old keys; an unknown kid triggers another attempt.
				log.Info("Refreshing the OIDC signing keys failed", "error", err.Error())
			}
		}
	}
}

// NeedLeaderElection tells the manager that every API replica loads keys.
func (v *Verifier) NeedLeaderElection() bool { return false }

func (v *Verifier) keyCount() int {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return len(v.keys.Keys)
}

// refresh loads the discovery document (once) and the JWKS.
func (v *Verifier) refresh(ctx context.Context) error {
	v.fetchMu.Lock()
	defer v.fetchMu.Unlock()
	return v.refreshLocked(ctx)
}

// attemptedRecently reports whether a fetch was attempted less than MinRefetchInterval ago.
func (v *Verifier) attemptedRecently() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.cfg.Now().Sub(v.lastAttempt) < v.cfg.MinRefetchInterval
}

// refetch loads the JWKS for the unknown kid, unless the kid is in the negative cache or a fetch
// was attempted less than MinRefetchInterval ago (also by a concurrent request, also a failed
// one). Callers that find a recent attempt return at once instead of queueing behind fetchMu.
func (v *Verifier) refetch(ctx context.Context, kid string) error {
	if v.knownUnknown(kid) || v.attemptedRecently() {
		return nil
	}
	v.fetchMu.Lock()
	defer v.fetchMu.Unlock()
	if v.attemptedRecently() {
		return nil
	}
	err := v.refreshLocked(ctx)
	if len(v.keysFor(kid)) == 0 {
		v.rememberUnknown(kid)
	}
	return err
}

func (v *Verifier) knownUnknown(kid string) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	at, ok := v.unknownKids[kid]
	return ok && v.cfg.Now().Sub(at) < UnknownKidTTL
}

func (v *Verifier) rememberUnknown(kid string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.unknownKids == nil || len(v.unknownKids) >= maxUnknownKids {
		v.unknownKids = map[string]time.Time{}
	}
	v.unknownKids[kid] = v.cfg.Now()
}

func (v *Verifier) refreshLocked(ctx context.Context) error {
	v.mu.Lock()
	v.lastAttempt = v.cfg.Now()
	jwksURL := v.jwksURL
	v.mu.Unlock()
	if jwksURL == "" {
		var doc struct {
			Issuer  string `json:"issuer"`
			JWKSURI string `json:"jwks_uri"`
		}
		if err := v.getJSON(ctx, strings.TrimSuffix(v.cfg.IssuerURL, "/")+discoveryPath, &doc); err != nil {
			return fmt.Errorf("discovery: %w", err)
		}
		if doc.Issuer != v.cfg.IssuerURL {
			return fmt.Errorf("discovery document names issuer %q, want %q", doc.Issuer, v.cfg.IssuerURL)
		}
		if doc.JWKSURI == "" {
			return errors.New("discovery document has no jwks_uri")
		}
		jwksURL = doc.JWKSURI
	}
	var set jose.JSONWebKeySet
	if err := v.getJSON(ctx, jwksURL, &set); err != nil {
		return fmt.Errorf("JWKS: %w", err)
	}
	keys := make([]jose.JSONWebKey, 0, len(set.Keys))
	for _, k := range set.Keys {
		if k.IsPublic() && (k.Use == "" || k.Use == "sig") {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return errors.New("JWKS has no public signing keys")
	}
	v.mu.Lock()
	v.jwksURL = jwksURL
	v.keys = jose.JSONWebKeySet{Keys: keys}
	v.mu.Unlock()
	v.ready.Store(true)
	return nil
}

func (v *Verifier) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := v.cfg.Client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxDocumentSize)).Decode(out)
}

// keysFor returns the keys for kid (all keys if the token names none).
func (v *Verifier) keysFor(kid string) []jose.JSONWebKey {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if kid == "" {
		return v.keys.Keys
	}
	return v.keys.Key(kid)
}

type extraClaims struct {
	Scope    scopeClaim `json:"scope"`
	ClientID string     `json:"client_id"`
	AZP      string     `json:"azp"`
}

// scopeClaim accepts the scope claim as a space-separated string (RFC 8693, Authentik) or as an
// array of strings.
type scopeClaim []string

func (s *scopeClaim) UnmarshalJSON(b []byte) error {
	var str string
	if err := json.Unmarshal(b, &str); err == nil {
		*s = strings.Fields(str)
		return nil
	}
	var list []string
	if err := json.Unmarshal(b, &list); err != nil {
		return fmt.Errorf("scope claim is neither a string nor a list of strings")
	}
	*s = list
	return nil
}

// Verify validates a raw JWT and returns its principal. Every error wraps ErrInvalidToken.
func (v *Verifier) Verify(ctx context.Context, raw string) (*Principal, error) {
	if !v.Ready() {
		return nil, fmt.Errorf("%w: signing keys not loaded yet", ErrInvalidToken)
	}
	tok, err := jwt.ParseSigned(raw, Algorithms)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	if len(tok.Headers) != 1 {
		return nil, fmt.Errorf("%w: expected one signature", ErrInvalidToken)
	}
	header := tok.Headers[0]
	keys := v.keysFor(header.KeyID)
	if len(keys) == 0 && header.KeyID != "" {
		if err := v.refetch(ctx, header.KeyID); err != nil {
			logf.FromContext(ctx).Info("Refetching the OIDC signing keys for an unknown kid failed", "error", err.Error())
		}
		keys = v.keysFor(header.KeyID)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: no signing key for kid %q", ErrInvalidToken, header.KeyID)
	}
	var std jwt.Claims
	var extra extraClaims
	verified := false
	for _, k := range keys {
		if k.Algorithm != "" && k.Algorithm != header.Algorithm {
			continue
		}
		if err := tok.Claims(k.Key, &std, &extra); err == nil {
			verified = true
			break
		}
	}
	if !verified {
		return nil, fmt.Errorf("%w: signature does not verify", ErrInvalidToken)
	}
	if std.Expiry == nil {
		return nil, fmt.Errorf("%w: no exp claim", ErrInvalidToken)
	}
	if err := std.ValidateWithLeeway(jwt.Expected{
		Issuer:      v.cfg.IssuerURL,
		AnyAudience: jwt.Audience{v.cfg.Audience},
		Time:        v.cfg.Now(),
	}, v.cfg.Leeway); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	p := &Principal{Subject: std.Subject, ExpiresAt: std.Expiry.Time(), scopes: map[string]bool{}}
	for _, s := range extra.Scope {
		p.scopes[s] = true
	}
	switch {
	case extra.ClientID != "":
		p.ClientID = extra.ClientID
	case extra.AZP != "":
		p.ClientID = extra.AZP
	default:
		p.ClientID = std.Subject
	}
	return p, nil
}

type principalKey struct{}

// WithPrincipal stores p in ctx.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the principal stored in ctx, or nil.
func PrincipalFrom(ctx context.Context) *Principal {
	p, _ := ctx.Value(principalKey{}).(*Principal)
	return p
}
