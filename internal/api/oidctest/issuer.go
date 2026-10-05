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

// Package oidctest is a fake OIDC issuer for tests and the kind smoke test (DEV ONLY, never part
// of a deployment): discovery document, JWKS and freshly generated signing keys, plus a token
// endpoint without any client authentication that mints tokens with the requested scopes.
package oidctest

import (
	"cmp"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// DefaultAudience is the audience of minted tokens unless one is requested.
const DefaultAudience = "spawnpoint"

type key struct {
	kid  string
	alg  jose.SignatureAlgorithm
	priv crypto.Signer
}

// Issuer is a fake OIDC issuer. Its zero value is not usable; create it with New.
type Issuer struct {
	// URL is the issuer URL. Discovery is served at URL + /.well-known/openid-configuration.
	URL string

	mu          sync.Mutex
	keys        []key
	current     int
	jwksFetches atomic.Int64
	server      *httptest.Server
}

// New returns an issuer with one RS256 key. Set URL before serving.
func New() (*Issuer, error) {
	i := &Issuer{}
	if _, err := i.Rotate(jose.RS256); err != nil {
		return nil, err
	}
	return i, nil
}

// Start serves the issuer on a local test server and sets URL. Close stops it.
func Start() (*Issuer, error) {
	i, err := New()
	if err != nil {
		return nil, err
	}
	i.server = httptest.NewServer(i.Handler())
	i.URL = i.server.URL
	return i, nil
}

// Close stops a server started by Start.
func (i *Issuer) Close() {
	if i.server != nil {
		i.server.Close()
	}
}

// Rotate adds a new key with alg (RS256 or ES256) to the JWKS and signs with it from now on. It
// returns the new key id.
func (i *Issuer) Rotate(alg jose.SignatureAlgorithm) (string, error) {
	priv, err := newKey(alg)
	if err != nil {
		return "", err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	kid := fmt.Sprintf("key-%d", len(i.keys)+1)
	i.keys = append(i.keys, key{kid: kid, alg: alg, priv: priv})
	i.current = len(i.keys) - 1
	return kid, nil
}

func newKey(alg jose.SignatureAlgorithm) (crypto.Signer, error) {
	switch alg {
	case jose.RS256:
		return rsa.GenerateKey(rand.Reader, 2048)
	case jose.ES256:
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	}
	return nil, fmt.Errorf("unsupported algorithm %s", alg)
}

// JWKSFetches counts the requests to the JWKS endpoint.
func (i *Issuer) JWKSFetches() int64 { return i.jwksFetches.Load() }

// Handler serves discovery (/.well-known/openid-configuration), the JWKS (/jwks) and the dev
// token endpoint (/token?scope=...&aud=...&sub=...&ttl=<seconds>).
func (i *Issuer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"issuer":                                i.URL,
			"jwks_uri":                              strings.TrimSuffix(i.URL, "/") + "/jwks",
			"token_endpoint":                        strings.TrimSuffix(i.URL, "/") + "/token",
			"id_token_signing_alg_values_supported": []string{"RS256", "ES256"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		i.jwksFetches.Add(1)
		writeJSON(w, i.JWKS())
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		opts := TokenOptions{Scope: r.Form.Get("scope"), Subject: r.Form.Get("sub")}
		if aud := r.Form.Get("aud"); aud != "" {
			opts.Audience = []string{aud}
		}
		if ttl, err := strconv.Atoi(r.Form.Get("ttl")); err == nil && ttl > 0 {
			opts.TTL = time.Duration(ttl) * time.Second
		}
		tok, err := i.Token(opts)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"access_token": tok, "token_type": "Bearer", "scope": opts.Scope})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// JWKS returns the public keys.
func (i *Issuer) JWKS() jose.JSONWebKeySet {
	i.mu.Lock()
	defer i.mu.Unlock()
	set := jose.JSONWebKeySet{}
	for _, k := range i.keys {
		set.Keys = append(set.Keys, jose.JSONWebKey{Key: k.priv.Public(), KeyID: k.kid, Algorithm: string(k.alg), Use: "sig"})
	}
	return set
}

// TokenOptions describe a token. Zero values give a valid token for DefaultAudience.
type TokenOptions struct {
	Subject  string
	Audience []string
	Scope    string
	// TTL is the lifetime from IssuedAt. 0 means one hour.
	TTL time.Duration
	// IssuedAt defaults to now.
	IssuedAt time.Time
	// NotBefore is set if non-zero.
	NotBefore time.Time
	// NoExpiry leaves out exp.
	NoExpiry bool
	// Issuer overrides the iss claim.
	Issuer string
	// ClientID sets the client_id claim.
	ClientID string
	// KeyID overrides the kid header (the token is still signed with the current key).
	KeyID string
}

// Token mints a signed token with the current key.
func (i *Issuer) Token(o TokenOptions) (string, error) {
	i.mu.Lock()
	k := i.keys[i.current]
	i.mu.Unlock()
	return Sign(k.priv, k.alg, cmp.Or(o.KeyID, k.kid), i.claims(o))
}

// Claims returns the claims Token would put into a token for o.
func (i *Issuer) Claims(o TokenOptions) map[string]any { return i.claims(o) }

func (i *Issuer) claims(o TokenOptions) map[string]any {
	now := o.IssuedAt
	if now.IsZero() {
		now = time.Now()
	}
	ttl := o.TTL
	if ttl == 0 {
		ttl = time.Hour
	}
	aud := o.Audience
	if aud == nil {
		aud = []string{DefaultAudience}
	}
	iss := o.Issuer
	if iss == "" {
		iss = i.URL
	}
	sub := o.Subject
	if sub == "" {
		sub = "test-client"
	}
	c := map[string]any{
		"iss": iss,
		"sub": sub,
		"aud": aud,
		"iat": now.Unix(),
	}
	if !o.NoExpiry {
		c["exp"] = now.Add(ttl).Unix()
	}
	if !o.NotBefore.IsZero() {
		c["nbf"] = o.NotBefore.Unix()
	}
	if o.Scope != "" {
		c["scope"] = o.Scope
	}
	if o.ClientID != "" {
		c["client_id"] = o.ClientID
	}
	return c
}

// Sign signs claims with key (a crypto.Signer, or []byte for HMAC) and puts kid in the header.
func Sign(key any, alg jose.SignatureAlgorithm, kid string, claims map[string]any) (string, error) {
	opts := (&jose.SignerOptions{}).WithType("JWT")
	if kid != "" {
		opts = opts.WithHeader(jose.HeaderKey("kid"), kid)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, opts)
	if err != nil {
		return "", err
	}
	return jwt.Signed(signer).Claims(claims).Serialize()
}

// SignWithNewKey signs a token for this issuer with a key that is not in its JWKS.
func (i *Issuer) SignWithNewKey(alg jose.SignatureAlgorithm, kid string, o TokenOptions) (string, error) {
	priv, err := newKey(alg)
	if err != nil {
		return "", err
	}
	return Sign(priv, alg, kid, i.claims(o))
}
