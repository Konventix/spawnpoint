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

// Package sidecar implements the containers Spawnpoint adds to a game server pod (spec §9): the
// rcon-init init container, which writes a random RCON password into the shared emptyDir, and the
// sidecar, which talks to the Agones SDK. The sidecar sends health pings, waits for the public IP
// the template controller publishes on the GameServer, hands it to cs2 through the shared dir,
// waits until the server answers RCON "status", stores the RCON password at the api role's
// internal endpoint (Secret "<gameserver>-rcon", never an annotation), publishes the address as a
// GameServer annotation and marks the GameServer Ready.
package sidecar

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	sdkpb "agones.dev/agones/pkg/sdk"
	"github.com/go-logr/logr"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/rcon"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/verifier"
)

// SDK is the part of the Agones Go SDK (agones.dev/agones/sdks/go) the sidecar uses. *sdk.SDK
// implements it; tests use a fake.
type SDK interface {
	Ready() error
	Health() error
	SetAnnotation(key, value string) error
	GameServer() (*sdkpb.GameServer, error)
}

// maxAuthFailures is how many rejected RCON logins the sidecar tolerates before it gives up.
// Source bans an address after sv_rcon_maxfailures failures.
const maxAuthFailures = 3

// sdkRetries bounds retries of the SetAnnotation and Ready calls to the local SDK server.
const sdkRetries = 5

// ErrNotReady means the server did not become ready; the sidecar stops its health pings so Agones
// marks the GameServer Unhealthy and the Fleet replaces it.
var ErrNotReady = errors.New("game server did not become ready")

// Options configure the sidecar.
type Options struct {
	// RCONAddress is the RCON address of the server in the same pod, normally 127.0.0.1:27015.
	RCONAddress string
	// PasswordFile holds the RCON password written by rcon-init.
	PasswordFile string
	// PublicIPFile is where the sidecar writes the public IP for cs2's entry.sh.
	PublicIPFile string
	// GamePort is the port players connect to, part of the published address. Zero means 27015.
	GamePort int
	// HealthInterval is the pause between Agones health pings. Zero means 5s.
	HealthInterval time.Duration
	// PollInterval is the pause between looks at the GameServer and RCON attempts. Zero means 2s.
	PollInterval time.Duration
	// ReadyTimeout bounds the wait for RCON once the public IP is known. Zero means 10m. The wait
	// for the IP itself has no bound: without an address no server helps (PoolExhausted).
	ReadyTimeout time.Duration
	// RCON tunes the client.
	RCON rcon.Options
}

func (o Options) withDefaults() Options {
	if o.GamePort == 0 {
		o.GamePort = 27015
	}
	if o.HealthInterval <= 0 {
		o.HealthInterval = 5 * time.Second
	}
	if o.PollInterval <= 0 {
		o.PollInterval = 2 * time.Second
	}
	if o.ReadyTimeout <= 0 {
		o.ReadyTimeout = 10 * time.Minute
	}
	return o
}

// Run runs the sidecar until ctx is done. It returns nil after a clean shutdown and an error if the
// server never became ready; the health pings stop when Run returns. The GameServer becomes Ready
// only after store accepted the RCON password. Neither the password nor SDK responses are logged.
// It logs to the logger in ctx.
func Run(ctx context.Context, sdk SDK, store PasswordStore, o Options) error {
	o = o.withDefaults()
	log := logr.FromContextOrDiscard(ctx)

	healthCtx, stopHealth := context.WithCancel(ctx)
	healthDone := make(chan struct{})
	go func() {
		defer close(healthDone)
		healthLoop(healthCtx, sdk, o.HealthInterval)
	}()
	defer func() { stopHealth(); <-healthDone }()

	gsName, ip, err := waitPublicIP(ctx, sdk, o.PollInterval)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(o.PublicIPFile, []byte(ip), 0o644); err != nil {
		return fmt.Errorf("write public IP: %w", err)
	}
	log.Info("Public IP known, handed to the game server", "ip", ip)

	password, err := ReadPassword(o.PasswordFile)
	if err != nil {
		return err
	}
	if err := waitRCON(ctx, o, password); err != nil {
		return err
	}

	// The store retries on its own until the API accepts the password; a rejection (another password
	// is stored for this GameServer) is final.
	if err := store.StorePassword(ctx, gsName, password); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: could not store the RCON password: %w", ErrNotReady, err)
	}

	address := net.JoinHostPort(ip, strconv.Itoa(o.GamePort))
	steps := []struct {
		what string
		call func() error
	}{
		{"set the public address annotation", func() error {
			return sdk.SetAnnotation(spawnpointv1alpha1.SDKKeyPublicAddress, address)
		}},
		{"mark the GameServer Ready", sdk.Ready},
	}
	for _, step := range steps {
		if err := retry(ctx, o.PollInterval, step.call); err != nil {
			return fmt.Errorf("%w: could not %s: %w", ErrNotReady, step.what, err)
		}
	}
	log.Info("GameServer marked Ready", "address", address)

	<-ctx.Done()
	return nil
}

// healthLoop pings the Agones health check until ctx is done.
func healthLoop(ctx context.Context, sdk SDK, interval time.Duration) {
	log := logr.FromContextOrDiscard(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	failures := 0
	for {
		if err := sdk.Health(); err != nil {
			failures++
			if failures == 1 || failures%12 == 0 {
				log.Info("Health ping failed", "failures", failures, "error", err.Error())
			}
		} else {
			failures = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// waitPublicIP polls the GameServer until the template controller has published the IP of its
// Service. It returns the GameServer's name and the IP.
func waitPublicIP(ctx context.Context, sdk SDK, interval time.Duration) (string, string, error) {
	log := logr.FromContextOrDiscard(ctx)
	for attempt := 1; ; attempt++ {
		gs, err := sdk.GameServer()
		switch {
		case err != nil:
			if attempt == 1 || attempt%30 == 0 {
				log.Info("Could not read the GameServer", "attempt", attempt, "error", err.Error())
			}
		default:
			value := strings.TrimSpace(gs.GetObjectMeta().GetAnnotations()[spawnpointv1alpha1.AnnotationPublicAddress])
			if ip := net.ParseIP(value); ip != nil && gs.GetObjectMeta().GetName() != "" {
				return gs.GetObjectMeta().GetName(), ip.String(), nil
			}
			if value != "" {
				log.Info("Ignoring invalid public address annotation", "value", value)
			}
			if attempt == 1 || attempt%30 == 0 {
				log.Info("Waiting for the public IP of the GameServer's Service", "attempt", attempt)
			}
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(interval):
		}
	}
}

// waitRCON retries an RCON login and "status" until the level runs: CS2 already answers RCON while
// it loads the map ("Server:  Inactive", "@ Current  :  levelload") and prints the
// "version : ..." line of "status" only once the level is up (real run 2026-10-05).
func waitRCON(ctx context.Context, o Options, password string) error {
	log := logr.FromContextOrDiscard(ctx)
	ctx, cancel := context.WithTimeout(ctx, o.ReadyTimeout)
	defer cancel()
	authFailures := 0
	var lastErr error
	for attempt := 1; ; attempt++ {
		out, err := status(ctx, o, password)
		switch {
		case err == nil && levelRunning(out):
			log.Info("Server answered RCON status with a running level", "attempt", attempt)
			return nil
		case err == nil && strings.TrimSpace(out) != "":
			lastErr = errors.New("RCON status answered, level not running yet")
		case err == nil:
			lastErr = errors.New("RCON status returned an empty response")
		case errors.Is(err, rcon.ErrAuthFailed):
			authFailures++
			lastErr = err
			if authFailures >= maxAuthFailures {
				return fmt.Errorf("%w: RCON login rejected %d times", ErrNotReady, authFailures)
			}
		default:
			lastErr = err
		}
		if attempt == 1 || attempt%15 == 0 {
			log.Info("Server not answering RCON yet", "attempt", attempt, "error", lastErr.Error())
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("%w: no RCON status answer within %s, last error: %w", ErrNotReady, o.ReadyTimeout, lastErr)
			}
			return ctx.Err()
		case <-time.After(o.PollInterval):
		}
	}
}

// levelRunning reports whether a CS2 "status" output shows a running level, i.e. carries the
// "version : x.y.z.w/..." line (same rule as the build verifier).
func levelRunning(out string) bool {
	v, _ := verifier.ParseVersion(out)
	return v != ""
}

func status(ctx context.Context, o Options, password string) (string, error) {
	c, err := rcon.Dial(ctx, o.RCONAddress, password, o.RCON)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	return c.Exec(ctx, "status")
}

func retry(ctx context.Context, interval time.Duration, call func() error) error {
	var err error
	for range sdkRetries {
		if err = call(); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
	return err
}

// passwordBytes is the length of the random RCON password before hex encoding (32 hex characters,
// like the verification password, safe for entry.sh's sed and eval).
const passwordBytes = 16

// WritePassword is rcon-init: it writes a random RCON password to path (mode 0600) unless the file
// already holds one, which happens when the pod's init phase runs again. It reports whether it
// wrote a new password.
func WritePassword(path string) (bool, error) {
	if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) != "" {
		return false, nil
	}
	b := make([]byte, passwordBytes)
	if _, err := rand.Read(b); err != nil {
		return false, err
	}
	if err := writeFileAtomic(path, []byte(hex.EncodeToString(b)), 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// ReadPassword reads the RCON password written by rcon-init.
func ReadPassword(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read RCON password: %w", err)
	}
	password := strings.TrimSpace(string(b))
	if password == "" {
		return "", fmt.Errorf("RCON password file %s is empty", path)
	}
	return password, nil
}

// writeFileAtomic writes data to a temporary file next to path and renames it, so readers polling
// for the file never see it half written.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
