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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-logr/logr"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/rcon"
)

// FakeServerOptions configure the fake CS2 server (role fake-cs2, kind and tests only).
type FakeServerOptions struct {
	// Listen is the TCP address for RCON, e.g. ":27015".
	Listen string
	// Password is the RCON password.
	Password string
	// PasswordFile, if Password is empty, is a file holding the RCON password (written by
	// rcon-init in a fleet pod, spec §9).
	PasswordFile string
	// InstallDir is where the game volume is mounted. The fake reads the installed buildid from
	// the app manifest there, which proves the test pod got a clone of the right snapshot.
	InstallDir string
	// AppID is the Steam app ID of the app manifest.
	AppID int
	// SteamTokenFile, if set, is the GSLT written by token-claim (spec §9). The fake refuses to
	// start without it, like entry.sh with SPAWNPOINT_STEAM_TOKEN=required, and reports its SHA-256
	// in the answer to "version", so a smoke test can compare it without the token in any log.
	SteamTokenFile string
}

// SteamTokenHashPrefix starts the line of the fake's "version" answer with the token's SHA-256.
const SteamTokenHashPrefix = "SteamTokenSHA256: "

var buildIDRE = regexp.MustCompile(`"buildid"\s+"([0-9]+)"`)

// FakeVersionOutput is what the fake server answers to "version": the layout of CS2's output,
// with the installed buildid as last part of the version number.
func FakeVersionOutput(buildID string) string {
	return fmt.Sprintf("Protocol version 14000 [1000/1000]\nExe version 1.0.0.%s (csgo)\nExe build: 00:00:00 Jan  1 2026 (1) (730)\n", buildID)
}

// FakeStatusOutput is what the fake server answers to "status": a shortened CS2 status with the
// map line the sidecar's readiness check sees on a real server.
func FakeStatusOutput(buildID string) string {
	return fmt.Sprintf("Server:  Running [0.0.0.0:27015]\nversion : 1.0.0.%s/14000 secure\n"+
		"spawngroup(  1)  : SV:  [1: de_dust2 | main lump | mapload]\n", buildID)
}

// RunFakeServer serves RCON like a started CS2 server until ctx is done. It fails at once if the
// game volume holds no app manifest, like a real server without game files would.
// It logs to the logger in ctx.
func RunFakeServer(ctx context.Context, o FakeServerOptions) error {
	log := logr.FromContextOrDiscard(ctx)
	if o.Password == "" && o.PasswordFile != "" {
		b, err := os.ReadFile(o.PasswordFile)
		if err != nil {
			return fmt.Errorf("read RCON password: %w", err)
		}
		o.Password = strings.TrimSpace(string(b))
	}
	if o.Password == "" {
		return errors.New("no RCON password given")
	}
	manifest := filepath.Join(o.InstallDir, "steamapps", "appmanifest_"+strconv.Itoa(o.AppID)+".acf")
	b, err := os.ReadFile(manifest)
	if err != nil {
		return fmt.Errorf("no game files: %w", err)
	}
	m := buildIDRE.FindSubmatch(b)
	if m == nil {
		return fmt.Errorf("no buildid in %s", manifest)
	}
	buildID := string(m[1])
	out := FakeVersionOutput(buildID)
	if o.SteamTokenFile != "" {
		tok, err := os.ReadFile(o.SteamTokenFile)
		if err != nil || strings.TrimSpace(string(tok)) == "" {
			return errors.New("no Steam game server login token in " + o.SteamTokenFile)
		}
		sum := sha256.Sum256([]byte(strings.TrimSpace(string(tok))))
		out += SteamTokenHashPrefix + hex.EncodeToString(sum[:]) + "\n"
		log.Info("Steam game server login token present", "file", o.SteamTokenFile)
	}
	statusOut := FakeStatusOutput(buildID)

	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", o.Listen)
	if err != nil {
		return err
	}
	s := &rcon.Server{Password: o.Password, Handler: func(cmd string) string {
		switch cmd {
		case "version":
			return out
		case "status":
			return statusOut
		}
		return "Unknown command '" + cmd + "'\n"
	}}
	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()
	log.Info("Fake CS2 server listening", "address", l.Addr().String(), "buildid", buildID)
	if err := s.Serve(l); !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}
