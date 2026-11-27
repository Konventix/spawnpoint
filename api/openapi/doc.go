/*
Copyright 2026 Markus Kohn.

SPDX-License-Identifier: AGPL-3.0-or-later
*/

// Package openapi holds the OpenAPI 3.0.3 contracts of the Spawnpoint API (spec §7): the public
// REST API used by Konventix and the cluster-internal API used by game server pods.
package openapi

import _ "embed"

// Spawnpoint is the public REST API contract (spawnpoint.yaml).
//
//go:embed spawnpoint.yaml
var Spawnpoint []byte

// Internal is the cluster-internal API contract (internal.yaml).
//
//go:embed internal.yaml
var Internal []byte
