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
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

// Values shared by the validation tests of several kinds.
const (
	invalidPhase   = "Bogus"
	gameServerName = "cs2-competitive-abcde-xyz12"
)

var nameCounter atomic.Int64

// uniqueName returns a DNS-1123 name that no other test case uses.
func uniqueName(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, nameCounter.Add(1))
}

// expectResult fails the test unless err matches want: nil for want == "", otherwise an error
// whose message contains want.
func expectResult(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("expected success, got: %v", err)
	case want != "" && err == nil:
		t.Fatalf("expected error containing %q, got success", want)
	case want != "" && !strings.Contains(err.Error(), want):
		t.Fatalf("expected error containing %q, got: %v", want, err)
	}
}
