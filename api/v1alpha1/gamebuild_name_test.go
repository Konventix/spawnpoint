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

package v1alpha1_test

import (
	"testing"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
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
