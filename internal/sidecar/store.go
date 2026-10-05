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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
)

// RCONPasswordPath is the RCON password operation of the internal API (api/openapi/internal.yaml).
const RCONPasswordPath = "/internal/v1/rcon-password"

// Defaults of the store's retry loop (spec §9), the same as token-claim's.
const (
	DefaultRequestTimeout = 30 * time.Second
	DefaultMinBackoff     = time.Second
	DefaultMaxBackoff     = 30 * time.Second
	maxAnswer             = 64 << 10
)

// ErrPasswordRejected means the internal API rejected the password for good (409: another password
// is stored for the GameServer, or 400): retrying does not help.
var ErrPasswordRejected = errors.New("the internal API rejected the RCON password")

// PasswordStore stores the RCON password of the GameServer where the lease controller finds it.
type PasswordStore interface {
	StorePassword(ctx context.Context, gameServer, password string) error
}

// HTTPStore stores the password at the api role's internal endpoint with the pod's projected
// ServiceAccount token (audience spawnpoint-internal). It retries with backoff until the API
// accepts the password, rejects it for good (ErrPasswordRejected) or ctx ends. Neither the
// password nor request bodies are logged.
type HTTPStore struct {
	// APIURL is the base URL of the internal API.
	APIURL string
	// TokenFile is the projected ServiceAccount token; it is read again for every attempt, the
	// kubelet rotates it.
	TokenFile string
	// RequestTimeout, MinBackoff and MaxBackoff tune the retries; zero means the defaults.
	RequestTimeout, MinBackoff, MaxBackoff time.Duration
	// HTTPClient is used for the calls. Nil means a client with RequestTimeout.
	HTTPClient *http.Client
}

// StorePassword implements PasswordStore.
func (s *HTTPStore) StorePassword(ctx context.Context, gameServer, password string) error {
	log := logr.FromContextOrDiscard(ctx)
	if s.APIURL == "" || s.TokenFile == "" {
		return errors.New("storing the RCON password needs the internal API URL and the ServiceAccount token file")
	}
	endpoint, err := url.JoinPath(s.APIURL, RCONPasswordPath)
	if err != nil {
		return fmt.Errorf("invalid internal API URL: %w", err)
	}
	hc := s.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: orDefault(s.RequestTimeout, DefaultRequestTimeout)}
	}
	backoff := orDefault(s.MinBackoff, DefaultMinBackoff)
	maxBackoff := orDefault(s.MaxBackoff, DefaultMaxBackoff)
	for attempt := 1; ; attempt++ {
		err := s.storeOnce(ctx, hc, endpoint, gameServer, password)
		if err == nil {
			log.Info("Stored the RCON password at the internal API", "gameServer", gameServer, "attempts", attempt)
			return nil
		}
		var ae *answerError
		if errors.As(err, &ae) && (ae.status == http.StatusConflict || ae.status == http.StatusBadRequest) {
			return fmt.Errorf("%w: %w", ErrPasswordRejected, err)
		}
		wait := backoff
		if ae != nil && ae.retryAfter > 0 {
			wait = ae.retryAfter
		}
		log.Info("Storing the RCON password failed, retrying", "attempt", attempt, "error", err.Error(), "retryIn", wait.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// answerError is a non-200 answer of the internal API, described by status and problem type only.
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

func (s *HTTPStore) storeOnce(ctx context.Context, hc *http.Client, endpoint, gameServer, password string) error {
	sa, err := os.ReadFile(s.TokenFile)
	if err != nil {
		return fmt.Errorf("reading the ServiceAccount token: %w", err)
	}
	body, err := json.Marshal(map[string]string{"gameServer": gameServer, "password": password})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(sa)))
	resp, err := hc.Do(req)
	if err != nil {
		// url.Error carries the URL only, never the body.
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	ae := &answerError{status: resp.StatusCode}
	if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
		ae.retryAfter = time.Duration(secs) * time.Second
	}
	var p struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(data, &p) == nil {
		ae.problemType, ae.detail = p.Type, p.Detail
	}
	return ae
}
