/*
Copyright 2026 Markus Kohn.

SPDX-License-Identifier: AGPL-3.0-or-later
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
