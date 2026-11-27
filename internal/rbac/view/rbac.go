/*
Copyright 2026 Markus Kohn.

SPDX-License-Identifier: AGPL-3.0-or-later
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
