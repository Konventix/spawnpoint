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
