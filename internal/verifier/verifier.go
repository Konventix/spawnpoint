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

// Package verifier implements the build-verifier role (spec §6.3 step 4): a container next to the
// CS2 test server that logs in over RCON on localhost, runs "version" and reports the result in its
// termination message, where the build controller picks it up.
package verifier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/rcon"
)

// PasswordEnv is the environment variable the verifier reads the RCON password from. The password
// never appears in flags, logs or the result.
const PasswordEnv = "SPAWNPOINT_RCON_PASSWORD"

// Limits of the result so it fits the 4 KiB termination message with room to spare.
const (
	maxRawLines = 6
	maxRawBytes = 1024
	maxErrBytes = 1024
	maxVersion  = 128
	// maxAuthFailures is how many rejected logins the verifier tolerates (the server may still be
	// starting) before it gives up. Source bans an address after sv_rcon_maxfailures failures.
	maxAuthFailures = 3
)

// Result is what the verifier writes to its termination message as JSON.
type Result struct {
	// Version is the version number parsed from the "version" output, e.g. "1.40.2.1".
	Version string `json:"version,omitempty"`
	// Raw holds the first lines of the "version" output.
	Raw string `json:"raw,omitempty"`
	// Error says why the verification failed. Empty on success.
	Error string `json:"error,omitempty"`
}

// ParseResult decodes a termination message written by the verifier.
func ParseResult(msg string) (Result, error) {
	var r Result
	if err := json.Unmarshal([]byte(strings.TrimSpace(msg)), &r); err != nil {
		return Result{}, fmt.Errorf("termination message is not a verifier result: %w", err)
	}
	return r, nil
}

var (
	// "Exe version 1.40.2.1 (csgo)": the line CS:GO printed for "version" (kept for older builds).
	exeVersionRE = regexp.MustCompile(`(?im)^\s*exe\s+version\s+([0-9]+(?:\.[0-9]+)+)`)
	// "version  : 1.41.0.9/14109 9842 secure  public": the line in CS2's "status" output. CS2 has no
	// "version" command (it answers "Unknown command 'version'!", seen on the real cluster
	// 2026-10-05), so the verifier falls back to "status".
	statusVersionRE = regexp.MustCompile(`(?im)^\s*version\s*:\s*([0-9]+(?:\.[0-9]+)+)`)
	// Fallback: any dotted version number after the word "version".
	anyVersionRE = regexp.MustCompile(`(?i)\bversion\b[^0-9\n]*([0-9]+(?:\.[0-9]+)+)`)
)

// ParseVersion extracts the version number and the first lines from the output of the RCON
// "version" command. version is empty if the output holds no recognisable version number.
func ParseVersion(out string) (version, raw string) {
	var lines []string
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines = append(lines, line)
		if len(lines) == maxRawLines {
			break
		}
	}
	raw = truncate(strings.Join(lines, "\n"), maxRawBytes)
	if m := exeVersionRE.FindStringSubmatch(out); m != nil {
		return truncate(m[1], maxVersion), raw
	}
	if m := statusVersionRE.FindStringSubmatch(out); m != nil {
		return truncate(m[1], maxVersion), raw
	}
	if m := anyVersionRE.FindStringSubmatch(out); m != nil {
		return truncate(m[1], maxVersion), raw
	}
	return "", raw
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// Options configure a verification run.
type Options struct {
	// Address is the RCON address of the server, normally 127.0.0.1:27015 in the same pod.
	Address string
	// Password is the RCON password.
	Password string
	// Timeout bounds the whole run, including waiting for the server to start.
	Timeout time.Duration
	// RetryInterval is the pause between attempts. Zero means 2s.
	RetryInterval time.Duration
	// RCON tunes the client.
	RCON rcon.Options
}

// Run connects to the server, retrying until it answers or the timeout expires, and runs
// "version", falling back to "status" when "version" yields no version number (CS2). It never returns the password in the result or logs.
// It logs to the logger in ctx.
func Run(ctx context.Context, o Options) Result {
	log := logr.FromContextOrDiscard(ctx)
	if o.Password == "" {
		return Result{Error: "no RCON password given (" + PasswordEnv + " is empty)"}
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	retry := o.RetryInterval
	if retry <= 0 {
		retry = 2 * time.Second
	}

	authFailures := 0
	var lastErr error
	var lastRaw string
	for attempt := 1; ; attempt++ {
		out, err := attemptVersion(ctx, o)
		switch {
		case err == nil:
			version, raw := ParseVersion(out)
			if version != "" {
				log.Info("Server answered RCON version", "version", version, "attempt", attempt)
				return Result{Version: version, Raw: raw}
			}
			// The server answered, but not with a version yet: CS2 answers RCON while it still
			// loads the map ("Server:  Inactive", "@ Current  :  levelload") and only prints the
			// version line of "status" once the level runs (real run 2026-10-05). Keep trying until
			// the deadline; the last answer goes into the result.
			lastRaw = raw
			if raw != "" {
				lastErr = errors.New("RCON answered without a recognisable version number yet")
			} else {
				lastErr = errors.New("RCON version returned an empty response")
			}
		case errors.Is(err, rcon.ErrAuthFailed):
			authFailures++
			lastErr = err
			if authFailures >= maxAuthFailures {
				return Result{Error: fmt.Sprintf("RCON login rejected %d times", authFailures)}
			}
		default:
			lastErr = err
		}
		if attempt == 1 || attempt%15 == 0 {
			log.Info("Server not answering yet", "attempt", attempt, "error", lastErr.Error())
		}
		select {
		case <-ctx.Done():
			return Result{Raw: lastRaw, Error: truncate(fmt.Sprintf("no RCON version answer within %s after %d attempts, last error: %v",
				o.Timeout, attempt, lastErr), maxErrBytes)}
		case <-time.After(retry):
		}
	}
}

func attemptVersion(ctx context.Context, o Options) (string, error) {
	c, err := rcon.Dial(ctx, o.Address, o.Password, o.RCON)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	out, err := c.Exec(ctx, "version")
	if err != nil {
		return "", err
	}
	if v, _ := ParseVersion(out); v != "" {
		return out, nil
	}
	// CS2 has no "version" command; its "status" output carries a "version : x.y.z.w/..." line.
	return c.Exec(ctx, "status")
}

// WriteResult writes r as JSON to path (the termination message file) and to stdout. A failure to
// write the file is returned, the controller then sees no result and fails the build with the
// container's exit code.
func WriteResult(path string, r Result) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	if path == "" {
		return nil
	}
	return os.WriteFile(path, b, 0o644) //nolint:gosec // the termination log is read by the kubelet
}
