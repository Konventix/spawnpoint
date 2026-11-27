/*
Copyright 2026 Markus Kohn.

SPDX-License-Identifier: AGPL-3.0-or-later
*/

package v1alpha1_test

import (
	"testing"

	spawnpointv1alpha1 "github.com/konventix/spawnpoint/api/v1alpha1"
)

func TestGameBuildName(t *testing.T) {
	tests := []struct {
		name    string
		game    spawnpointv1alpha1.Game
		buildID string
		want    string
	}{
		{"cs2 build", spawnpointv1alpha1.GameCS2, "12345678", "cs2-12345678"},
		{"short id", spawnpointv1alpha1.GameCS2, "1", "cs2-1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := spawnpointv1alpha1.GameBuildName(tc.game, tc.buildID); got != tc.want {
				t.Errorf("GameBuildName(%q, %q) = %q, want %q", tc.game, tc.buildID, got, tc.want)
			}
		})
	}
}
