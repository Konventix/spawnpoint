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

package v1alpha1

import (
	"crypto/sha256"
	"encoding/hex"
)

// LeaseNamePrefix is the prefix of every ServerLease name created through the REST API.
const LeaseNamePrefix = "lease-"

// RequestHashAnnotation holds the hash of the normalized REST request that created a ServerLease.
// An idempotent replay with the same Idempotency-Key is only answered with the existing lease if
// the hashes match (spec §7).
const RequestHashAnnotation = "spawnpoint.sxcs.de/request-hash"

// LeaseNameForIdempotencyKey returns the ServerLease name for an Idempotency-Key:
// "lease-" followed by the first 8 bytes of the key's SHA-256, hex encoded (16 characters).
// The REST API and the controller share this contract (spec §5.2, §7): a repeated request with the
// same key maps to the same lease.
func LeaseNameForIdempotencyKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return LeaseNamePrefix + hex.EncodeToString(sum[:8])
}

// LeaseFinalizer is the finalizer the lease controller puts on every ServerLease. It deletes the
// lease's GameServer and credentials Secret before the lease goes away (spec §6.1).
const LeaseFinalizer = "spawnpoint.sxcs.de/lease-cleanup"

// Keys of the credentials Secret of a ServerLease (spec §5.2, §7).
const (
	// CredentialsKeyRCONPassword is the RCON password of the leased server.
	CredentialsKeyRCONPassword = "rconPassword"
	// CredentialsKeyServerPassword is the join password of the leased server, empty if it has none.
	CredentialsKeyServerPassword = "serverPassword"
)

// CredentialsSecretName returns the name of the credentials Secret of a ServerLease:
// "<lease>-credentials".
func CredentialsSecretName(lease string) string {
	return lease + "-credentials"
}
