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

package controller

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

func TestBuildJobName(t *testing.T) {
	if got := buildJobName("cs2-20412345"); got != "cs2-20412345-build" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("a", 47) + "." + strings.Repeat("b", 40)
	got := buildJobName(long)
	if len(got) > validation.LabelValueMaxLength {
		t.Fatalf("name %q longer than %d", got, validation.LabelValueMaxLength)
	}
	if errs := validation.IsDNS1123Subdomain(got); len(errs) > 0 {
		t.Fatalf("name %q invalid: %v", got, errs)
	}
	if errs := validation.IsValidLabelValue(got); len(errs) > 0 {
		t.Fatalf("name %q is no label value: %v", got, errs)
	}
	if buildJobName(long) != got {
		t.Fatal("name not deterministic")
	}
	if buildJobName(long+"c") == got {
		t.Fatal("different names collide")
	}
}

func TestParseTolerations(t *testing.T) {
	got, err := ParseTolerations("sxcs.de/workload=gameserver:NoSchedule, dedicated:NoExecute,foo")
	if err != nil {
		t.Fatal(err)
	}
	want := []corev1.Toleration{
		{Key: testWorkloadKey, Operator: corev1.TolerationOpEqual, Value: testWorkload, Effect: corev1.TaintEffectNoSchedule},
		{Key: "dedicated", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
		{Key: "foo", Operator: corev1.TolerationOpExists},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("toleration %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
	if got, err := ParseTolerations(""); err != nil || got != nil {
		t.Fatalf("empty: %v %v", got, err)
	}
	for _, bad := range []string{"=x:NoSchedule", "a=b:Sometimes", "bad key:NoSchedule"} {
		if _, err := ParseTolerations(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestParseNodeSelector(t *testing.T) {
	got, err := ParseNodeSelector("sxcs.de/workload=gameserver,zone=a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[testWorkloadKey] != testWorkload || got["zone"] != "a" {
		t.Fatalf("got %v", got)
	}
	if got, err := ParseNodeSelector(" "); err != nil || got != nil {
		t.Fatalf("empty: %v %v", got, err)
	}
	for _, bad := range []string{"novalue", "=x", "k=bad value"} {
		if _, err := ParseNodeSelector(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestBuildConfigValidate(t *testing.T) {
	ok := BuildConfig{GoldenPVC: "g", VolumeSnapshotClass: "c", SteamCMDImage: DefaultSteamCMDImage,
		JobDeadline: time.Hour, SnapshotTimeout: time.Minute,
		CS2Image: DefaultCS2Image, SpawnpointImage: "registry.sxcs.de/spawnpoint/spawnpoint:sha-1234abcd",
		VerifyStorageClass: DefaultVerifyStorageClass, VerifyTimeout: time.Minute,
		VerifyCPU: resource.MustParse(DefaultVerifyCPU), VerifyMemory: resource.MustParse(DefaultVerifyMemory),
		BuildCPURequest:    resource.MustParse(DefaultBuildCPURequest),
		BuildMemoryRequest: resource.MustParse(DefaultBuildMemoryRequest),
		BuildMemoryLimit:   resource.MustParse(DefaultBuildMemoryLimit)}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*BuildConfig){
		"steamcmd :latest":   func(c *BuildConfig) { c.SteamCMDImage = "joedwards32/cs2:latest" },
		"cs2 :latest":        func(c *BuildConfig) { c.CS2Image = "joedwards32/cs2:latest" },
		"no spawnpoint":      func(c *BuildConfig) { c.SpawnpointImage = "" },
		"spawnpoint :latest": func(c *BuildConfig) { c.SpawnpointImage = "spawnpoint:latest" },
		"no storage class":   func(c *BuildConfig) { c.VerifyStorageClass = "" },
		"no verify timeout":  func(c *BuildConfig) { c.VerifyTimeout = 0 },
		"no cpu":             func(c *BuildConfig) { c.VerifyCPU = resource.Quantity{} },
		"no memory":          func(c *BuildConfig) { c.VerifyMemory = resource.Quantity{} },
		"no build cpu":       func(c *BuildConfig) { c.BuildCPURequest = resource.Quantity{} },
		"no build memory":    func(c *BuildConfig) { c.BuildMemoryRequest = resource.Quantity{} },
		"build mem limit < request": func(c *BuildConfig) {
			c.BuildMemoryLimit = resource.MustParse("512Mi")
		},
		"build cpu limit < request": func(c *BuildConfig) {
			c.BuildCPULimit = resource.MustParse("100m")
		},
	} {
		bad := ok
		mutate(&bad)
		if err := bad.Validate(); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if err := (BuildConfig{}).Validate(); err == nil {
		t.Fatal("want error for empty config")
	}
}

// TestBuildScript runs the build container's script with a fake download step, the way the kind
// smoke test does, and checks exit codes and termination messages.
func TestBuildScript(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	fakeDownload := func(buildID string) string {
		return `mkdir -p "$SPAWNPOINT_INSTALL_DIR/steamapps"
printf '"AppState"\n{\n\t"appid"\t\t"%s"\n\t"buildid"\t\t"%s"\n}\n' "$SPAWNPOINT_APP_ID" "` + buildID + `" \
  > "$SPAWNPOINT_INSTALL_DIR/steamapps/appmanifest_$SPAWNPOINT_APP_ID.acf"`
	}
	tests := []struct {
		name     string
		download string
		wantCode int
		wantMsg  string
	}{
		{name: "match", download: fakeDownload("123"), wantCode: 0, wantMsg: "buildid 123 installed"},
		{name: "mismatch", download: fakeDownload("124"), wantCode: exitBuildIDMismatch,
			wantMsg: "installed buildid 124 does not match requested buildid 123"},
		{name: "no manifest", download: "true", wantCode: 1, wantMsg: "not found after download"},
		{name: "download fails", download: "echo boom; false; echo not reached", wantCode: 1,
			wantMsg: "download step failed with exit code 1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			termLog := filepath.Join(dir, "termination-log")
			cmd := exec.Command("sh", "-c", buildScript(tc.download))
			cmd.Env = append(os.Environ(),
				"SPAWNPOINT_APP_ID=730", "SPAWNPOINT_BRANCH=public", "SPAWNPOINT_BUILD_ID=123",
				"SPAWNPOINT_INSTALL_DIR="+filepath.Join(dir, "game"), "SPAWNPOINT_TERMINATION_LOG="+termLog)
			out, err := cmd.CombinedOutput()
			code := 0
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				code = exitErr.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != tc.wantCode {
				t.Fatalf("exit code %d, want %d; output:\n%s", code, tc.wantCode, out)
			}
			msg, err := os.ReadFile(termLog)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(msg), tc.wantMsg) {
				t.Fatalf("termination message %q does not contain %q", msg, tc.wantMsg)
			}
			if strings.Contains(string(out), "not reached") {
				t.Fatal("download step did not stop at the first error")
			}
		})
	}
}

const (
	modeDeltaOK   = "delta-ok"
	modeDeltaFail = "delta-fail"
	calledDelta   = "delta 4\n"
)

// TestBuildScriptFallback runs the script with a fake steamcmd step that behaves like the real one
// (delta update fails with exit 8, "Access Denied" in the content log and StateFlags/UpdateResult
// 6 in the manifest) and checks the stale state reset, the delta/revalidate/full-install decision
// and that the manifest is only ever removed by the full-install fallback.
func TestBuildScriptFallback(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	// An app manifest as steamcmd writes it, with one installed depot.
	const manifestFmt = "\"AppState\"\n{\n\t\"appid\"\t\t\"730\"\n\t\"StateFlags\"\t\t\"%s\"\n\t\"buildid\"\t\t\"%s\"\n\t\"UpdateResult\"\t\t\"%s\"\n" +
		"\t\"InstalledDepots\"\n\t{\n\t\t\"2347770\"\n\t\t{\n\t\t\t\"manifest\"\t\t\"2625928478418236338\"\n\t\t\t\"size\"\t\t\"1\"\n\t\t}\n\t}\n" +
		"\t\"UserConfig\"\n\t{\n\t\t\"BetaKey\"\t\t\"public\"\n\t}\n}\n"
	// The fake step logs every call to $SPAWNPOINT_INSTALL_DIR/calls: "delta" if the manifest
	// lists installed depots, "revalidate" if it lists none, "full" if there is none (as for
	// steamcmd), plus the StateFlags it saw. Behaviour is chosen by FAKE_MODE. A denied attempt
	// leaves StateFlags/UpdateResult 6 behind, as steamcmd does.
	const fake = `m="$SPAWNPOINT_INSTALL_DIR/steamapps/appmanifest_$SPAWNPOINT_APP_ID.acf"
if [ ! -f "$m" ]; then kind=full; elif grep -q '"manifest"' "$m"; then kind=delta; else kind=revalidate; fi
echo "$kind $(sed -n 's/.*"StateFlags"[^"]*"\([0-9]*\)".*/\1/p' "$m" 2>/dev/null)" >>"$SPAWNPOINT_INSTALL_DIR/calls"
install() {
  mkdir -p "$SPAWNPOINT_INSTALL_DIR/steamapps"
  printf '"AppState"\n{\n\t"StateFlags"\t\t"4"\n\t"buildid"\t\t"123"\n\t"UpdateResult"\t\t"0"\n}\n' >"$m"
}
deny() {
  echo "Failed to get manifest request code, 'Access Denied'" >>"$SPAWNPOINT_STEAM_LOG"
  sed -e 's/"StateFlags"\t\t"[0-9]*"/"StateFlags"\t\t"6"/' -e 's/"UpdateResult"\t\t"[0-9]*"/"UpdateResult"\t\t"6"/' "$m" >"$m.x" && mv "$m.x" "$m"
  exit 8
}
case "$FAKE_MODE:$kind" in
  delta-ok:*) install ;;
  delta-denied:delta) deny ;;
  delta-denied:revalidate) install ;;
  revalidate-denied:delta|revalidate-denied:revalidate) deny ;;
  revalidate-denied:full) install ;;
  revalidate-fail:delta) deny ;;
  revalidate-fail:revalidate) echo "Error! disk full" >>"$SPAWNPOINT_STEAM_LOG"; exit 8 ;;
  delta-fail:delta)
    echo "Error! something else" >>"$SPAWNPOINT_STEAM_LOG"
    echo "App '730' state is 0x606 after update job" >>"$SPAWNPOINT_STEAM_LOG"
    echo "fake stderr line" >>"$SPAWNPOINT_STEAM_STDERR_LOG"
    exit 8 ;;
  full-fail:delta|full-fail:revalidate) deny ;;
  full-fail:full) exit 5 ;;
esac`
	stale := fmt.Sprintf(manifestFmt, "6", "100", "6")
	good := fmt.Sprintf(manifestFmt, "4", "100", "0")
	// A content log line from an earlier run must not trigger the fallback.
	oldDenied := "Failed to get manifest request code, 'Access Denied'\n"
	tests := []struct {
		name         string
		mode         string
		manifest     string // initial manifest, "" for none
		steamLog     string
		wantCode     int
		wantMsg      string
		wantCalls    string
		wantManifest bool
		wantOut      []string // substrings of the script's output
		wantNotOut   []string
	}{
		{name: "stale state is reset and delta succeeds", mode: modeDeltaOK, manifest: stale, wantCode: 0,
			wantMsg: "buildid 123 installed via DeltaUpdate (steamcmd exit codes: delta=0)",
			// The step saw StateFlags 4 in the existing manifest.
			wantCalls: calledDelta, wantManifest: true},
		{name: "healthy manifest is left alone", mode: modeDeltaOK, manifest: good, wantCode: 0,
			wantMsg: "via DeltaUpdate", wantCalls: calledDelta, wantManifest: true,
			wantOut:    []string{`steamcmd manifest (DeltaUpdate): "buildid"`},
			wantNotOut: []string{"steamcmd content_log", "steamcmd stderr"}},
		{name: "fresh install without manifest", mode: modeDeltaOK, wantCode: 0,
			wantMsg: "via DeltaUpdate", wantCalls: "full \n", wantManifest: true},
		{name: "delta access denied revalidates", mode: "delta-denied", manifest: stale, wantCode: 0,
			wantMsg: "buildid 123 installed via Revalidate (steamcmd exit codes: delta=8 revalidate=0)",
			// The state left by the denied delta is reset before the revalidation.
			wantCalls: "delta 4\nrevalidate 4\n", wantManifest: true,
			wantOut: []string{"revalidating the installed files"}},
		{name: "revalidation access denied falls back to full install", mode: "revalidate-denied", manifest: good, wantCode: 0,
			wantMsg:   "buildid 123 installed via FullInstall (steamcmd exit codes: delta=8 revalidate=8 full=0)",
			wantCalls: "delta 4\nrevalidate 4\nfull \n", wantManifest: true},
		{name: "revalidation failure without access denied does not fall back", mode: "revalidate-fail", manifest: good,
			wantCode: 1, wantMsg: "download step failed with exit code 8 (delta=8 revalidate=8, path Revalidate, no 'Access Denied'",
			wantCalls: "delta 4\nrevalidate 4\n", wantManifest: true,
			wantOut: []string{"steamcmd content_log: Error! disk full"}},
		{name: "delta failure without access denied does not fall back", mode: modeDeltaFail, manifest: stale,
			steamLog: oldDenied, wantCode: 1, wantMsg: "download step failed with exit code 8 (delta=8, delta update, no 'Access Denied'",
			wantCalls: calledDelta, wantManifest: true,
			wantOut: []string{
				"steamcmd content_log: Error! something else",
				"steamcmd content_log: App '730' state is 0x606 after update job",
				"steamcmd stderr: fake stderr line",
				`steamcmd manifest (DeltaUpdate): "StateFlags"`,
				`steamcmd manifest (DeltaUpdate): "buildid"`,
				`steamcmd manifest (DeltaUpdate): "UpdateResult"`,
			},
			// Lines of an earlier run are not repeated.
			wantNotOut: []string{"steamcmd content_log: Failed to get manifest request code"}},
		{name: "access denied from an earlier run is ignored", mode: modeDeltaFail, manifest: good,
			steamLog: oldDenied, wantCode: 1, wantMsg: "no revalidation", wantCalls: calledDelta, wantManifest: true},
		{name: "full install failure fails", mode: "full-fail", manifest: stale, wantCode: 1,
			wantMsg:   "download step failed (delta=8 revalidate=8 full=5, path FullInstall)",
			wantCalls: "delta 4\nrevalidate 4\nfull \n", wantManifest: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			game := filepath.Join(dir, "game")
			steamLog := filepath.Join(dir, "content_log.txt")
			if err := os.MkdirAll(filepath.Join(game, "steamapps", "downloading"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(steamLog, []byte(tc.steamLog), 0o644); err != nil {
				t.Fatal(err)
			}
			manifestPath := filepath.Join(game, "steamapps", "appmanifest_730.acf")
			if tc.manifest != "" {
				if err := os.WriteFile(manifestPath, []byte(tc.manifest), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			termLog := filepath.Join(dir, "termination-log")
			cmd := exec.Command("sh", "-c", buildScript(fake))
			cmd.Env = append(os.Environ(),
				"SPAWNPOINT_APP_ID=730", "SPAWNPOINT_BRANCH=public", "SPAWNPOINT_BUILD_ID=123",
				"SPAWNPOINT_INSTALL_DIR="+game, "SPAWNPOINT_TERMINATION_LOG="+termLog,
				"SPAWNPOINT_STEAM_LOG="+steamLog, "SPAWNPOINT_STEAM_STDERR_LOG="+filepath.Join(dir, "stderr.txt"),
				"FAKE_MODE="+tc.mode)
			out, err := cmd.CombinedOutput()
			code := 0
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				code = exitErr.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != tc.wantCode {
				t.Fatalf("exit code %d, want %d; output:\n%s", code, tc.wantCode, out)
			}
			msg, _ := os.ReadFile(termLog)
			if !strings.Contains(string(msg), tc.wantMsg) {
				t.Fatalf("termination message %q does not contain %q", msg, tc.wantMsg)
			}
			calls, _ := os.ReadFile(filepath.Join(game, "calls"))
			for _, want := range tc.wantOut {
				if !strings.Contains(string(out), want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			for _, not := range tc.wantNotOut {
				if strings.Contains(string(out), not) {
					t.Errorf("output contains %q:\n%s", not, out)
				}
			}
			if string(calls) != tc.wantCalls {
				t.Fatalf("download calls %q, want %q", calls, tc.wantCalls)
			}
			_, statErr := os.Stat(manifestPath)
			if (statErr == nil) != tc.wantManifest {
				t.Fatalf("manifest exists = %v, want %v", statErr == nil, tc.wantManifest)
			}
			b, _ := os.ReadFile(manifestPath)
			switch tc.mode {
			case modeDeltaFail:
				// Never deleted outside the fallback, and the reset kept everything else.
				if !strings.Contains(string(b), `"buildid"`) || !strings.Contains(string(b), `"100"`) ||
					!strings.Contains(string(b), `"manifest"`) {
					t.Fatalf("manifest content lost: %q", b)
				}
			case "revalidate-fail":
				// The revalidation emptied InstalledDepots and kept everything else.
				if strings.Contains(string(b), `"manifest"`) || !strings.Contains(string(b), `"InstalledDepots"`) ||
					!strings.Contains(string(b), `"BetaKey"`) || !strings.Contains(string(b), `"100"`) {
					t.Fatalf("manifest after revalidation: %q", b)
				}
			}
			if tc.mode == modeDeltaOK || tc.mode == modeDeltaFail {
				if _, err := os.Stat(filepath.Join(game, "steamapps", "downloading")); err != nil {
					t.Fatal("steamapps/downloading must only be removed by the fallbacks")
				}
			}
		})
	}
}

func TestDownloadPath(t *testing.T) {
	for msg, want := range map[string]string{
		"buildid 1 installed via FullInstall (steamcmd exit codes: delta=8 full=0)":      DownloadPathFull,
		"buildid 1 installed via DeltaUpdate (steamcmd exit codes: delta=0)":             DownloadPathDelta,
		"buildid 1 installed via Revalidate (steamcmd exit codes: delta=8 revalidate=0)": DownloadPathRevalidate,
		"buildid 1 installed": "",
	} {
		if got := downloadPath(msg); got != want {
			t.Errorf("downloadPath(%q) = %q, want %q", msg, got, want)
		}
	}
}

func TestDefaultBuildPlacement(t *testing.T) {
	if got, err := ParseTolerations(DefaultBuildTolerations); err != nil || got != nil {
		t.Fatalf("default build tolerations = %v, %v; want none", got, err)
	}
	got, err := ParseTolerations(DefaultVerifyTolerations)
	if err != nil || len(got) != 1 || got[0].Key != "sxcs.de/workload" || got[0].Value != "gameserver" {
		t.Fatalf("default verify tolerations = %v, %v", got, err)
	}
	sel, err := ParseNodeSelector(DefaultVerifyNodeSelector)
	if err != nil || sel["sxcs.de/workload"] != "gameserver" {
		t.Fatalf("default verify node selector = %v, %v", sel, err)
	}
}

func TestBuildResources(t *testing.T) {
	c := BuildConfig{
		BuildCPURequest:    resource.MustParse(DefaultBuildCPURequest),
		BuildMemoryRequest: resource.MustParse(DefaultBuildMemoryRequest),
		BuildMemoryLimit:   resource.MustParse(DefaultBuildMemoryLimit),
	}
	r := c.buildResources()
	if r.Requests.Cpu().String() != "500m" || r.Requests.Memory().String() != "1Gi" || r.Limits.Memory().String() != "2Gi" {
		t.Fatalf("resources = %v", r)
	}
	if _, ok := r.Limits[corev1.ResourceCPU]; ok {
		t.Error("no CPU limit by default")
	}
	c.BuildCPULimit = resource.MustParse("2")
	if lim := c.buildResources().Limits; lim.Cpu().String() != "2" {
		t.Errorf("cpu limit = %s", lim.Cpu())
	}
}
