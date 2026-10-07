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

package ui

import (
	"fmt"
	"strings"
	"time"
)

// Status is one light of the traffic light.
type Status string

const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusCrit Status = "crit"
)

func (s Status) rank() int {
	switch s {
	case StatusCrit:
		return 2
	case StatusWarn:
		return 1
	default:
		return 0
	}
}

// Label is the text next to the light.
func (s Status) Label() string {
	switch s {
	case StatusCrit:
		return "Action needed"
	case StatusWarn:
		return "Degraded"
	default:
		return "OK"
	}
}

// Names of the checks that also show as a banner on every page.
const (
	checkNameWatcher      = "watcher"
	checkNameSteamVersion = "steamversion"
)

type check struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Status  Status `json:"status"`
	Message string `json:"message"`
}

type health struct {
	Status Status  `json:"status"`
	Checks []check `json:"checks"`
}

// evaluate derives the traffic light from the cluster objects alone (not from Prometheus), so it
// still works when monitoring is down. The rules are in docs/ui.md and spec §13.
func evaluate(s *snapshot) health {
	checks := []check{
		checkLeader(s.Leader),
		checkAPI(s.API),
		checkServers(s.Templates),
		checkSteam(s.AccountPhases),
		checkBuilds(s.Templates, s.LatestBuild),
		checkWebhooks(s.GaveUp),
		checkAddresses(s.Addresses, s.Templates),
		checkVersionWatcher(s.Watcher, s.Now),
		checkSteamVersion(s.Templates),
	}
	h := health{Status: StatusOK, Checks: checks}
	for _, c := range checks {
		if c.Status.rank() > h.Status.rank() {
			h.Status = c.Status
		}
	}
	return h
}

func checkLeader(l leaderView) check {
	c := check{Name: "controller", Title: "Controller leader"}
	switch {
	case !l.Found:
		c.Status, c.Message = StatusCrit, "no leader election Lease: the controller is not running"
	case l.Expired:
		c.Status, c.Message = StatusCrit, "leader Lease not renewed: the controller is down or stuck"
	default:
		c.Status, c.Message = StatusOK, "leader "+l.Holder
	}
	return c
}

func checkAPI(a apiView) check {
	c := check{Name: "api", Title: "REST API"}
	switch {
	case !a.Found:
		c.Status, c.Message = StatusCrit, "api Deployment not found"
	case a.Ready == 0:
		c.Status, c.Message = StatusCrit, fmt.Sprintf("0 of %d api pods ready", a.Desired)
	case a.Ready < a.Desired:
		c.Status, c.Message = StatusWarn, fmt.Sprintf("%d of %d api pods ready", a.Ready, a.Desired)
	default:
		c.Status, c.Message = StatusOK, fmt.Sprintf("%d of %d api pods ready", a.Ready, a.Desired)
	}
	return c
}

// checkServers: a template that keeps a buffer (bufferSize > 0) but has no Ready server cannot
// serve the next lease (spec §13 alert "keine Ready-Server"). One such template is a warning, all of
// them are critical.
func checkServers(templates []templateView) check {
	c := check{Name: "servers", Title: "Ready servers"}
	var buffered int
	var empty []string
	for _, t := range templates {
		if t.BufferSize == 0 {
			continue
		}
		buffered++
		if t.Ready == 0 {
			empty = append(empty, t.Name)
		}
	}
	switch {
	case buffered == 0:
		c.Status, c.Message = StatusOK, "no template keeps a buffer"
	case len(empty) == buffered:
		c.Status, c.Message = StatusCrit, "no Ready server in "+strings.Join(empty, ", ")
	case len(empty) > 0:
		c.Status, c.Message = StatusWarn, "no Ready server in "+strings.Join(empty, ", ")
	default:
		c.Status, c.Message = StatusOK, fmt.Sprintf("every template with a buffer has Ready servers (%d)", buffered)
	}
	return c
}

// checkSteam: with a token pool (any SteamServerAccount), a server that needs a GSLT only starts
// when an account is Free (spec §6.5, alert "kein freier Steam-Account").
func checkSteam(phases []phaseCount) check {
	c := check{Name: "steam", Title: "Steam token pool"}
	count := map[string]int{}
	total := 0
	for _, p := range phases {
		count[p.Phase] = p.Count
		total += p.Count
	}
	switch {
	case total == 0:
		c.Status, c.Message = StatusOK, "no accounts (token pool off or steamToken disabled)"
	case count["Free"] == 0:
		c.Status, c.Message = StatusWarn, fmt.Sprintf("no Free account (%d Assigned, %d Expired, %d Failed)",
			count["Assigned"], count["Expired"], count["Failed"])
	case count["Failed"] > 0:
		c.Status, c.Message = StatusWarn, fmt.Sprintf("%d Free, %d Failed", count["Free"], count["Failed"])
	default:
		c.Status, c.Message = StatusOK, fmt.Sprintf("%d Free, %d Assigned", count["Free"], count["Assigned"])
	}
	return c
}

// checkBuilds: installed (a template's active build) vs latest. A template with buildPolicy auto
// whose active build is not the newest Verified one has drifted (it should have rolled); a newest
// build that Failed means updates are stuck. A build in progress is fine.
func checkBuilds(templates []templateView, latest *buildView) check {
	c := check{Name: "builds", Title: "Build drift"}
	var drift, noBuild []string
	for _, t := range templates {
		switch {
		case t.ActiveBuild == "":
			noBuild = append(noBuild, t.Name)
		case t.Drift:
			drift = append(drift, fmt.Sprintf("%s runs %s, newest is %s", t.Name, t.ActiveBuild, t.LatestVerified))
		}
	}
	var msgs []string
	c.Status = StatusOK
	if len(noBuild) > 0 {
		c.Status = StatusWarn
		msgs = append(msgs, "no active build: "+strings.Join(noBuild, ", "))
	}
	if len(drift) > 0 {
		c.Status = StatusWarn
		msgs = append(msgs, strings.Join(drift, "; "))
	}
	switch {
	case latest == nil:
		msgs = append(msgs, "no GameBuild yet")
	case latest.Phase == "Failed":
		c.Status = StatusWarn
		msgs = append(msgs, "newest build "+latest.Name+" Failed")
	case latest.InProgress:
		msgs = append(msgs, "build "+latest.Name+" in progress ("+latest.Phase+")")
	}
	if len(msgs) == 0 {
		msgs = append(msgs, "every template runs the newest build "+latest.Name)
	}
	c.Message = strings.Join(msgs, "; ")
	return c
}

func checkWebhooks(gaveUp []gaveUpView) check {
	c := check{Name: "webhooks", Title: "Webhook delivery"}
	if len(gaveUp) == 0 {
		c.Status, c.Message = StatusOK, "no recent give-ups"
		return c
	}
	names := make([]string, 0, min(len(gaveUp), 3))
	for _, g := range gaveUp[:min(len(gaveUp), 3)] {
		names = append(names, g.Kind+" "+g.Name)
	}
	c.Status, c.Message = StatusWarn, fmt.Sprintf("%d recent give-ups (%s)", len(gaveUp), strings.Join(names, ", "))
	return c
}

// checkAddresses: a Service waiting for an IP past --service-ip-timeout (PoolExhausted) means a
// server cannot start; 90 % of the pool in use is the warning before that.
func checkAddresses(a addressUsage, templates []templateView) check {
	c := check{Name: "addresses", Title: "MetalLB addresses"}
	var exhausted []string
	for _, t := range templates {
		if t.PoolExhausted {
			exhausted = append(exhausted, t.Name)
		}
	}
	msg := fmt.Sprintf("%d of %d in use", a.Used, a.PoolSize)
	if a.Pending > 0 {
		msg += fmt.Sprintf(", %d waiting", a.Pending)
	}
	switch {
	case len(exhausted) > 0:
		c.Status, c.Message = StatusCrit, "pool exhausted ("+strings.Join(exhausted, ", ")+"): "+msg
	case a.Used*10 >= a.PoolSize*9:
		c.Status, c.Message = StatusWarn, msg
	default:
		c.Status, c.Message = StatusOK, msg
	}
	return c
}

// checkVersionWatcher: without a successful version watcher run (CronJob disabled, missing or
// failing) a new CS2 build is never picked up and up-to-date clients cannot join after the next
// Steam update (spec §6.4, alert SpawnpointVersionWatcherStale).
func checkVersionWatcher(w watcherView, now time.Time) check {
	c := check{Name: checkNameWatcher, Title: "Version watcher"}
	seen := ""
	if w.BuildID != "" {
		seen = fmt.Sprintf(", Steam build %s (%s)", w.BuildID, w.Branch)
	}
	switch {
	case !w.Found || w.LastSuccess == nil:
		c.Status, c.Message = StatusWarn, "no successful run recorded: no updater is running (versionWatcher.enabled false or the "+
			"CronJob fails), new CS2 builds are not picked up"
	case w.Stale:
		c.Status, c.Message = StatusWarn, "last successful run "+relative(w.LastSuccess.Sub(now))+seen+
			": the updater is not running, new CS2 builds are not picked up"
	default:
		c.Status, c.Message = StatusOK, "last successful run "+relative(w.LastSuccess.Sub(now))+seen
	}
	return c
}

// checkSteamVersion: a template whose active build Steam no longer accepts (GameBuild condition
// UpToDate False, the controller's version check) serves a version up-to-date clients cannot join
// (alert SpawnpointTemplateBuildOutdated).
func checkSteamVersion(templates []templateView) check {
	c := check{Name: checkNameSteamVersion, Title: "Steam version"}
	var outdated []string
	checked := 0
	for _, t := range templates {
		if t.VersionChecked {
			checked++
		}
		if t.Outdated {
			outdated = append(outdated, fmt.Sprintf("%s serves %s (%s)", t.Name, t.ActiveBuild, t.OutdatedMessage))
		}
	}
	switch {
	case len(outdated) > 0:
		c.Status, c.Message = StatusWarn, strings.Join(outdated, "; ")+": clients with the current version cannot join"
	case checked == 0:
		c.Status, c.Message = StatusOK, "not checked (--steam-version-check-interval 0, or no verified active build yet)"
	default:
		c.Status, c.Message = StatusOK, fmt.Sprintf("Steam accepts the active build of every checked template (%d)", checked)
	}
	return c
}
