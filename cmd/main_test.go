/*
Copyright 2026 Markus Kohn.

SPDX-License-Identifier: AGPL-3.0-or-later
*/

package main

import (
	"maps"
	"slices"
	"testing"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/konventix/spawnpoint/internal/ui"
)

// The controller caches only the game namespace and holds its leader election Lease in the release
// namespace (spec §3, §5).
func TestSetNamespaces(t *testing.T) {
	o := ctrl.Options{LeaderElection: true, LeaderElectionID: leaderElectionID}
	setNamespaces(&o, "cs2", "spawnpoint")
	if got := slices.Collect(maps.Keys(o.Cache.DefaultNamespaces)); !slices.Equal(got, []string{"cs2"}) {
		t.Errorf("cached namespaces %v, want only the game namespace cs2", got)
	}
	if o.LeaderElectionNamespace != "spawnpoint" {
		t.Errorf("LeaderElectionNamespace %q, want the release namespace spawnpoint", o.LeaderElectionNamespace)
	}
	// The ui looks for the Lease under this name.
	if o.LeaderElectionID != ui.DefaultLeaderLease {
		t.Errorf("LeaderElectionID %q, ui.DefaultLeaderLease %q", o.LeaderElectionID, ui.DefaultLeaderLease)
	}
}
