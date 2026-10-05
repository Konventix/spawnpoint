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

// Labels and annotations on the Agones objects of a ServerTemplate (spec §6.2, §9). They are the
// contract between the template controller, the sidecar in the game server pod and the lease
// controller.
const (
	// LabelTemplate names the ServerTemplate on its Fleet, FleetAutoscaler, GameServers, pods and
	// per-GameServer Services.
	LabelTemplate = "spawnpoint.sxcs.de/template"
	// LabelGameBuild names the GameBuild a GameServer (and its pod) runs.
	LabelGameBuild = "spawnpoint.sxcs.de/gamebuild"

	// AnnotationPublicAddress is set by the template controller on a GameServer: the IP of the
	// GameServer's LoadBalancer Service (ports are fixed, spec §6.2).
	AnnotationPublicAddress = "spawnpoint.sxcs.de/public-address"

	// SDKAnnotationPrefix is what the Agones SDK puts in front of keys passed to SetAnnotation.
	SDKAnnotationPrefix = "agones.dev/sdk-"
	// SDKKeyPublicAddress is the SetAnnotation key under which the sidecar publishes "<ip>:27015"
	// once the server answers RCON: annotation AnnotationSDKPublicAddress.
	SDKKeyPublicAddress = "public-address"
	// AnnotationRCONPassword is the GameServer annotation under which sidecars before the internal
	// RCON password endpoint (spec §7, §19) published the RCON password. Current sidecars never set
	// it; the lease controller reads it only as a fallback for GameServers of an older sidecar, and
	// the status UI drops it. Remove it with that fallback in the release after the one
	// that introduced the endpoint (docs/deployment.md, upgrade notes).
	AnnotationRCONPassword = SDKAnnotationPrefix + "rcon-password"
	// AnnotationSDKPublicAddress is the GameServer annotation with the address the server started
	// with.
	AnnotationSDKPublicAddress = SDKAnnotationPrefix + SDKKeyPublicAddress
)

// Labels and annotations the lease controller sets on an allocated GameServer (spec §5.2, §6.1).
const (
	// LabelLease names the ServerLease a GameServer is allocated to. It is also on the lease's
	// credentials Secret.
	LabelLease = "spawnpoint.sxcs.de/lease"
	// AnnotationLeaseUID holds the metadata.uid of the ServerLease a GameServer is allocated to, so a
	// new lease that reuses the name of a released one never adopts its predecessor's server.
	AnnotationLeaseUID = "spawnpoint.sxcs.de/lease-uid"
)

// The RCON password Secret of a GameServer (spec §7, §9): the api role's internal endpoint
// POST /internal/v1/rcon-password writes it for the sidecar, the lease controller reads it.
const (
	// RCONSecretSuffix is appended to the GameServer name: Secret "<gameserver>-rcon".
	RCONSecretSuffix = "-rcon"
	// RCONSecretKey is the key of the password in that Secret.
	RCONSecretKey = "rconPassword"
	// LabelGameServer names the GameServer a per-GameServer object (Service, RCON Secret) belongs to.
	LabelGameServer = "spawnpoint.sxcs.de/gameserver"
)

// RCONSecretName is the name of the RCON password Secret of a GameServer.
func RCONSecretName(gameServer string) string {
	return gameServer + RCONSecretSuffix
}
