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
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// healthy is a snapshot where every check is green.
func healthy() *snapshot {
	renew := time.Now()
	watched := renew.Add(-3 * time.Minute)
	return &snapshot{
		Now:           renew,
		Watcher:       watcherView{Found: true, LastSuccess: &watched, Branch: "public", BuildID: "25738536"},
		Leader:        leaderView{Found: true, Holder: "c-0", RenewAt: &renew, Duration: 15},
		API:           apiView{Found: true, Ready: 2, Desired: 2},
		Templates:     []templateView{{Name: "a", BufferSize: 2, Ready: 2, ActiveBuild: "cs2-2", LatestVerified: "cs2-2", BuildPolicy: "auto"}},
		AccountPhases: []phaseCount{{Phase: "Free", Count: 2}, {Phase: "Assigned", Count: 1}},
		LatestBuild:   &buildView{Name: "cs2-2", Phase: "Verified"},
		Addresses:     addressUsage{Used: 3, PoolSize: 41},
	}
}

func TestHealthRules(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*snapshot)
		check  string
		want   Status
		msg    string
	}{
		{"all green", func(*snapshot) {}, "", StatusOK, ""},
		{"no leader lease", func(s *snapshot) { s.Leader = leaderView{} }, "controller", StatusCrit, "not running"},
		{"stale leader", func(s *snapshot) { s.Leader.Expired = true }, "controller", StatusCrit, "not renewed"},
		{"api missing", func(s *snapshot) { s.API = apiView{} }, "api", StatusCrit, "not found"},
		{"api down", func(s *snapshot) { s.API.Ready = 0 }, "api", StatusCrit, "0 of 2"},
		{"api degraded", func(s *snapshot) { s.API.Ready = 1 }, "api", StatusWarn, "1 of 2"},
		{"only template without ready servers", func(s *snapshot) { s.Templates[0].Ready = 0 }, "servers", StatusCrit, "no Ready server in a"},
		{"one of two templates without ready servers", func(s *snapshot) {
			s.Templates = append(s.Templates, templateView{Name: "b", BufferSize: 1, ActiveBuild: "cs2-2", LatestVerified: "cs2-2"})
		}, "servers", StatusWarn, "no Ready server in b"},
		{"bufferSize 0 needs no ready server", func(s *snapshot) { s.Templates[0].BufferSize, s.Templates[0].Ready = 0, 0 }, "servers", StatusOK, ""},
		{"no free steam account", func(s *snapshot) { s.AccountPhases = []phaseCount{{Phase: "Assigned", Count: 3}} }, "steam", StatusWarn, "no Free account"},
		{"failed steam account", func(s *snapshot) {
			s.AccountPhases = []phaseCount{{Phase: "Free", Count: 1}, {Phase: "Failed", Count: 1}}
		}, "steam", StatusWarn, "1 Failed"},
		{"no steam pool", func(s *snapshot) { s.AccountPhases = nil }, "steam", StatusOK, "no accounts"},
		{"drift", func(s *snapshot) { s.Templates[0].ActiveBuild, s.Templates[0].Drift = "cs2-1", true }, "builds", StatusWarn, "a runs cs2-1, newest is cs2-2"},
		{"no active build", func(s *snapshot) { s.Templates[0].ActiveBuild = "" }, "builds", StatusWarn, "no active build: a"},
		{"newest build failed", func(s *snapshot) { s.LatestBuild = &buildView{Name: "cs2-3", Phase: "Failed"} }, "builds", StatusWarn, "cs2-3 Failed"},
		{"build in progress is fine", func(s *snapshot) {
			s.LatestBuild = &buildView{Name: "cs2-3", Phase: "Downloading", InProgress: true}
		}, "builds", StatusOK, "in progress (Downloading)"},
		{"webhook give-up", func(s *snapshot) {
			s.GaveUp = []gaveUpView{{Kind: "ServerLease", Name: "lease-1"}}
		}, "webhooks", StatusWarn, "1 recent give-ups (ServerLease lease-1)"},
		{"addresses at 90 %", func(s *snapshot) { s.Addresses.Used = 37 }, "addresses", StatusWarn, "37 of 41"},
		{"pool exhausted", func(s *snapshot) { s.Templates[0].PoolExhausted = true }, "addresses", StatusCrit, "pool exhausted (a)"},
		{"watcher ran", func(*snapshot) {}, "watcher", StatusOK, "last successful run 3m 00s ago, Steam build 25738536 (public)"},
		{"no watcher", func(s *snapshot) { s.Watcher = watcherView{} }, "watcher", StatusWarn, "no updater is running"},
		{"heartbeat without a time", func(s *snapshot) { s.Watcher = watcherView{Found: true, Stale: true} }, "watcher", StatusWarn,
			"no successful run recorded"},
		{"watcher stale", func(s *snapshot) {
			old := s.Now.Add(-2 * time.Hour)
			s.Watcher.LastSuccess, s.Watcher.Stale = &old, true
		}, "watcher", StatusWarn, "last successful run 2h 00m ago, Steam build 25738536 (public): the updater is not running"},
		{"version unchecked", func(*snapshot) {}, "steamversion", StatusOK, "not checked"},
		{"version current", func(s *snapshot) { s.Templates[0].VersionChecked = true }, "steamversion", StatusOK,
			"every checked template (1)"},
		{"version outdated", func(s *snapshot) {
			s.Templates[0].VersionChecked, s.Templates[0].Outdated = true, true
			s.Templates[0].OutdatedMessage = "Steam requires version 1.41.8.9, this build reports 1.41.8.8"
		}, "steamversion", StatusWarn, "a serves cs2-2 (Steam requires version 1.41.8.9, this build reports 1.41.8.8): clients"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := healthy()
			tc.mutate(s)
			h := evaluate(s)
			if tc.check == "" {
				if h.Status != tc.want {
					t.Errorf("overall %s, want %s: %+v", h.Status, tc.want, h.Checks)
				}
				return
			}
			for _, c := range h.Checks {
				if c.Name != tc.check {
					continue
				}
				if c.Status != tc.want || !strings.Contains(c.Message, tc.msg) {
					t.Errorf("%s: %s %q, want %s containing %q", c.Name, c.Status, c.Message, tc.want, tc.msg)
				}
				if h.Status.rank() < tc.want.rank() {
					t.Errorf("overall %s below %s", h.Status, tc.want)
				}
				return
			}
			t.Fatalf("no check %s", tc.check)
		})
	}
}

func TestLeaderOf(t *testing.T) {
	now := time.Now()
	lease := func(holder string, renewAgo time.Duration) *coordinationv1.Lease {
		l := &coordinationv1.Lease{Spec: coordinationv1.LeaseSpec{LeaseDurationSeconds: new(int32(15)),
			RenewTime: &metav1.MicroTime{Time: now.Add(-renewAgo)}}}
		if holder != "" {
			l.Spec.HolderIdentity = &holder
		}
		return l
	}
	if v := leaderOf(lease("pod-a_123", 5*time.Second), true, now); v.Expired || v.Holder != "pod-a" {
		t.Errorf("fresh lease %+v", v)
	}
	if v := leaderOf(lease("pod-a_123", 20*time.Second), true, now); !v.Expired {
		t.Errorf("stale lease %+v", v)
	}
	// Released on shutdown (LeaderElectionReleaseOnCancel): no holder.
	if v := leaderOf(lease("", time.Second), true, now); !v.Expired {
		t.Errorf("lease without holder %+v", v)
	}
}

func TestHumanTimes(t *testing.T) {
	for d, want := range map[time.Duration]string{
		42 * time.Second:               "in 42s",
		-(5*time.Minute + time.Second): "5m 01s ago",
		110 * time.Minute:              "in 1h 50m",
		-(50 * time.Hour):              "2d 2h ago",
	} {
		if got := relative(d); got != want {
			t.Errorf("relative(%s) = %q, want %q", d, got, want)
		}
	}
	if compareBuildIDs("9", "10") >= 0 || compareBuildIDs("20000000000000000000", "3") <= 0 {
		t.Error("build IDs not compared as numbers")
	}
}
