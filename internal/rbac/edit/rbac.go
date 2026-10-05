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

// Package edit holds the RBAC markers of the ClusterRole spawnpoint-aggregate-edit (spec §19
// "Namespaces und Rancher-Projekte"): read and write access to the four Spawnpoint CRDs for people.
// `make manifests` generates config/rbac/aggregate/edit/role.yaml from them; the chart
// (templates/aggregate-rbac.yaml) labels the ClusterRole rbac.authorization.k8s.io/aggregate-to-edit
// and aggregate-to-admin, so the default edit and admin ClusterRoles (Rancher's project member and
// owner) include it. No status subresources: status belongs to the controller (spec §16 rule 5).
//
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,resources=servertemplates;serverleases;gamebuilds;steamserveraccounts,verbs=get;list;watch;create;update;patch;delete
package edit
