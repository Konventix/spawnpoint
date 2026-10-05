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

package api

// RBAC of the api role (spec §7, §12). `make manifests` generates config/rbac/api/role.yaml (Role
// spawnpoint-api, namespace cs2 = the game namespace, which the chart substitutes) from these
// markers in a controller-gen run of its own, so they
// never end up in the controller's role. Secrets: get only (credentials Secrets, read past the
// cache); RBAC cannot narrow it to the "<lease>-credentials" names. The token claim (internal
// listener, spec §7) adds pods and GameServers get, SteamServerAccounts get/list and status patch
// (token Secrets come under the same secrets get), and tokenreviews create: TokenReview is
// cluster-scoped, so it is the one ClusterRole rule of the api role. The RCON password endpoint
// (internal listener, spec §7, §9) adds secrets create for the immutable "<gameserver>-rcon"
// Secrets (never update or delete: a stored password is never changed). Promoting a build reads
// its VolumeSnapshot (volumesnapshots get): only a build with a ready snapshot can be promoted.
//
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,namespace=cs2,resources=servertemplates,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,namespace=cs2,resources=gamebuilds,verbs=get;list;watch
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,namespace=cs2,resources=volumesnapshots,verbs=get
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,namespace=cs2,resources=serverleases,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",namespace=cs2,resources=secrets,verbs=get;create
// +kubebuilder:rbac:groups="",namespace=cs2,resources=pods,verbs=get
// +kubebuilder:rbac:groups=agones.dev,namespace=cs2,resources=gameservers,verbs=get
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,namespace=cs2,resources=steamserveraccounts,verbs=get;list
// +kubebuilder:rbac:groups=spawnpoint.sxcs.de,namespace=cs2,resources=steamserveraccounts/status,verbs=patch
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
