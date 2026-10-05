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

package verifier

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/rcon"
)

const (
	testPassword   = "0123456789abcdef"
	unknownVersion = "Unknown command 'version'!"
)

func TestParseVersion(t *testing.T) {
	for _, tc := range []struct {
		name, out, version, raw string
	}{
		{
			name: "cs2",
			out: "Protocol version 14062 [1460/1460]\nExe version 1.40.2.1 (csgo)\n" +
				"Exe build: 15:44:32 Jun  3 2024 (9842) (730)\nGC Connection: Connected\n",
			version: "1.40.2.1",
			raw: "Protocol version 14062 [1460/1460]\nExe version 1.40.2.1 (csgo)\n" +
				"Exe build: 15:44:32 Jun  3 2024 (9842) (730)\nGC Connection: Connected",
		},
		{
			name:    "fallback to any dotted version",
			out:     "\r\n  Server version: 2.0.13 (csgo)\r\n",
			version: "2.0.13",
			raw:     "Server version: 2.0.13 (csgo)",
		},
		{
			name: "cs2 status line",
			out: "Server:  Running [0.0.0.0:27015]\nClient:  Disconnected\nhostname : sxcs\n" +
				"version  : 1.41.0.9/14109 9842 secure  public\nos/type  : Linux dedicated\n",
			version: "1.41.0.9",
			raw: "Server:  Running [0.0.0.0:27015]\nClient:  Disconnected\nhostname : sxcs\n" +
				"version  : 1.41.0.9/14109 9842 secure  public\nos/type  : Linux dedicated",
		},
		{
			name: "protocol number alone is no version",
			out:  "Protocol version 14062 [1460/1460]\n",
			raw:  "Protocol version 14062 [1460/1460]",
		},
		{
			name: "unknown command",
			out:  unknownVersion + "\n",
			raw:  unknownVersion,
		},
		{name: "empty"},
		{
			name:    "first lines only",
			out:     "Exe version 1.2.3 (csgo)\n" + strings.Repeat("x\n", 20),
			version: "1.2.3",
			raw:     "Exe version 1.2.3 (csgo)\nx\nx\nx\nx\nx",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version, raw := ParseVersion(tc.out)
			if version != tc.version || raw != tc.raw {
				t.Fatalf("ParseVersion() = %q, %q; want %q, %q", version, raw, tc.version, tc.raw)
			}
		})
	}
}

func TestParseVersionBoundsRaw(t *testing.T) {
	_, raw := ParseVersion(strings.Repeat("y", 5000))
	if len(raw) != maxRawBytes {
		t.Fatalf("raw has %d bytes", len(raw))
	}
}

func TestResultRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	in := Result{Version: "1.40.2.1", Raw: "Exe version 1.40.2.1 (csgo)"}
	if err := WriteResult(path, in); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ParseResult(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Fatalf("got %+v, want %+v", out, in)
	}
	if _, err := ParseResult("Error: something else"); err == nil {
		t.Fatal("non-JSON message accepted")
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func TestRunWaitsForTheServer(t *testing.T) {
	addr := freeAddr(t)
	s := &rcon.Server{Password: testPassword, Handler: func(string) string { return FakeVersionOutput("42") }}
	t.Cleanup(func() { _ = s.Close() })
	// The server comes up only after the verifier's first attempts failed.
	go func() {
		time.Sleep(300 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		_ = s.Serve(l)
	}()
	r := Run(context.Background(), Options{
		Address: addr, Password: testPassword, Timeout: 10 * time.Second, RetryInterval: 50 * time.Millisecond,
	})
	if r.Error != "" || r.Version != "1.0.0.42" {
		t.Fatalf("got %+v", r)
	}
	if !strings.Contains(r.Raw, "Exe version 1.0.0.42") {
		t.Fatalf("raw = %q", r.Raw)
	}
}

func TestRunTimeout(t *testing.T) {
	r := Run(context.Background(), Options{
		Address: freeAddr(t), Password: testPassword, Timeout: 300 * time.Millisecond, RetryInterval: 50 * time.Millisecond,
	})
	if r.Version != "" || !strings.Contains(r.Error, "no RCON version answer within 300ms") {
		t.Fatalf("got %+v", r)
	}
}

func startFake(t *testing.T, s *rcon.Server) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { _ = s.Close() })
	return l.Addr().String()
}

func TestRunWrongPassword(t *testing.T) {
	addr := startFake(t, &rcon.Server{Password: "other"})
	r := Run(context.Background(), Options{
		Address: addr, Password: testPassword, Timeout: 10 * time.Second, RetryInterval: 10 * time.Millisecond,
	})
	if r.Error != "RCON login rejected 3 times" {
		t.Fatalf("got %+v", r)
	}
	if strings.Contains(r.Error+r.Raw, testPassword) {
		t.Fatal("password in result")
	}
}

func TestRunUnrecognisedOutput(t *testing.T) {
	addr := startFake(t, &rcon.Server{Password: testPassword, Handler: func(string) string { return unknownVersion }})
	r := Run(context.Background(), Options{Address: addr, Password: testPassword, Timeout: 2 * time.Second,
		RetryInterval: 100 * time.Millisecond})
	if r.Version != "" || r.Error == "" || r.Raw != unknownVersion {
		t.Fatalf("got %+v", r)
	}
}

// TestRunWaitsForTheLevel mirrors real CS2 (2026-10-05): RCON answers while the map still loads,
// and "status" has no version line until the level runs.
func TestRunWaitsForTheLevel(t *testing.T) {
	loading := "Server:  Inactive\nClient:  Disconnected\n----- Status -----\nQueued   :  game\n@ Current  :  levelload\n"
	ready := "Server:  Running [0.0.0.0:27015]\nversion  : 1.41.0.9/14109 9842 secure  public\n"
	var calls atomic.Int32
	addr := startFake(t, &rcon.Server{Password: testPassword, Handler: func(cmd string) string {
		if cmd != "status" {
			return unknownVersion
		}
		if calls.Add(1) < 3 {
			return loading
		}
		return ready
	}})
	r := Run(context.Background(), Options{Address: addr, Password: testPassword, Timeout: 10 * time.Second,
		RetryInterval: 50 * time.Millisecond})
	if r.Version != "1.41.0.9" || r.Error != "" {
		t.Fatalf("got %+v", r)
	}
}

// TestRunFallsBackToStatus mirrors real CS2 (2026-10-05): "version" is an unknown command, the
// version is in the "status" output.
func TestRunFallsBackToStatus(t *testing.T) {
	status := "Server:  Running [0.0.0.0:27015]\nversion  : 1.41.0.9/14109 9842 secure  public\n"
	addr := startFake(t, &rcon.Server{Password: testPassword, Handler: func(cmd string) string {
		if cmd == "status" {
			return status
		}
		return unknownVersion
	}})
	r := Run(context.Background(), Options{Address: addr, Password: testPassword, Timeout: 10 * time.Second})
	if r.Version != "1.41.0.9" || r.Error != "" {
		t.Fatalf("got %+v", r)
	}
}

func TestRunWithoutPassword(t *testing.T) {
	r := Run(context.Background(), Options{Address: "127.0.0.1:1", Timeout: time.Second})
	if r.Error == "" {
		t.Fatal("ran without a password")
	}
}

func TestFakeServer(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := FakeServerOptions{Listen: freeAddr(t), Password: testPassword, InstallDir: dir, AppID: 730}

	if err := RunFakeServer(ctx, opts); err == nil {
		t.Fatal("fake server started without game files")
	}

	if err := os.MkdirAll(filepath.Join(dir, "steamapps"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "\"AppState\"\n{\n\t\"appid\"\t\t\"730\"\n\t\"buildid\"\t\t\"20412345\"\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "steamapps", "appmanifest_730.acf"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- RunFakeServer(ctx, opts) }()
	r := Run(ctx, Options{
		Address: opts.Listen, Password: testPassword, Timeout: 10 * time.Second, RetryInterval: 50 * time.Millisecond,
	})
	if r.Version != "1.0.0.20412345" {
		t.Fatalf("got %+v", r)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("fake server: %v", err)
	}
}

func TestFakeServerPasswordFileAndStatus(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "steamapps"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "\"AppState\"\n{\n\t\"buildid\"\t\t\"777\"\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "steamapps", "appmanifest_730.acf"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	pwFile := filepath.Join(dir, "rcon_password")
	if err := os.WriteFile(pwFile, []byte(testPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := FakeServerOptions{Listen: freeAddr(t), PasswordFile: pwFile, InstallDir: dir, AppID: 730}
	done := make(chan error, 1)
	go func() { done <- RunFakeServer(ctx, opts) }()

	var out string
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := rcon.Dial(ctx, opts.Listen, testPassword, rcon.Options{})
		if err == nil {
			out, err = c.Exec(ctx, "status")
			_ = c.Close()
		}
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake server not answering: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(out, "de_dust2") || !strings.Contains(out, "1.0.0.777") {
		t.Fatalf("status = %q", out)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("fake server: %v", err)
	}
}
