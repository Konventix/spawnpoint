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
	"regexp"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

var leaseNamePattern = regexp.MustCompile(`^lease-[0-9a-f]{16}$`)

func TestLeaseNameForIdempotencyKey(t *testing.T) {
	// Pinned vector: the REST API and the controller must agree on this forever.
	if got, want := spawnpointv1alpha1.LeaseNameForIdempotencyKey("konventix-match-4711"),
		"lease-d74377905d39a64b"; got != want {
		t.Fatalf("LeaseNameForIdempotencyKey = %q, want %q", got, want)
	}

	keys := []string{
		"konventix-match-4711",
		"konventix-match-4712",
		"",
		"a",
		"A",
		"key with spaces and ~!@#$%^&*()",
		string(make([]byte, 255)),
	}
	seen := map[string]string{}
	for _, key := range keys {
		name := spawnpointv1alpha1.LeaseNameForIdempotencyKey(key)
		if again := spawnpointv1alpha1.LeaseNameForIdempotencyKey(key); again != name {
			t.Errorf("key %q: not deterministic: %q then %q", key, name, again)
		}
		if !leaseNamePattern.MatchString(name) {
			t.Errorf("key %q: name %q does not match %s", key, name, leaseNamePattern)
		}
		if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
			t.Errorf("key %q: name %q is not a DNS-1123 label: %v", key, name, errs)
		}
		if other, ok := seen[name]; ok {
			t.Errorf("keys %q and %q map to the same name %q", other, key, name)
		}
		seen[name] = key
	}
}
