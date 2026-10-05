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

// Package steamtest is a fake of the Steam Web API's IGameServersService for tests and the kind
// smoke test (spec §15): it keeps accounts with tokens, memo, expiry and deletion in memory,
// checks the key and the HTTP method of every call, and can inject error answers.
package steamtest

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// JSON and form keys of the API.
const (
	keyLoginToken = "login_token"
	keySteamID    = "steamid"
)

// FirstSteamID is the SteamID of the first account the fake creates.
const FirstSteamID uint64 = 85568392920000001

// Account is an account of the fake.
type Account struct {
	SteamID   string
	AppID     int32
	Token     string
	Memo      string
	Deleted   bool
	Expired   bool
	LastLogon int64
}

// Fake is the fake API. Its zero value is not usable; use New or Start.
type Fake struct {
	// Key is the Web API key the fake accepts.
	Key string
	// MaxAccounts limits the accounts that are not deleted (Valve allows 1000). CreateAccount
	// answers like Steam with an empty response beyond it.
	MaxAccounts int

	server *httptest.Server

	mu       sync.Mutex
	accounts []*Account
	nextID   uint64
	failures map[string][]int
	calls    map[string]int
}

// New returns a fake that is not listening; serve Handler yourself.
func New(key string) *Fake {
	return &Fake{Key: key, MaxAccounts: 1000, nextID: FirstSteamID, failures: map[string][]int{}, calls: map[string]int{}}
}

// Start returns a fake listening on a local httptest server. Close it when done.
func Start(key string) *Fake {
	f := New(key)
	f.server = httptest.NewServer(f.Handler())
	return f
}

// URL is the base URL of a started fake.
func (f *Fake) URL() string { return f.server.URL }

// Close stops a started fake.
func (f *Fake) Close() { f.server.Close() }

// FailNext makes the next n calls of method answer with HTTP status (429 with Retry-After: 1).
func (f *Fake) FailNext(method string, status, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for range n {
		f.failures[method] = append(f.failures[method], status)
	}
}

// Calls returns how often method was called (including failed calls).
func (f *Fake) Calls(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

// Accounts returns a copy of all accounts, deleted ones included, in creation order.
func (f *Fake) Accounts() []Account {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Account, 0, len(f.accounts))
	for _, a := range f.accounts {
		out = append(out, *a)
	}
	return out
}

// Live returns the accounts that are not deleted.
func (f *Fake) Live() []Account {
	return slices.DeleteFunc(f.Accounts(), func(a Account) bool { return a.Deleted })
}

// Get returns an account by SteamID.
func (f *Fake) Get(steamID string) (Account, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.find(steamID); a != nil {
		return *a, true
	}
	return Account{}, false
}

// AddAccount creates an account as if someone created it outside Spawnpoint.
func (f *Fake) AddAccount(appID int32, memo string) Account {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.create(appID, memo)
}

// Expire marks an account's token as expired, as Steam does with long unused tokens.
func (f *Fake) Expire(steamID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.find(steamID); a != nil {
		a.Expired = true
	}
}

// Remove drops an account completely, as if it never existed.
func (f *Fake) Remove(steamID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts = slices.DeleteFunc(f.accounts, func(a *Account) bool { return a.SteamID == steamID })
}

// RegenerateAll gives every live account a new token, like a password reset of the Steam account.
func (f *Fake) RegenerateAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.accounts {
		if !a.Deleted {
			a.Token = newToken()
		}
	}
}

func (f *Fake) find(steamID string) *Account {
	for _, a := range f.accounts {
		if a.SteamID == steamID {
			return a
		}
	}
	return nil
}

func (f *Fake) create(appID int32, memo string) *Account {
	a := &Account{SteamID: strconv.FormatUint(f.nextID, 10), AppID: appID, Token: newToken(), Memo: memo}
	f.nextID++
	f.accounts = append(f.accounts, a)
	return a
}

func newToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return strings.ToUpper(hex.EncodeToString(b))
}

// Handler serves IGameServersService/<Method>/v1/.
func (f *Fake) Handler() http.Handler {
	return http.HandlerFunc(f.serve)
}

var methods = map[string]string{
	"GetAccountList":  http.MethodGet,
	"CreateAccount":   http.MethodPost,
	"SetMemo":         http.MethodPost,
	"ResetLoginToken": http.MethodPost,
	"DeleteAccount":   http.MethodPost,
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "IGameServersService" || parts[2] != "v1" {
		http.NotFound(w, r)
		return
	}
	method := parts[1]
	want, ok := methods[method]
	if !ok {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[method]++
	if r.Method != want {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if q := f.failures[method]; len(q) > 0 {
		f.failures[method] = q[1:]
		if q[0] == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1")
		}
		http.Error(w, http.StatusText(q[0]), q[0])
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	// POST parameters only from the body, like the key must never travel in a POST URL.
	params := r.Form
	if r.Method == http.MethodPost {
		params = r.PostForm
		if r.URL.Query().Has("key") {
			http.Error(w, "key in the URL of a POST", http.StatusBadRequest)
			return
		}
	}
	switch key := params.Get("key"); {
	case key == "":
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	case key != f.Key:
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	var resp any = map[string]any{}
	switch method {
	case "GetAccountList":
		servers := make([]map[string]any, 0, len(f.accounts))
		for _, a := range f.accounts {
			servers = append(servers, map[string]any{
				keySteamID: a.SteamID, "appid": a.AppID, keyLoginToken: a.Token, "memo": a.Memo,
				"is_deleted": a.Deleted, "is_expired": a.Expired, "rt_last_logon": a.LastLogon,
			})
		}
		resp = map[string]any{"servers": servers, "is_banned": false, "expires": 0, "actor": "76561190000000000"}
	case "CreateAccount":
		appID, err := strconv.ParseInt(params.Get("appid"), 10, 32)
		if err != nil || appID <= 0 {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		live := 0
		for _, a := range f.accounts {
			if !a.Deleted {
				live++
			}
		}
		if live < f.MaxAccounts {
			a := f.create(int32(appID), params.Get("memo"))
			resp = map[string]any{keySteamID: a.SteamID, keyLoginToken: a.Token}
		}
	case "SetMemo":
		if a := f.find(params.Get(keySteamID)); a != nil && !a.Deleted {
			a.Memo = params.Get("memo")
		}
	case "ResetLoginToken":
		if a := f.find(params.Get(keySteamID)); a != nil && !a.Deleted {
			a.Token = newToken()
			a.Expired = false
			resp = map[string]any{keyLoginToken: a.Token}
		}
	case "DeleteAccount":
		if a := f.find(params.Get(keySteamID)); a != nil {
			a.Deleted = true
			a.Token = ""
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_ = json.NewEncoder(w).Encode(map[string]any{"response": resp})
}
