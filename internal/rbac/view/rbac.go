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

// Package view holds the RBAC markers of the ClusterRole spawnpoint-aggregate-view (spec §19
// "Namespaces und Rancher-Projekte"): read access to the four Spawnpoint CRDs for people, not for a
// Spawnpoint role. `make manifests` generates config/rbac/aggregate/view/role.yaml from them in a
// controller-gen run of its own; the chart (templates/aggregate-rbac.yaml) labels the ClusterRole
// rbac.authorization.k8s.io/aggregate-to-view, so the default view ClusterRole (Rancher's read-only
// project role) includes it. Only the CRDs: no Secrets, no status subresources of other APIs.
//
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=servertemplates;serverleases;gamebuilds;steamserveraccounts,verbs=get;list;watch
package view
