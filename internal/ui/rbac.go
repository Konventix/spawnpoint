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

package ui

// RBAC of the ui role (spec §13 "Status-Oberfläche"). `make manifests` generates
// config/rbac/ui/role.yaml from these markers in a controller-gen run of its own: one Role
// spawnpoint-ui per namespace. namespace=cs2 stands for the game namespace (the CRs and what the
// controller manages), namespace=spawnpoint for the release namespace Spawnpoint runs in (spec §3);
// the chart renders each into its namespace (charts/spawnpoint/templates/ui-rbac.yaml). Read-only
// (get, list, watch) and namespace-scoped. No Secrets, no Pods and of the ConfigMaps only the version
// watcher's heartbeat spawnpoint-version-watcher (by name; it holds times and a build ID): the page
// never needs a credential, so the role cannot read one. In the release namespace it only sees the
// controller's leader election Lease and the api Deployment.
//
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,namespace=cs2,resources=servertemplates;gamebuilds;serverleases;steamserveraccounts,verbs=get;list;watch
// +kubebuilder:rbac:groups=agones.dev,namespace=cs2,resources=gameservers;fleets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",namespace=cs2,resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups="",namespace=cs2,resources=configmaps,resourceNames=spawnpoint-version-watcher,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,namespace=cs2,resources=events,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,namespace=spawnpoint,resources=leases,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,namespace=spawnpoint,resources=deployments,verbs=get;list;watch
