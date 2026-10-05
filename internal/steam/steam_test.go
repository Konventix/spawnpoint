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

package steam_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/steam"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/steam/steamtest"
)

const testKey = "0123456789ABCDEF0123456789ABCDEF"

func newClient(t *testing.T, url, key string) *steam.Client {
	t.Helper()
	c, err := steam.New(steam.Config{BaseURL: url, Key: key, Rate: rate.Inf})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func errorCount(t *testing.T, method string) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "spawnpoint_steam_api_errors_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "method" && l.GetValue() == method {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func TestAccountLifecycle(t *testing.T) {
	fake := steamtest.Start(testKey)
	defer fake.Close()
	c := newClient(t, fake.URL(), testKey)
	ctx := context.Background()

	created, err := c.CreateAccount(ctx, 730, "spawnpoint/cs2/gslt-730-0001")
	if err != nil {
		t.Fatal(err)
	}
	if created.SteamID == "" || created.LoginToken.Value() == "" || created.AppID != 730 {
		t.Fatalf("created %+v", created)
	}
	list, err := c.GetAccountList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].SteamID != created.SteamID || list[0].LoginToken != created.LoginToken ||
		list[0].Memo != "spawnpoint/cs2/gslt-730-0001" || list[0].AppID != 730 || list[0].IsExpired || list[0].IsDeleted {
		t.Fatalf("list %+v", list)
	}

	if err := c.SetMemo(ctx, created.SteamID, "spawnpoint/cs2/other"); err != nil {
		t.Fatal(err)
	}
	if a, _ := fake.Get(created.SteamID); a.Memo != "spawnpoint/cs2/other" {
		t.Fatalf("memo %q", a.Memo)
	}

	fake.Expire(created.SteamID)
	if list, _ = c.GetAccountList(ctx); !list[0].IsExpired {
		t.Fatal("expired account not reported")
	}
	tok, err := c.ResetLoginToken(ctx, created.SteamID)
	if err != nil {
		t.Fatal(err)
	}
	if tok == created.LoginToken || tok.Value() == "" {
		t.Fatal("reset returned the old token")
	}
	if list, _ = c.GetAccountList(ctx); list[0].IsExpired || list[0].LoginToken != tok {
		t.Fatalf("after reset: %+v", list[0])
	}

	if err := c.DeleteAccount(ctx, created.SteamID); err != nil {
		t.Fatal(err)
	}
	if list, _ = c.GetAccountList(ctx); !list[0].IsDeleted {
		t.Fatal("deleted account not reported as deleted")
	}
	if _, err := c.ResetLoginToken(ctx, created.SteamID); err == nil {
		t.Fatal("reset of a deleted account succeeded")
	}
}

func TestCreateAccountLimit(t *testing.T) {
	fake := steamtest.Start(testKey)
	defer fake.Close()
	fake.MaxAccounts = 1
	c := newClient(t, fake.URL(), testKey)
	if _, err := c.CreateAccount(context.Background(), 730, "a"); err != nil {
		t.Fatal(err)
	}
	before := errorCount(t, steam.MethodCreateAccount)
	_, err := c.CreateAccount(context.Background(), 730, "b")
	var se *steam.Error
	if !errors.As(err, &se) || !strings.Contains(se.Msg, "empty response") {
		t.Fatalf("err %v", err)
	}
	if got := errorCount(t, steam.MethodCreateAccount); got != before+1 {
		t.Fatalf("error metric %v, want %v", got, before+1)
	}
}

func TestErrors(t *testing.T) {
	fake := steamtest.Start(testKey)
	defer fake.Close()
	ctx := context.Background()

	tests := []struct {
		name      string
		key       string
		fail      int
		retryable bool
	}{
		{name: "wrong key", key: "WRONGKEYWRONGKEY", retryable: false},
		{name: "rate limited", key: testKey, fail: http.StatusTooManyRequests, retryable: true},
		{name: "server error", key: testKey, fail: http.StatusBadGateway, retryable: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, fake.URL(), tc.key)
			if tc.fail != 0 {
				fake.FailNext(steam.MethodGetAccountList, tc.fail, 1)
			}
			before := errorCount(t, steam.MethodGetAccountList)
			_, err := c.GetAccountList(ctx)
			var se *steam.Error
			if !errors.As(err, &se) {
				t.Fatalf("err %v", err)
			}
			if se.Retryable() != tc.retryable || steam.IsRetryable(err) != tc.retryable {
				t.Fatalf("retryable %v, want %v (%v)", se.Retryable(), tc.retryable, err)
			}
			if strings.Contains(err.Error(), tc.key) || strings.Contains(err.Error(), "key=") {
				t.Fatalf("error leaks the key: %v", err)
			}
			if errorCount(t, steam.MethodGetAccountList) != before+1 {
				t.Fatal("error not counted")
			}
		})
	}
}

// A 429 makes the client hold back all calls until Retry-After has passed.
func TestRetryAfterBlocks(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = fmt.Fprint(w, `{"response":{"servers":[]}}`)
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, testKey)
	if _, err := c.GetAccountList(context.Background()); err == nil {
		t.Fatal("first call succeeded")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.GetAccountList(ctx); err == nil || calls != 1 {
		t.Fatalf("call during Retry-After went out (calls %d, err %v)", calls, err)
	}
}

// Transport errors carry the URL (with the key for GET) in Go's url.Error; the client drops it.
func TestTransportErrorHidesKey(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c := newClient(t, url, testKey)
	_, err := c.GetAccountList(context.Background())
	if err == nil {
		t.Fatal("call to a closed server succeeded")
	}
	if strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), "IGameServersService") {
		t.Fatalf("error leaks the URL: %v", err)
	}
	if !steam.IsRetryable(err) {
		t.Fatal("transport error not retryable")
	}
}

func TestMalformedAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"not json":         `<html>`,
		"no response":      `{}`,
		"token in garbage": `{"response":{"servers":[{"login_token":"SECRETTOKEN","appid":"x"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, body)
			}))
			defer srv.Close()
			_, err := newClient(t, srv.URL, testKey).GetAccountList(context.Background())
			if err == nil {
				t.Fatal("no error")
			}
			if strings.Contains(err.Error(), "SECRETTOKEN") {
				t.Fatalf("error leaks the body: %v", err)
			}
		})
	}
}

// The fake enforces Valve's HTTP methods and that the key of a POST travels in the body.
func TestMethodsAndKeyPlacement(t *testing.T) {
	fake := steamtest.Start(testKey)
	defer fake.Close()
	resp, err := http.Post(fake.URL()+"/IGameServersService/GetAccountList/v1/?key="+testKey, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST GetAccountList: %d", resp.StatusCode)
	}
	c := newClient(t, fake.URL(), testKey)
	if _, err := c.CreateAccount(context.Background(), 730, "m"); err != nil {
		t.Fatalf("POST with key in the body: %v", err)
	}
}

func TestTokenRedaction(t *testing.T) {
	tok := steam.Token("ABCDEF")
	a := steam.Account{SteamID: "1", LoginToken: tok}
	for _, s := range []string{fmt.Sprint(tok), fmt.Sprintf("%v %+v %#v %s", a, a, a, tok)} {
		if strings.Contains(s, "ABCDEF") {
			t.Fatalf("token printed: %s", s)
		}
	}
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "ABCDEF") {
		t.Fatalf("token in JSON: %s", b)
	}
	if tok.Value() != "ABCDEF" {
		t.Fatal("Value lost the token")
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := steam.New(steam.Config{}); err == nil {
		t.Fatal("no key accepted")
	}
	if _, err := steam.New(steam.Config{Key: "k", BaseURL: "ftp://x"}); err == nil {
		t.Fatal("ftp URL accepted")
	}
}
