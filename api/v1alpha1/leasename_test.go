/*
Copyright 2026 Markus Kohn.

SPDX-License-Identifier: AGPL-3.0-or-later
*/

package v1alpha1_test

import (
	"regexp"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"

	spawnpointv1alpha1 "github.com/konventix/spawnpoint/api/v1alpha1"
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
