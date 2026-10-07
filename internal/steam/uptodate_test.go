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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/steam"
)

// fakeUpToDate answers ISteamApps/UpToDateCheck/v1 like Steam: current is the accepted version.
func fakeUpToDate(t *testing.T, current string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method != http.MethodGet || r.URL.Path != "/ISteamApps/UpToDateCheck/v1/":
			http.NotFound(w, r)
			return
		case q.Has("key"):
			t.Errorf("UpToDateCheck sent a key")
		case q.Get("appid") != "730":
			_, _ = fmt.Fprint(w, `{"response":{"success":false,"error":"Couldn't get app info for the app specified."}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if q.Get("version") == current {
			_, _ = fmt.Fprint(w, `{"response":{"success":true,"up_to_date":true,"version_is_listable":true}}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"response":{"success":true,"up_to_date":false,"version_is_listable":false,`+
			`"required_version":14189,"message":"Server version required: %s"}}`, current)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newChecker(t *testing.T, url string) *steam.VersionChecker {
	t.Helper()
	c, err := steam.NewVersionChecker(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestUpToDateCheck(t *testing.T) {
	ctx := context.Background()
	c := newChecker(t, fakeUpToDate(t, "1.41.8.9").URL)

	st, err := c.UpToDateCheck(ctx, 730, "1.41.8.9")
	if err != nil || !st.UpToDate || st.RequiredVersion != "" {
		t.Fatalf("current version: %+v, %v", st, err)
	}
	st, err = c.UpToDateCheck(ctx, 730, "1.41.8.8")
	if err != nil || st.UpToDate || st.RequiredVersion != "1.41.8.9" || st.Message != "Server version required: 1.41.8.9" {
		t.Fatalf("old version: %+v, %v", st, err)
	}
	// Steam refuses an unknown app: an error, not "outdated".
	if _, err := c.UpToDateCheck(ctx, 1, "1.41.8.9"); err == nil {
		t.Fatal("success false: want an error")
	}
}

func TestUpToDateCheckRequiredVersionFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"response":{"success":true,"up_to_date":false,"required_version":14189,"message":"Your server is out of date"}}`)
	}))
	defer srv.Close()
	st, err := newChecker(t, srv.URL).UpToDateCheck(context.Background(), 730, "1.41.8.8")
	if err != nil || st.UpToDate || st.RequiredVersion != "14189" {
		t.Fatalf("got %+v, %v", st, err)
	}
}

func TestUpToDateCheckErrors(t *testing.T) {
	ctx := context.Background()
	for name, h := range map[string]http.HandlerFunc{
		"503":       func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		"malformed": func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "<html>") },
		"empty":     func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{}`) },
	} {
		srv := httptest.NewServer(h)
		_, err := newChecker(t, srv.URL).UpToDateCheck(ctx, 730, "1.41.8.8")
		srv.Close()
		var se *steam.Error
		if !errors.As(err, &se) || se.Method != steam.MethodUpToDateCheck {
			t.Errorf("%s: want a *steam.Error of UpToDateCheck, got %v", name, err)
		}
	}
	// Steam unreachable (the LAN offline).
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if _, err := newChecker(t, url).UpToDateCheck(ctx, 730, "1.41.8.8"); !steam.IsRetryable(err) {
		t.Fatalf("unreachable: want a retryable error, got %v", err)
	}
	if _, err := steam.NewVersionChecker("ftp://example.org", nil); err == nil {
		t.Fatal("want an error for a non-HTTP base URL")
	}
}
