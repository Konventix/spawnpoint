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

// Package tokenclaim is the token-claim init container of a game server pod (spec §9): it claims
// the pod's GSLT at the internal API with the pod's projected ServiceAccount token and writes it
// to the shared directory, where entry.sh exports it as SRCDS_TOKEN. The GSLT is never logged.
package tokenclaim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
)

// ClaimPath is the claim operation of the internal API (api/openapi/internal.yaml).
const ClaimPath = "/internal/v1/tokens/claim"

// Defaults of the retry loop (spec §9).
const (
	DefaultRequestTimeout = 30 * time.Second
	DefaultMinBackoff     = time.Second
	DefaultMaxBackoff     = 30 * time.Second
	maxResponse           = 64 << 10
)

// Options configure a claim.
type Options struct {
	// APIURL is the base URL of the internal API.
	APIURL string
	// ServiceAccountTokenFile is the projected token (audience spawnpoint-internal); it is read
	// again for every attempt, the kubelet rotates it.
	ServiceAccountTokenFile string
	// GameServer is the pod's (and GameServer's) name.
	GameServer string
	// TokenFile is where the GSLT goes (mode 0600).
	TokenFile string
	// RequestTimeout, MinBackoff and MaxBackoff tune the retries; zero means the defaults.
	RequestTimeout, MinBackoff, MaxBackoff time.Duration
	// HTTPClient is used for the calls. Nil means a client with RequestTimeout.
	HTTPClient *http.Client
}

// Run claims the token and writes it. It retries until it succeeds or ctx ends: the pod stays in
// its init phase without a token (spec §9). An existing token file is kept.
func Run(ctx context.Context, o Options) error {
	log := logr.FromContextOrDiscard(ctx)
	if o.GameServer == "" || o.APIURL == "" || o.ServiceAccountTokenFile == "" || o.TokenFile == "" {
		return errors.New("token-claim needs the internal API URL, the ServiceAccount token file, the GameServer name and the token file")
	}
	if b, err := os.ReadFile(o.TokenFile); err == nil && strings.TrimSpace(string(b)) != "" {
		log.Info("Kept the existing Steam token", "file", o.TokenFile)
		return nil
	}
	endpoint, err := url.JoinPath(o.APIURL, ClaimPath)
	if err != nil {
		return fmt.Errorf("invalid internal API URL: %w", err)
	}
	timeout := cmpOr(o.RequestTimeout, DefaultRequestTimeout)
	hc := o.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: timeout}
	}
	backoff := cmpOr(o.MinBackoff, DefaultMinBackoff)
	maxBackoff := cmpOr(o.MaxBackoff, DefaultMaxBackoff)
	for attempt := 1; ; attempt++ {
		res, err := claimOnce(ctx, hc, endpoint, o)
		if err == nil {
			if err := writeToken(o.TokenFile, res.Token); err != nil {
				return err
			}
			log.Info("Claimed the Steam token", "gameServer", o.GameServer, "account", res.Account, "appId", res.AppID,
				"attempts", attempt)
			return nil
		}
		wait := backoff
		var ae *answerError
		if errors.As(err, &ae) && ae.retryAfter > 0 {
			wait = ae.retryAfter
		}
		log.Info("Token claim failed, retrying", "attempt", attempt, "error", err.Error(), "retryIn", wait.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func cmpOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

type claimResult struct {
	Account string `json:"account"`
	AppID   int32  `json:"appId"`
	Token   string `json:"token"`
}

// answerError is a non-200 answer of the internal API, described without its body.
type answerError struct {
	status      int
	problemType string
	detail      string
	retryAfter  time.Duration
}

func (e *answerError) Error() string {
	msg := fmt.Sprintf("HTTP %d", e.status)
	if e.problemType != "" {
		msg += " " + e.problemType
	}
	if e.detail != "" {
		msg += ": " + e.detail
	}
	return msg
}

func claimOnce(ctx context.Context, hc *http.Client, endpoint string, o Options) (*claimResult, error) {
	sa, err := os.ReadFile(o.ServiceAccountTokenFile)
	if err != nil {
		return nil, fmt.Errorf("reading the ServiceAccount token: %w", err)
	}
	body, err := json.Marshal(map[string]string{"gameServer": o.GameServer})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(sa)))
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		ae := &answerError{status: resp.StatusCode}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			ae.retryAfter = time.Duration(s) * time.Second
		}
		var p struct {
			Type   string `json:"type"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal(data, &p) == nil {
			ae.problemType, ae.detail = p.Type, p.Detail
		}
		return nil, ae
	}
	res := &claimResult{}
	if err := json.Unmarshal(data, res); err != nil || strings.TrimSpace(res.Token) == "" {
		// Never put the body into the error, it holds the token.
		return nil, errors.New("malformed answer of the internal API")
	}
	return res, nil
}

// writeToken writes the token atomically with mode 0600.
func writeToken(path, token string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".srcds_token-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(strings.TrimSpace(token)); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
