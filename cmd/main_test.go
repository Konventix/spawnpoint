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

package main

import (
	"maps"
	"slices"
	"testing"

	ctrl "sigs.k8s.io/controller-runtime"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/ui"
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
