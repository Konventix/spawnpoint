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
	"context"
	"errors"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdkpb "agones.dev/agones/pkg/sdk"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/rcon"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/verifier"
)

// fakeSDK records what the sidecar does with the Agones SDK. The template controller's
// annotation is set with setAddress.
type fakeSDK struct {
	mu          sync.Mutex
	annotations map[string]string
	ready       int
	health      int
	readyErr    error
}

func newFakeSDK() *fakeSDK { return &fakeSDK{annotations: map[string]string{}} }

func (f *fakeSDK) Ready() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readyErr != nil {
		return f.readyErr
	}
	f.ready++
	return nil
}

func (f *fakeSDK) Health() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.health++
	return nil
}

func (f *fakeSDK) SetAnnotation(key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.annotations[spawnpointv1alpha1.SDKAnnotationPrefix+key] = value
	return nil
}

func (f *fakeSDK) GameServer() (*sdkpb.GameServer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &sdkpb.GameServer{ObjectMeta: &sdkpb.GameServer_ObjectMeta{
		Name: "gs-1", Annotations: maps.Clone(f.annotations),
	}}, nil
}

func (f *fakeSDK) setAddress(ip string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.annotations[spawnpointv1alpha1.AnnotationPublicAddress] = ip
}

func (f *fakeSDK) state() (ready, health int, annotations map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready, f.health, maps.Clone(f.annotations)
}

// fakeStore records the stored passwords. Until release is closed it blocks like an internal API
// that is not reachable yet; err makes it reject the password.
type fakeStore struct {
	mu      sync.Mutex
	stored  map[string]string
	calls   int
	readyAt int // Ready calls of the SDK when the password was stored
	sdk     *fakeSDK
	release chan struct{}
	err     error
}

func newFakeStore(sdk *fakeSDK) *fakeStore {
	release := make(chan struct{})
	close(release)
	return &fakeStore{stored: map[string]string{}, sdk: sdk, release: release, readyAt: -1}
}

func (f *fakeStore) StorePassword(ctx context.Context, gameServer, password string) error {
	f.mu.Lock()
	f.calls++
	release := f.release
	f.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-release:
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.stored[gameServer] = password
	f.readyAt, _, _ = f.sdk.state()
	return nil
}

func (f *fakeStore) get(gameServer string) (string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stored[gameServer], f.readyAt
}

// assertNoPasswordAnnotation checks that no GameServer annotation holds the password (spec §19:
// the RCON password is never an annotation).
func assertNoPasswordAnnotation(t *testing.T, sdk *fakeSDK, password string) {
	t.Helper()
	_, _, ann := sdk.state()
	for k, v := range ann {
		if strings.Contains(v, password) {
			t.Errorf("annotation %s holds the RCON password", k)
		}
	}
	if _, ok := ann[spawnpointv1alpha1.AnnotationRCONPassword]; ok {
		t.Errorf("legacy annotation %s is set", spawnpointv1alpha1.AnnotationRCONPassword)
	}
}

// startServer runs the in-repo fake RCON server with the fake CS2 status output.
func startServer(t *testing.T, password string, handler func(string) string) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &rcon.Server{Password: password, Handler: handler}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { _ = s.Close() })
	return l.Addr().String()
}

func statusHandler(cmd string) string {
	if cmd == "status" {
		return verifier.FakeStatusOutput("42")
	}
	return ""
}

func testOptions(t *testing.T, addr string) Options {
	t.Helper()
	dir := t.TempDir()
	return Options{
		RCONAddress:    addr,
		PasswordFile:   filepath.Join(dir, "rcon_password"),
		PublicIPFile:   filepath.Join(dir, "public_ip"),
		HealthInterval: 10 * time.Millisecond,
		PollInterval:   10 * time.Millisecond,
		ReadyTimeout:   2 * time.Second,
		RCON:           rcon.Options{IOTimeout: time.Second, IdleTimeout: 50 * time.Millisecond},
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunMarksReadyAfterIPAndRCON(t *testing.T) {
	sdk := newFakeSDK()
	var mu sync.Mutex
	serverUp := false
	o := testOptions(t, "")
	if _, err := WritePassword(o.PasswordFile); err != nil {
		t.Fatal(err)
	}
	password, err := ReadPassword(o.PasswordFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(password) != 32 {
		t.Fatalf("password has %d characters, want 32", len(password))
	}
	// The server answers only once it is "up", like CS2 before the map is loaded.
	o.RCONAddress = startServer(t, password, func(cmd string) string {
		mu.Lock()
		defer mu.Unlock()
		if !serverUp {
			return ""
		}
		return statusHandler(cmd)
	})

	store := newFakeStore(sdk)
	release := make(chan struct{})
	store.release = release

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, sdk, store, o) }()

	eventually(t, "health pings before the IP is known", func() bool {
		_, health, _ := sdk.state()
		return health >= 3
	})
	if _, err := os.Stat(o.PublicIPFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("public IP file written before the address was published: %v", err)
	}

	sdk.setAddress("10.99.142.111")
	eventually(t, "the public IP file", func() bool {
		b, err := os.ReadFile(o.PublicIPFile)
		return err == nil && string(b) == "10.99.142.111"
	})
	time.Sleep(100 * time.Millisecond)
	if ready, _, _ := sdk.state(); ready != 0 {
		t.Fatal("Ready before the server answered RCON status")
	}

	mu.Lock()
	serverUp = true
	mu.Unlock()
	eventually(t, "the sidecar storing the password", func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.calls == 1
	})
	time.Sleep(100 * time.Millisecond)
	if ready, _, _ := sdk.state(); ready != 0 {
		t.Fatal("Ready before the internal API stored the password")
	}
	close(release)
	eventually(t, "Ready", func() bool {
		ready, _, _ := sdk.state()
		return ready == 1
	})
	got, readyAt := store.get("gs-1")
	if got != password {
		t.Errorf("stored password is not the password from the file")
	}
	if readyAt != 0 {
		t.Errorf("password stored after Ready")
	}
	assertNoPasswordAnnotation(t, sdk, password)
	_, _, ann := sdk.state()
	if got := ann[spawnpointv1alpha1.AnnotationSDKPublicAddress]; got != "10.99.142.111:27015" {
		t.Errorf("public address annotation = %q", got)
	}

	_, before, _ := sdk.state()
	eventually(t, "health pings after Ready", func() bool {
		_, health, _ := sdk.state()
		return health > before+2
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v after a clean shutdown", err)
	}
}

func TestRunGivesUpWhenRCONNeverAnswers(t *testing.T) {
	sdk := newFakeSDK()
	sdk.setAddress("10.99.142.112")
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close() // nothing listens: connection refused
	o := testOptions(t, addr)
	o.ReadyTimeout = 200 * time.Millisecond
	if _, err := WritePassword(o.PasswordFile); err != nil {
		t.Fatal(err)
	}
	store := newFakeStore(sdk)
	err = Run(context.Background(), sdk, store, o)
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("Run = %v, want ErrNotReady", err)
	}
	if ready, _, _ := sdk.state(); ready != 0 {
		t.Fatal("Ready although the server never answered")
	}
	if store.calls != 0 {
		t.Fatal("password stored although the server never answered")
	}
	_, health, _ := sdk.state()
	time.Sleep(50 * time.Millisecond)
	if _, after, _ := sdk.state(); after != health {
		t.Fatal("health pings continue after Run returned")
	}
}

// TestRunNotReadyWhileLevelLoads mirrors real CS2 (2026-10-05): RCON answers "status" while the map
// still loads, without a version line. That must not mark the GameServer Ready.
func TestRunNotReadyWhileLevelLoads(t *testing.T) {
	sdk := newFakeSDK()
	sdk.setAddress("10.99.142.112")
	loading := "Server:  Inactive\nClient:  Disconnected\n----- Status -----\nQueued   :  game\n@ Current  :  levelload\n"
	o := testOptions(t, "")
	if _, err := WritePassword(o.PasswordFile); err != nil {
		t.Fatal(err)
	}
	password, err := ReadPassword(o.PasswordFile)
	if err != nil {
		t.Fatal(err)
	}
	o.RCONAddress = startServer(t, password, func(string) string { return loading })
	o.ReadyTimeout = 300 * time.Millisecond
	if err := Run(context.Background(), sdk, newFakeStore(sdk), o); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Run = %v, want ErrNotReady", err)
	}
	if ready, _, _ := sdk.state(); ready != 0 {
		t.Fatal("Ready while the level was still loading")
	}
}

func TestRunGivesUpOnRejectedPassword(t *testing.T) {
	sdk := newFakeSDK()
	sdk.setAddress("10.99.142.113")
	o := testOptions(t, startServer(t, "other-password", statusHandler))
	if _, err := WritePassword(o.PasswordFile); err != nil {
		t.Fatal(err)
	}
	store := newFakeStore(sdk)
	err := Run(context.Background(), sdk, store, o)
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("Run = %v, want ErrNotReady", err)
	}
	if store.calls != 0 {
		t.Fatal("password stored although the server rejected it")
	}
	password, _ := ReadPassword(o.PasswordFile)
	assertNoPasswordAnnotation(t, sdk, password)
}

// A password the internal API rejects for good (409: another one is stored) keeps the GameServer
// from becoming Ready; the health pings stop and the Fleet replaces it.
func TestRunNotReadyWhenStoreRejects(t *testing.T) {
	sdk := newFakeSDK()
	sdk.setAddress("10.99.142.115")
	o := testOptions(t, "")
	if _, err := WritePassword(o.PasswordFile); err != nil {
		t.Fatal(err)
	}
	password, _ := ReadPassword(o.PasswordFile)
	o.RCONAddress = startServer(t, password, statusHandler)
	store := newFakeStore(sdk)
	store.err = ErrPasswordRejected
	err := Run(context.Background(), sdk, store, o)
	if !errors.Is(err, ErrNotReady) || !errors.Is(err, ErrPasswordRejected) {
		t.Fatalf("Run = %v, want ErrNotReady wrapping ErrPasswordRejected", err)
	}
	ready, _, ann := sdk.state()
	if ready != 0 {
		t.Fatal("Ready although the password was not stored")
	}
	if _, ok := ann[spawnpointv1alpha1.AnnotationSDKPublicAddress]; ok {
		t.Fatal("address published although the password was not stored")
	}
	assertNoPasswordAnnotation(t, sdk, password)
}

func TestRunIgnoresInvalidAddress(t *testing.T) {
	sdk := newFakeSDK()
	sdk.setAddress("not-an-ip")
	o := testOptions(t, "127.0.0.1:1")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := Run(ctx, sdk, newFakeStore(sdk), o); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run = %v, want to wait until the context ends", err)
	}
	if _, err := os.Stat(o.PublicIPFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("public IP file written for an invalid address")
	}
}

func TestRunFailsWhenReadyFails(t *testing.T) {
	sdk := newFakeSDK()
	sdk.readyErr = errors.New("sdk server gone")
	sdk.setAddress("10.99.142.114")
	o := testOptions(t, "")
	if _, err := WritePassword(o.PasswordFile); err != nil {
		t.Fatal(err)
	}
	password, _ := ReadPassword(o.PasswordFile)
	o.RCONAddress = startServer(t, password, statusHandler)
	if err := Run(context.Background(), sdk, newFakeStore(sdk), o); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Run = %v, want ErrNotReady", err)
	}
}

func TestWritePasswordKeepsAnExistingPassword(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rcon_password")
	created, err := WritePassword(path)
	if err != nil || !created {
		t.Fatalf("WritePassword = %v, %v", created, err)
	}
	first, _ := ReadPassword(path)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", info.Mode().Perm())
	}
	created, err = WritePassword(path)
	if err != nil || created {
		t.Fatalf("second WritePassword = %v, %v", created, err)
	}
	if second, _ := ReadPassword(path); second != first {
		t.Error("password changed on the second run")
	}
}

func TestReadPasswordRejectsEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rcon_password")
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPassword(path); err == nil {
		t.Fatal("empty password accepted")
	}
}
