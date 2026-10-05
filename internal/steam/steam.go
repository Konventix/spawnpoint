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

// Package steam is a small client for the IGameServersService of the Steam Web API (spec §6.5):
// it creates, lists, resets and deletes the game server accounts whose login tokens (GSLTs) the
// token pool hands out.
//
// The Web API key and the tokens are secrets (spec §16 rule 12). The key travels only as the
// request parameter "key" (form body for POST, query for GET); no error of this package contains
// a request URL or the key. Tokens have their own type that never prints its value.
package steam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/time/rate"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// DefaultBaseURL is the Steam Web API.
const DefaultBaseURL = "https://api.steampowered.com"

// Methods of IGameServersService (https://partner.steamgames.com/doc/webapi/IGameServersService).
const (
	MethodGetAccountList  = "GetAccountList"
	MethodCreateAccount   = "CreateAccount"
	MethodSetMemo         = "SetMemo"
	MethodResetLoginToken = "ResetLoginToken"
	MethodDeleteAccount   = "DeleteAccount"
)

// paramSteamID is the request parameter naming an account.
const paramSteamID = "steamid"

// Defaults of the client-side rate limit and request timeout.
const (
	DefaultRate    = rate.Limit(1)
	DefaultBurst   = 5
	DefaultTimeout = 30 * time.Second
	// maxBody bounds a response body (a list of 1000 accounts is well below).
	maxBody = 4 << 20
)

// apiErrors is spawnpoint_steam_api_errors_total (spec §13).
var apiErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "spawnpoint_steam_api_errors_total",
	Help: "Failed Steam Web API calls by IGameServersService method.",
}, []string{"method"})

func init() {
	metrics.Registry.MustRegister(apiErrors)
}

// Token is a game server login token. It never prints its value; use Value for the secret itself.
type Token string

// Value returns the token itself.
func (t Token) Value() string { return string(t) }

// String redacts the token.
func (t Token) String() string {
	if t == "" {
		return ""
	}
	return "[redacted]"
}

// GoString redacts the token in %#v.
func (t Token) GoString() string { return t.String() }

// MarshalJSON redacts the token, so it cannot leak through a JSON log of a struct.
func (t Token) MarshalJSON() ([]byte, error) { return json.Marshal(t.String()) }

// Account is a game server account as GetAccountList reports it.
type Account struct {
	SteamID    string
	AppID      int32
	LoginToken Token
	Memo       string
	IsDeleted  bool
	IsExpired  bool
	// LastLogon is the last time a server logged on with the token (zero if never).
	LastLogon time.Time
}

// Error is a failed call. It never contains the request URL or the key.
type Error struct {
	Method string
	// StatusCode is the HTTP status, 0 for transport errors and malformed answers.
	StatusCode int
	// RetryAfter is the Retry-After of a 429 or 503 answer, if any.
	RetryAfter time.Duration
	Msg        string
}

func (e *Error) Error() string {
	if e.StatusCode != 0 {
		return fmt.Sprintf("steam %s: HTTP %d: %s", e.Method, e.StatusCode, e.Msg)
	}
	return fmt.Sprintf("steam %s: %s", e.Method, e.Msg)
}

// Retryable reports whether the same call may succeed later: transport errors, timeouts, 429,
// 5xx and malformed answers. A rejected key (401, 403) or a bad request is not.
func (e *Error) Retryable() bool {
	switch {
	case e.StatusCode == 0, e.StatusCode == http.StatusTooManyRequests, e.StatusCode >= 500:
		return true
	}
	return false
}

// IsRetryable reports whether err is a retryable *Error.
func IsRetryable(err error) bool {
	var se *Error
	return errors.As(err, &se) && se.Retryable()
}

// Config configures a Client.
type Config struct {
	// BaseURL is the Steam Web API, DefaultBaseURL if empty.
	BaseURL string
	// Key is the Steam Web API key.
	Key string
	// HTTPClient is used for the calls. Nil means a client with DefaultTimeout.
	HTTPClient *http.Client
	// Rate and Burst limit the calls. Zero means DefaultRate and DefaultBurst.
	Rate  rate.Limit
	Burst int
}

// Client calls IGameServersService. It is safe for concurrent use.
type Client struct {
	base    *url.URL
	key     string
	http    *http.Client
	limiter *rate.Limiter

	mu sync.Mutex
	// blockedUntil holds the Retry-After of the last 429 answer: no calls before then.
	blockedUntil time.Time
}

// New returns a client.
func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.Key) == "" {
		return nil, errors.New("steam: no Web API key")
	}
	raw := cfg.BaseURL
	if raw == "" {
		raw = DefaultBaseURL
	}
	base, err := url.Parse(raw)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("steam: invalid base URL %q", raw)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: DefaultTimeout}
	}
	limit, burst := cfg.Rate, cfg.Burst
	if limit == 0 {
		limit = DefaultRate
	}
	if burst == 0 {
		burst = DefaultBurst
	}
	return &Client{base: base, key: strings.TrimSpace(cfg.Key), http: hc, limiter: rate.NewLimiter(limit, burst)}, nil
}

// steamID decodes a SteamID that Steam sends as string or as number.
type steamID string

func (s *steamID) UnmarshalJSON(b []byte) error {
	var str string
	if err := json.Unmarshal(b, &str); err == nil {
		*s = steamID(str)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*s = steamID(n.String())
	return nil
}

type accountJSON struct {
	SteamID     steamID `json:"steamid"`
	AppID       int32   `json:"appid"`
	LoginToken  Token   `json:"login_token"`
	Memo        string  `json:"memo"`
	IsDeleted   bool    `json:"is_deleted"`
	IsExpired   bool    `json:"is_expired"`
	RTLastLogon int64   `json:"rt_last_logon"`
}

// GetAccountList lists the game server accounts of the key's Steam account (GET).
func (c *Client) GetAccountList(ctx context.Context) ([]Account, error) {
	var out struct {
		Response *struct {
			Servers []accountJSON `json:"servers"`
		} `json:"response"`
	}
	if err := c.call(ctx, http.MethodGet, MethodGetAccountList, nil, &out); err != nil {
		return nil, err
	}
	if out.Response == nil {
		return nil, c.fail(&Error{Method: MethodGetAccountList, Msg: "answer without response"})
	}
	accounts := make([]Account, 0, len(out.Response.Servers))
	for _, s := range out.Response.Servers {
		a := Account{SteamID: string(s.SteamID), AppID: s.AppID, LoginToken: s.LoginToken, Memo: s.Memo,
			IsDeleted: s.IsDeleted, IsExpired: s.IsExpired}
		if s.RTLastLogon > 0 {
			a.LastLogon = time.Unix(s.RTLastLogon, 0).UTC()
		}
		accounts = append(accounts, a)
	}
	return accounts, nil
}

// CreateAccount creates a game server account for appID with the memo (POST). It returns the
// SteamID and login token of the new account. Not idempotent: callers look for an account with
// the memo first.
func (c *Client) CreateAccount(ctx context.Context, appID int32, memo string) (Account, error) {
	var out struct {
		Response struct {
			SteamID    steamID `json:"steamid"`
			LoginToken string  `json:"login_token"`
		} `json:"response"`
	}
	params := url.Values{"appid": {strconv.Itoa(int(appID))}, "memo": {memo}}
	if err := c.call(ctx, http.MethodPost, MethodCreateAccount, params, &out); err != nil {
		return Account{}, err
	}
	if out.Response.SteamID == "" || out.Response.LoginToken == "" {
		// Steam answers 200 with an empty response when it refuses (e.g. account limit reached).
		return Account{}, c.fail(&Error{Method: MethodCreateAccount, Msg: "Steam created no account (empty response)"})
	}
	return Account{SteamID: string(out.Response.SteamID), AppID: appID, LoginToken: Token(out.Response.LoginToken),
		Memo: memo}, nil
}

// SetMemo changes the memo of an account (POST).
func (c *Client) SetMemo(ctx context.Context, steamID, memo string) error {
	return c.call(ctx, http.MethodPost, MethodSetMemo, url.Values{paramSteamID: {steamID}, "memo": {memo}}, nil)
}

// ResetLoginToken generates a new login token for an account (POST). The old token stops working.
func (c *Client) ResetLoginToken(ctx context.Context, steamID string) (Token, error) {
	var out struct {
		Response struct {
			LoginToken string `json:"login_token"`
		} `json:"response"`
	}
	if err := c.call(ctx, http.MethodPost, MethodResetLoginToken, url.Values{paramSteamID: {steamID}}, &out); err != nil {
		return "", err
	}
	if out.Response.LoginToken == "" {
		return "", c.fail(&Error{Method: MethodResetLoginToken, Msg: "Steam returned no token (empty response)"})
	}
	return Token(out.Response.LoginToken), nil
}

// DeleteAccount deletes an account (POST). Its token stops working.
func (c *Client) DeleteAccount(ctx context.Context, steamID string) error {
	return c.call(ctx, http.MethodPost, MethodDeleteAccount, url.Values{paramSteamID: {steamID}}, nil)
}

// call performs one request and decodes the JSON answer into out (if not nil). Every failure is
// counted in spawnpoint_steam_api_errors_total and returned as *Error.
func (c *Client) call(ctx context.Context, httpMethod, method string, params url.Values, out any) error {
	if err := c.wait(ctx); err != nil {
		return c.fail(&Error{Method: method, Msg: "rate limit: " + err.Error()})
	}
	u := c.base.JoinPath("IGameServersService", method, "v1/")
	values := url.Values{}
	maps.Copy(values, params)
	values.Set("key", c.key)
	var req *http.Request
	var err error
	if httpMethod == http.MethodGet {
		u.RawQuery = values.Encode()
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	} else {
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(values.Encode()))
		if req != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}
	if err != nil {
		return c.fail(&Error{Method: method, Msg: c.redact(err.Error())})
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		// *url.Error carries the URL, which holds the key for GET; keep only the cause.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return c.fail(&Error{Method: method, Msg: c.redact(err.Error())})
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return c.fail(&Error{Method: method, StatusCode: resp.StatusCode, Msg: "reading the answer: " + c.redact(err.Error())})
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		e := &Error{Method: method, StatusCode: resp.StatusCode, Msg: http.StatusText(resp.StatusCode)}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			e.RetryAfter = time.Duration(s) * time.Second
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			d := e.RetryAfter
			if d == 0 {
				d = 10 * time.Second
			}
			c.block(d)
		}
		return c.fail(e)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		// The body may hold tokens; never put it into the error.
		return c.fail(&Error{Method: method, StatusCode: resp.StatusCode, Msg: "malformed JSON answer"})
	}
	return nil
}

// wait blocks for the rate limiter and a Retry-After of an earlier 429.
func (c *Client) wait(ctx context.Context) error {
	c.mu.Lock()
	until := c.blockedUntil
	c.mu.Unlock()
	if d := time.Until(until); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	return c.limiter.Wait(ctx)
}

func (c *Client) block(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if until := time.Now().Add(d); until.After(c.blockedUntil) {
		c.blockedUntil = until
	}
}

func (c *Client) fail(e *Error) error {
	apiErrors.WithLabelValues(e.Method).Inc()
	return e
}

// redact removes the key from a message, as a last line of defence.
func (c *Client) redact(msg string) string {
	if c.key == "" {
		return msg
	}
	msg = strings.ReplaceAll(msg, c.key, "[redacted]")
	return strings.ReplaceAll(msg, url.QueryEscape(c.key), "[redacted]")
}
