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

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strconv"

	"agones.dev/agones/pkg/apis"
	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	autoscalingv1 "agones.dev/agones/pkg/apis/autoscaling/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

const (
	// AnnotationSpecHash holds the hash of the spec the controller last wrote to a Fleet or
	// FleetAutoscaler. The controller rewrites the spec only when the desired hash differs, so
	// defaults added by the Agones webhooks never cause an update loop.
	AnnotationSpecHash = "spawnpoint.sxcs.de/spec-hash"
	// LabelGameServer names the GameServer a per-GameServer Service belongs to.
	LabelGameServer = spawnpointv1alpha1.LabelGameServer
	// LabelCPUClass is the node label cpuClass selects (spec §10).
	LabelCPUClass = "spawnpoint.sxcs.de/cpu-class"
	// AnnotationMetalLBPool selects the MetalLB address pool of a Service.
	AnnotationMetalLBPool = "metallb.io/address-pool"
	// ComponentGameServerService is the LabelComponent value of the per-GameServer Services.
	ComponentGameServerService = "gameserver-service"
	// ComponentFleet is the LabelComponent value of the Fleet and FleetAutoscaler of a template.
	ComponentFleet = "fleet"

	// RoleRCONInit, RoleSidecar and RoleTokenClaim are the --role values of the Spawnpoint image in
	// the game server pod (spec §9).
	RoleRCONInit   = "rcon-init"
	RoleSidecar    = "sidecar"
	RoleTokenClaim = "token-claim"

	// SharedDir is the emptyDir shared by rcon-init, sidecar and cs2.
	SharedDir = "/shared"
	// RCONPasswordFile is where rcon-init writes the RCON password.
	RCONPasswordFile = SharedDir + "/rcon_password"
	// PublicIPFile is where the sidecar writes the public IP of the GameServer's Service.
	PublicIPFile = SharedDir + "/public_ip"
	// SteamTokenFile is where token-claim writes the GSLT; entry.sh exports it as SRCDS_TOKEN.
	SteamTokenFile = SharedDir + "/srcds_token"
	// InternalTokenDir holds the projected ServiceAccount token of token-claim and sidecar
	// (audience InternalAudience), InternalTokenFile the token itself.
	InternalTokenDir  = "/var/run/secrets/spawnpoint"
	InternalTokenFile = InternalTokenDir + "/token"
	// InternalAudience is the audience of the projected token the internal API checks (spec §7).
	InternalAudience = "spawnpoint-internal"
	// GameServerNameEnv carries the pod's (and GameServer's) name into token-claim (Downward API).
	GameServerNameEnv = "SPAWNPOINT_GAMESERVER"
	// SteamTokenEnv tells entry.sh that the server must not start without a token.
	SteamTokenEnv = "SPAWNPOINT_STEAM_TOKEN"

	// GamePort is the game, RCON and Service port of every server, TVPort the CSTV port (spec §6.2).
	GamePort = rconPort
	TVPort   = 27020

	workloadLabelKey   = "sxcs.de/workload"
	workloadLabelValue = "gameserver"

	cs2DataVolume       = "cs2-data"
	sharedVolume        = "shared"
	noTokenVolume       = "no-sa-token"
	rconInitContainer   = "rcon-init"
	tokenClaimContainer = "token-claim"
	sidecarContainer    = "sidecar"
	internalTokenVolume = "spawnpoint-token"
	saTokenPath         = "/var/run/secrets/kubernetes.io/serviceaccount"
	// internalTokenExpiry is the expirationSeconds of the projected token (the minimum Kubernetes
	// allows); the kubelet rotates it and token-claim and sidecar read it freshly for every attempt.
	internalTokenExpiry = int64(600)
)

// Health checking of the GameServers, as in the prototype fleet: the sidecar pings every 5s.
var fleetHealth = agonesv1.Health{InitialDelaySeconds: 120, PeriodSeconds: 10, FailureThreshold: 3}

// Requests equal limits of the Spawnpoint containers in the game server pod (Guaranteed QoS).
var (
	sidecarCPU    = resource.MustParse("100m")
	sidecarMemory = resource.MustParse("64Mi")
)

// activeBuildInfo is what the fleet needs to know about the active build.
type activeBuildInfo struct {
	name         string
	appID        int32
	snapshotName string
	cloneSize    resource.Quantity
}

func templateLabels(tpl *spawnpointv1alpha1.ServerTemplate, component string) map[string]string {
	return map[string]string{
		labelName:                        appName,
		labelManagedBy:                   appName,
		LabelComponent:                   component,
		spawnpointv1alpha1.LabelTemplate: tpl.Name,
	}
}

// specHash returns a short hash of the JSON encoding of v.
func specHash(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		// Only plain API structs are hashed; they always encode.
		panic(fmt.Sprintf("hash spec: %v", err))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// fleetSpecHash is the hash of a Fleet spec without its replicas, which the autoscaler owns.
func fleetSpecHash(spec agonesv1.FleetSpec) string {
	spec.Replicas = 0
	return specHash(struct {
		Spec  agonesv1.FleetSpec `json:"spec"`
		Entry string             `json:"entry"`
	}{spec, cs2EntryScript})
}

// newFleet returns the desired Fleet of a template running build b (spec §6.2, §9). Replicas is
// the larger of bufferSize and minReplicas; the caller keeps the replicas of an existing Fleet. The
// caller sets the controller reference.
func newFleet(tpl *spawnpointv1alpha1.ServerTemplate, b activeBuildInfo, cfg FleetConfig) *agonesv1.Fleet {
	podLabels := map[string]string{
		spawnpointv1alpha1.LabelTemplate:  tpl.Name,
		spawnpointv1alpha1.LabelGameBuild: b.name,
	}
	if errs := validation.IsValidLabelValue(b.name); len(errs) > 0 {
		// GameBuild names are DNS subdomains and may exceed a label value; the spec hash still
		// changes with the snapshot.
		delete(podLabels, spawnpointv1alpha1.LabelGameBuild)
	}
	f := &agonesv1.Fleet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tpl.Name,
			Namespace: tpl.Namespace,
			Labels:    templateLabels(tpl, ComponentFleet),
		},
		Spec: agonesv1.FleetSpec{
			Replicas: max(bufferSize(tpl), minReplicas(tpl)),
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxSurge:       new(intstr.FromString("25%")),
					MaxUnavailable: new(intstr.FromString("25%")),
				},
			},
			Scheduling: apis.Packed,
			Template: agonesv1.GameServerTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: maps.Clone(podLabels)},
				Spec: agonesv1.GameServerSpec{
					Container: cs2Container,
					Ports:     []agonesv1.GameServerPort{},
					Health:    fleetHealth,
					SdkServer: agonesv1.SdkServer{LogLevel: agonesv1.SdkServerLogLevelInfo},
					Template:  newGameServerPodTemplate(tpl, b, cfg, podLabels),
				},
			},
		},
	}
	f.Annotations = map[string]string{AnnotationSpecHash: fleetSpecHash(f.Spec)}
	return f
}

func bufferSize(tpl *spawnpointv1alpha1.ServerTemplate) int32 {
	if tpl.Spec.BufferSize == nil {
		return 2
	}
	return *tpl.Spec.BufferSize
}

// minReplicas is the template's floor of servers (spec §6.2). It only counts while bufferSize is
// above 0: without an autoscaler the Fleet keeps no idle servers, and the CRD refuses the
// combination anyway.
func minReplicas(tpl *spawnpointv1alpha1.ServerTemplate) int32 {
	if tpl.Spec.MinReplicas == nil || bufferSize(tpl) == 0 {
		return 0
	}
	return *tpl.Spec.MinReplicas
}

// maxServers is maxReplicas of a template's FleetAutoscaler: --fleet-max-replicas, raised to
// bufferSize and minReplicas if those are larger (spec §6.2).
func maxServers(tpl *spawnpointv1alpha1.ServerTemplate, fleetMaxReplicas int32) int32 {
	return max(fleetMaxReplicas, bufferSize(tpl), minReplicas(tpl))
}

// EffectiveSteamToken is the steamToken policy of a template: its own value, else the default
// (flag --steam-token), else required.
func EffectiveSteamToken(tpl *spawnpointv1alpha1.ServerTemplate, def spawnpointv1alpha1.SteamTokenPolicy) spawnpointv1alpha1.SteamTokenPolicy {
	switch {
	case tpl.Spec.SteamToken != "":
		return tpl.Spec.SteamToken
	case def != "":
		return def
	}
	return spawnpointv1alpha1.SteamTokenRequired
}

// newGameServerPodTemplate returns the pod of a game server (spec §9): token-claim (if the template
// requires a GSLT), rcon-init, cs2 on a clone of the active build's snapshot, and the sidecar.
func newGameServerPodTemplate(tpl *spawnpointv1alpha1.ServerTemplate, b activeBuildInfo, cfg FleetConfig,
	labels map[string]string) corev1.PodTemplateSpec {
	uid := int64(1000)
	nodeSelector := map[string]string{workloadLabelKey: workloadLabelValue}
	if tpl.Spec.CPUClass != "" {
		nodeSelector[LabelCPUClass] = tpl.Spec.CPUClass
	}
	noTokenMount := corev1.VolumeMount{Name: noTokenVolume, MountPath: saTokenPath, ReadOnly: true}
	internalTokenMount := corev1.VolumeMount{Name: internalTokenVolume, MountPath: InternalTokenDir, ReadOnly: true}
	sharedMount := corev1.VolumeMount{Name: sharedVolume, MountPath: SharedDir}
	spawnpointSecurity := &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		ReadOnlyRootFilesystem:   new(true),
		Capabilities:             dropAllCapabilities(),
	}

	tokenRequired := EffectiveSteamToken(tpl, cfg.SteamToken) == spawnpointv1alpha1.SteamTokenRequired
	server := corev1.Container{
		Name:      cs2Container,
		Image:     cfg.CS2Image,
		Env:       cs2Env(tpl, tokenRequired),
		Resources: guaranteed(tpl.Spec.Resources.CPU, tpl.Spec.Resources.Memory),
		VolumeMounts: []corev1.VolumeMount{
			{Name: cs2DataVolume, MountPath: installDir},
			{Name: entryVolume, MountPath: entryPath, SubPath: entryConfigMapKey, ReadOnly: true},
			{Name: sharedVolume, MountPath: SharedDir, ReadOnly: true},
		},
		// Only what the container writes there, never its logs (they could echo settings).
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false),
			Capabilities:             dropAllCapabilities(),
		},
	}
	if cfg.FakeServer {
		server.Image = cfg.SpawnpointImage
		server.Args = []string{
			"--role=" + RoleFakeCS2,
			fmt.Sprintf("--rcon-listen=:%d", GamePort),
			"--install-dir=" + installDir,
			"--app-id=" + strconv.Itoa(int(b.appID)),
			"--rcon-password-file=" + RCONPasswordFile,
		}
		if tokenRequired {
			server.Args = append(server.Args, "--steam-token-file="+SteamTokenFile)
		}
		server.Args = append(server.Args, cfg.LogArgs...)
		server.Env = nil
		// No token mount here: Agones hides the token in the game server container itself.
		server.VolumeMounts = []corev1.VolumeMount{
			{Name: cs2DataVolume, MountPath: installDir},
			{Name: sharedVolume, MountPath: SharedDir, ReadOnly: true},
		}
		server.SecurityContext = spawnpointSecurity
	}

	pod := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: maps.Clone(labels)},
		Spec: corev1.PodSpec{
			// Part of the Fleet spec and so of its hash: a change rolls the Ready servers.
			ImagePullSecrets:   cfg.ImagePullSecrets,
			EnableServiceLinks: new(false),
			NodeSelector:       nodeSelector,
			Tolerations: []corev1.Toleration{{
				Key: workloadLabelKey, Operator: corev1.TolerationOpEqual, Value: workloadLabelValue,
				Effect: corev1.TaintEffectNoSchedule,
			}},
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:           &uid,
				RunAsGroup:          &uid,
				FSGroup:             &uid,
				RunAsNonRoot:        new(true),
				FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
				SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			InitContainers: []corev1.Container{{
				Name:                     rconInitContainer,
				Image:                    cfg.SpawnpointImage,
				Args:                     withLogArgs(cfg.LogArgs, "--role="+RoleRCONInit, "--rcon-password-file="+RCONPasswordFile),
				Resources:                guaranteed(sidecarCPU, sidecarMemory),
				VolumeMounts:             []corev1.VolumeMount{sharedMount, noTokenMount},
				TerminationMessagePolicy: corev1.TerminationMessageReadFile,
				SecurityContext:          spawnpointSecurity,
			}},
			Containers: []corev1.Container{
				server,
				{
					Name:  sidecarContainer,
					Image: cfg.SpawnpointImage,
					Args: withLogArgs(cfg.LogArgs,
						"--role="+RoleSidecar,
						fmt.Sprintf("--rcon-address=127.0.0.1:%d", GamePort),
						"--rcon-password-file="+RCONPasswordFile,
						"--public-ip-file="+PublicIPFile,
						"--internal-api-url="+cfg.InternalAPIURL,
						"--internal-token-file="+InternalTokenFile,
					),
					Resources: guaranteed(sidecarCPU, sidecarMemory),
					// The projected token stores the RCON password at the internal API (spec §9).
					VolumeMounts:             []corev1.VolumeMount{sharedMount, noTokenMount, internalTokenMount},
					TerminationMessagePolicy: corev1.TerminationMessageReadFile,
					SecurityContext:          spawnpointSecurity,
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: cs2DataVolume,
					VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							ObjectMeta: metav1.ObjectMeta{Labels: maps.Clone(labels)},
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
								StorageClassName: new(cfg.StorageClass),
								DataSource: &corev1.TypedLocalObjectReference{
									APIGroup: new("snapshot.storage.k8s.io"),
									Kind:     kindVolumeSnapshot,
									Name:     b.snapshotName,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{corev1.ResourceStorage: b.cloneSize},
								},
							},
						},
					}},
				},
				{
					Name: entryVolume,
					VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: EntryConfigMapName},
						DefaultMode:          new(int32(0o555)),
					}},
				},
				{Name: sharedVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium: corev1.StorageMediumMemory, SizeLimit: new(resource.MustParse("1Mi")),
				}}},
				{Name: noTokenVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium: corev1.StorageMediumMemory, SizeLimit: new(resource.MustParse("1Mi")),
				}}},
				internalTokenVolumeSpec(),
			},
		},
	}
	if tokenRequired {
		addTokenClaim(&pod.Spec, cfg, sharedMount, noTokenMount, internalTokenMount, spawnpointSecurity)
	}
	return pod
}

// internalTokenVolumeSpec is the projected ServiceAccount token with audience InternalAudience
// (spec §9). Only token-claim and the sidecar mount it, never cs2; the pod keeps the
// ServiceAccount Agones sets.
func internalTokenVolumeSpec() corev1.Volume {
	return corev1.Volume{
		Name: internalTokenVolume,
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			DefaultMode: new(int32(0o440)),
			Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
				Audience:          InternalAudience,
				ExpirationSeconds: new(internalTokenExpiry),
				Path:              "token",
			}}},
		}},
	}
}

// addTokenClaim adds the token-claim init container (first, before rcon-init) with the projected
// ServiceAccount token (spec §9).
func addTokenClaim(pod *corev1.PodSpec, cfg FleetConfig, sharedMount, noTokenMount, internalTokenMount corev1.VolumeMount,
	security *corev1.SecurityContext) {
	claim := corev1.Container{
		Name:  tokenClaimContainer,
		Image: cfg.SpawnpointImage,
		Args: withLogArgs(cfg.LogArgs,
			"--role="+RoleTokenClaim,
			"--internal-api-url="+cfg.InternalAPIURL,
			"--internal-token-file="+InternalTokenFile,
			"--steam-token-file="+SteamTokenFile,
		),
		Env: []corev1.EnvVar{{Name: GameServerNameEnv, ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"},
		}}},
		Resources:                guaranteed(sidecarCPU, sidecarMemory),
		VolumeMounts:             []corev1.VolumeMount{sharedMount, noTokenMount, internalTokenMount},
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		SecurityContext:          security,
	}
	pod.InitContainers = append([]corev1.Container{claim}, pod.InitContainers...)
}

// cs2Env is the environment of the cs2 container: the template's env sorted by key, then the
// variables the controller manages (spec §9). CS2_PORT and TV_PORT are fixed because the Service
// exposes exactly these ports.
func cs2Env(tpl *spawnpointv1alpha1.ServerTemplate, tokenRequired bool) []corev1.EnvVar {
	managed := []corev1.EnvVar{{Name: "CS2_SKIP_UPDATE", Value: "1"}}
	if _, ok := tpl.Spec.Env["CS2_SERVER_HIBERNATE"]; !ok {
		managed = append(managed, corev1.EnvVar{Name: "CS2_SERVER_HIBERNATE", Value: "0"})
	}
	if tpl.Spec.ConfigBundleURL != "" {
		managed = append(managed, corev1.EnvVar{Name: "CS2_CFG_URL", Value: tpl.Spec.ConfigBundleURL})
	}
	managed = append(managed,
		corev1.EnvVar{Name: "CS2_PORT", Value: strconv.Itoa(GamePort)},
		corev1.EnvVar{Name: "TV_PORT", Value: strconv.Itoa(TVPort)},
		corev1.EnvVar{Name: "SPAWNPOINT_SHARED_DIR", Value: SharedDir},
	)
	if tokenRequired {
		managed = append(managed, corev1.EnvVar{Name: SteamTokenEnv, Value: string(spawnpointv1alpha1.SteamTokenRequired)})
	}
	var env []corev1.EnvVar
	for _, k := range slices.Sorted(maps.Keys(tpl.Spec.Env)) {
		if slices.ContainsFunc(managed, func(e corev1.EnvVar) bool { return e.Name == k }) {
			continue
		}
		env = append(env, corev1.EnvVar{Name: k, Value: tpl.Spec.Env[k]})
	}
	return append(env, managed...)
}

// newFleetAutoscaler returns the Buffer autoscaler of a template with bufferSize > 0 (spec §6.2):
// Agones keeps max(minReplicas, allocated + bufferSize) servers, at most maxReplicas. The caller sets
// the controller reference.
func newFleetAutoscaler(tpl *spawnpointv1alpha1.ServerTemplate, cfg FleetConfig) *autoscalingv1.FleetAutoscaler {
	buffer := bufferSize(tpl)
	fas := &autoscalingv1.FleetAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tpl.Name,
			Namespace: tpl.Namespace,
			Labels:    templateLabels(tpl, ComponentFleet),
		},
		Spec: autoscalingv1.FleetAutoscalerSpec{
			FleetName: tpl.Name,
			Policy: autoscalingv1.FleetAutoscalerPolicy{
				Type: autoscalingv1.BufferPolicyType,
				Buffer: &autoscalingv1.BufferPolicy{
					BufferSize:  intstr.FromInt32(buffer),
					MinReplicas: minReplicas(tpl),
					MaxReplicas: maxServers(tpl, cfg.MaxReplicas),
				},
			},
		},
	}
	fas.Annotations = map[string]string{AnnotationSpecHash: specHash(fas.Spec)}
	return fas
}

// gameServerServiceName is the name of a GameServer's Service: the GameServer's name, or a
// shortened form with a hash if that is no valid DNS label.
func gameServerServiceName(gsName string) string {
	if len(validation.IsDNS1035Label(gsName)) == 0 {
		return gsName
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(gsName))
	hash := fmt.Sprintf("%08x", h.Sum32())
	return "gs-" + hash
}

// newGameServerService returns the LoadBalancer Service of a GameServer (spec §6.2). The caller
// sets the owner reference.
func newGameServerService(tpl *spawnpointv1alpha1.ServerTemplate, gs *agonesv1.GameServer, pool string) *corev1.Service {
	labels := templateLabels(tpl, ComponentGameServerService)
	if len(validation.IsValidLabelValue(gs.Name)) == 0 {
		labels[LabelGameServer] = gs.Name
	}
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        gameServerServiceName(gs.Name),
			Namespace:   gs.Namespace,
			Labels:      labels,
			Annotations: map[string]string{AnnotationMetalLBPool: pool},
		},
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyLocal,
			Selector:              map[string]string{agonesv1.GameServerPodLabel: gs.Name},
			Ports: []corev1.ServicePort{
				{Name: "game-udp", Port: GamePort, TargetPort: intstr.FromInt32(GamePort), Protocol: corev1.ProtocolUDP},
				{Name: "rcon-tcp", Port: GamePort, TargetPort: intstr.FromInt32(GamePort), Protocol: corev1.ProtocolTCP},
				{Name: "tv-udp", Port: TVPort, TargetPort: intstr.FromInt32(TVPort), Protocol: corev1.ProtocolUDP},
			},
		},
	}
}

// serviceIP returns the first IP MetalLB assigned to a Service, or "".
func serviceIP(svc *corev1.Service) string {
	for _, ing := range svc.Status.LoadBalancer.Ingress {
		if ing.IP != "" {
			return ing.IP
		}
	}
	return ""
}
