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
	// SDKKeyRCONPassword is the SetAnnotation key under which the sidecar publishes the RCON
	// password of its server (PoC, spec §9): annotation AnnotationRCONPassword.
	SDKKeyRCONPassword = "rcon-password"
	// SDKKeyPublicAddress is the SetAnnotation key under which the sidecar publishes "<ip>:27015"
	// once the server answers RCON: annotation AnnotationSDKPublicAddress.
	SDKKeyPublicAddress = "public-address"
	// AnnotationRCONPassword is the GameServer annotation with the RCON password.
	AnnotationRCONPassword = SDKAnnotationPrefix + SDKKeyRCONPassword
	// AnnotationSDKPublicAddress is the GameServer annotation with the address the server started
	// with.
	AnnotationSDKPublicAddress = SDKAnnotationPrefix + SDKKeyPublicAddress
)
