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
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Webhook headers (spec §7).
const (
	HeaderEventID   = "X-Spawnpoint-Event-Id"
	HeaderSignature = "X-Spawnpoint-Signature"
	signaturePrefix = "sha256="
)

// Defaults of the webhook flags of the controller role.
const (
	// DefaultTimeout is the timeout of one delivery attempt (spec §7: 10 s).
	DefaultTimeout = 10 * time.Second
	// DefaultGiveUp is how long after the phase transition delivery is retried before Spawnpoint
	// gives up on the event (--webhook-give-up).
	DefaultGiveUp = time.Hour
	// SecretEnv holds the webhook secret if --webhook-secret-file is not set.
	SecretEnv = "SPAWNPOINT_WEBHOOK_SECRET"
)

const (
	retryMin = time.Second
	retryMax = 5 * time.Minute
	// maxErrorBody bounds how much of a non-2xx answer ends up in an error message.
	maxErrorBody = 256
)

// Kinds of resources for the webhook failure metric.
const (
	KindLease = "lease"
	KindBuild = "build"
)

// webhookFailures is spawnpoint_webhook_failures_total (spec §13): every failed delivery attempt
// (result "retry") and every event Spawnpoint gave up on (result "gave_up").
var webhookFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "spawnpoint_webhook_failures_total",
	Help: "Failed webhook deliveries: result=retry per failed attempt, result=gave_up per event given up after --webhook-give-up.",
}, []string{"kind", "result"})

func init() {
	metrics.Registry.MustRegister(webhookFailures)
}

// Config configures the webhook sender of the controller.
type Config struct {
	// URL receives the events. Empty disables webhooks.
	URL string
	// Secret keys the HMAC-SHA256 signature.
	Secret []byte
	// Timeout of one attempt. 0 means DefaultTimeout.
	Timeout time.Duration
	// GiveUp is how long after the phase transition delivery is retried. 0 means DefaultGiveUp.
	GiveUp time.Duration
	// Client sends the requests. Nil means a client with Timeout.
	Client *http.Client
}

// Notifier delivers events by webhook. A nil Notifier is disabled.
type Notifier struct {
	url    string
	secret []byte
	giveUp time.Duration
	client *http.Client
}

// New returns a Notifier for cfg, or nil if cfg.URL is empty (webhooks disabled).
func New(cfg Config) (*Notifier, error) {
	if cfg.URL == "" {
		return nil, nil
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("webhook URL %q is not an absolute http(s) URL", cfg.URL)
	}
	if len(cfg.Secret) == 0 {
		return nil, errors.New("webhook secret is empty")
	}
	n := &Notifier{url: cfg.URL, secret: cfg.Secret, giveUp: cfg.GiveUp, client: cfg.Client}
	if n.giveUp <= 0 {
		n.giveUp = DefaultGiveUp
	}
	if n.client == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = DefaultTimeout
		}
		n.client = &http.Client{Timeout: timeout}
	}
	return n, nil
}

// LoadSecret reads the webhook secret from file (surrounding whitespace removed) or, without a
// file, from $SPAWNPOINT_WEBHOOK_SECRET.
func LoadSecret(file string) ([]byte, error) {
	if file == "" {
		return []byte(strings.TrimSpace(os.Getenv(SecretEnv))), nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("reading webhook secret: %w", err)
	}
	return bytes.TrimSpace(data), nil
}

// Enabled reports whether webhooks are configured.
func (n *Notifier) Enabled() bool { return n != nil }

// GiveUpAfter is how long after the phase transition delivery is retried.
func (n *Notifier) GiveUpAfter() time.Duration { return n.giveUp }

// Sign returns the X-Spawnpoint-Signature value for body: "sha256=" plus the lowercase hex
// HMAC-SHA256 of the raw body.
func Sign(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return signaturePrefix + hex.EncodeToString(mac.Sum(nil))
}

// Verify checks a signature header against body in constant time.
func Verify(secret, body []byte, signature string) bool {
	return hmac.Equal([]byte(Sign(secret, body)), []byte(signature))
}

// Send posts one event. Any 2xx answer acknowledges it; everything else is an error.
func (n *Notifier) Send(ctx context.Context, ev Event) error {
	body, err := ev.Marshal()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "spawnpoint")
	req.Header.Set(HeaderEventID, ev.ID)
	req.Header.Set(HeaderSignature, Sign(n.secret, body))
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil
	}
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	return fmt.Errorf("webhook answered %s: %s", resp.Status, strings.TrimSpace(string(snippet)))
}

// Outcome is the result of Deliver.
type Outcome struct {
	// Done is true when the event was acknowledged or given up; the caller records the phase in
	// status.notifiedPhase.
	Done bool
	// GaveUp is true when Done because the event is older than the give-up time.
	GaveUp bool
	// Err is the error of a failed attempt.
	Err error
	// RetryAfter is when to try again if not Done.
	RetryAfter time.Duration
}

// Deliver sends ev and says what to do next. occurred is the time of the phase transition: retries
// back off exponentially from it without any state in memory (the wait equals the time since the
// transition, so the interval doubles, between 1 s and 5 min). An attempt that fails once
// GiveUpAfter has passed since the transition gives the event up. kind labels the failure metric.
func (n *Notifier) Deliver(ctx context.Context, kind string, ev Event, occurred, now time.Time) Outcome {
	err := n.Send(ctx, ev)
	if err == nil {
		return Outcome{Done: true}
	}
	deadline := occurred.Add(n.giveUp)
	if !now.Before(deadline) {
		webhookFailures.WithLabelValues(kind, "gave_up").Inc()
		return Outcome{Done: true, GaveUp: true, Err: err}
	}
	webhookFailures.WithLabelValues(kind, "retry").Inc()
	retry := RetryAfter(now.Sub(occurred))
	if until := deadline.Sub(now); retry > until {
		retry = until
	}
	return Outcome{Err: err, RetryAfter: retry}
}

// RetryAfter is the wait before the next attempt, given the time since the phase transition.
func RetryAfter(since time.Duration) time.Duration {
	return min(max(since, retryMin), retryMax)
}
