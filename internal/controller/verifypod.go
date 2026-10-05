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
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/verifier"
)

// cs2EntryScript is the patched entry.sh of the joedwards32/cs2 image (spec §9). Spawnpoint owns
// it and keeps it in the EntryConfigMapName ConfigMap.
//
//go:embed assets/cs2-entry.sh
var cs2EntryScript string

const (
	// ComponentVerify is the LabelComponent value of the verification test pod and its Secret.
	ComponentVerify = "gamebuild-verify"
	// EntryConfigMapName is the ConfigMap with the patched entry.sh. It has no owner: test pods
	// and (from M5) the fleets of all templates mount it, so it outlives every GameBuild.
	EntryConfigMapName = "spawnpoint-cs2-entry"
	entryConfigMapKey  = "entry.sh"
	// entryPath is where the image's CMD (bash entry.sh in /home/steam) looks for the script.
	entryPath = "/home/steam/entry.sh"

	verifyNameSuffix  = "-verify"
	cs2Container      = "cs2"
	verifierContainer = "verifier"
	rconPasswordKey   = "password"
	rconPort          = 27015
	gameVolume        = "game"
	entryVolume       = "entry"

	// RoleBuildVerifier and RoleFakeCS2 are the --role values of the Spawnpoint image in the
	// test pod.
	RoleBuildVerifier = "build-verifier"
	RoleFakeCS2       = "fake-cs2"
)

// The verifier container is tiny; it gets fixed requests equal to limits so the test pod stays in
// the Guaranteed QoS class.
var (
	verifierCPU    = resource.MustParse("100m")
	verifierMemory = resource.MustParse("64Mi")
)

// verifyName returns the name of the test pod and its RCON Secret: "<name>-verify".
func verifyName(gameBuildName string) string {
	return childName(gameBuildName, verifyNameSuffix)
}

// verifierTimeout is the verifier's own deadline: shorter than the controller's, so a server that
// never answers ends with the verifier's error message rather than the controller's timeout.
func verifierTimeout(total time.Duration) time.Duration {
	return (total * 9 / 10).Round(time.Second)
}

// newRCONPassword returns a random RCON password. Hex only, because entry.sh passes it through
// eval and sed.
func newRCONPassword() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// newRCONSecret returns the Secret with the RCON password of the test pod. The caller sets the
// controller reference.
func newRCONSecret(gb *spawnpointv1alpha1.GameBuild, password string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      verifyName(gb.Name),
			Namespace: gb.Namespace,
			Labels:    gameBuildLabels(gb, ComponentVerify),
		},
		Type:      corev1.SecretTypeOpaque,
		Immutable: new(true),
		Data:      map[string][]byte{rconPasswordKey: []byte(password)},
	}
}

// newEntryConfigMap returns the ConfigMap with the patched entry.sh.
func newEntryConfigMap(namespace string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      EntryConfigMapName,
			Namespace: namespace,
			Labels:    map[string]string{labelName: appName, labelManagedBy: appName},
		},
		Data: map[string]string{entryConfigMapKey: cs2EntryScript},
	}
}

func rconPasswordEnv(name, secretName string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
		Key:                  rconPasswordKey,
	}}}
}

func guaranteed(cpu, memory resource.Quantity) corev1.ResourceRequirements {
	l := corev1.ResourceList{corev1.ResourceCPU: cpu, corev1.ResourceMemory: memory}
	return corev1.ResourceRequirements{Requests: l, Limits: l.DeepCopy()}
}

// newVerifyPod returns the test pod of a GameBuild (spec §6.3 step 4): a CS2 server on a clone of
// the build snapshot and the verifier next to it. The caller sets the controller reference.
func newVerifyPod(gb *spawnpointv1alpha1.GameBuild, cfg BuildConfig, snapshotName string, size resource.Quantity) *corev1.Pod {
	name := verifyName(gb.Name)
	labels := gameBuildLabels(gb, ComponentVerify)
	uid := int64(1000)
	noEscalation := &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		Capabilities:             dropAllCapabilities(),
	}

	server := corev1.Container{
		Name:  cs2Container,
		Image: cfg.CS2Image,
		Env: []corev1.EnvVar{
			// Game files come from the snapshot clone, never from steamcmd in the pod.
			{Name: "CS2_SKIP_UPDATE", Value: "1"},
			{Name: "CS2_SERVER_HIBERNATE", Value: "0"},
			// LAN mode: the test server needs no GSLT (spec §19).
			{Name: "CS2_LAN", Value: "1"},
			{Name: "CS2_SERVERNAME", Value: "spawnpoint verify " + gb.Name},
			{Name: "CS2_PORT", Value: strconv.Itoa(rconPort)},
			rconPasswordEnv("CS2_RCONPW", name),
		},
		Ports: []corev1.ContainerPort{
			{Name: "game-udp", ContainerPort: rconPort, Protocol: corev1.ProtocolUDP},
			{Name: "rcon-tcp", ContainerPort: rconPort, Protocol: corev1.ProtocolTCP},
		},
		Resources: guaranteed(cfg.VerifyCPU, cfg.VerifyMemory),
		VolumeMounts: []corev1.VolumeMount{
			{Name: gameVolume, MountPath: installDir},
			{Name: entryVolume, MountPath: entryPath, SubPath: entryConfigMapKey, ReadOnly: true},
		},
		// Only what the container writes there, never its logs (they could echo settings).
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		SecurityContext:          noEscalation,
	}
	if cfg.VerifyFakeServer {
		server.Image = cfg.SpawnpointImage
		server.Args = []string{
			"--role=" + RoleFakeCS2,
			fmt.Sprintf("--rcon-listen=:%d", rconPort),
			"--install-dir=" + installDir,
			"--app-id=" + strconv.Itoa(int(gb.Spec.SteamAppID)),
		}
		server.Args = append(server.Args, cfg.LogArgs...)
		server.Env = []corev1.EnvVar{rconPasswordEnv(verifier.PasswordEnv, name)}
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: gb.Namespace,
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			ImagePullSecrets:              cfg.ImagePullSecrets,
			AutomountServiceAccountToken:  new(false),
			EnableServiceLinks:            new(false),
			TerminationGracePeriodSeconds: new(int64(10)),
			NodeSelector:                  cfg.VerifyNodeSelector,
			Tolerations:                   cfg.VerifyTolerations,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:           &uid,
				RunAsGroup:          &uid,
				FSGroup:             &uid,
				RunAsNonRoot:        new(true),
				FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
				SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{
				server,
				{
					Name:  verifierContainer,
					Image: cfg.SpawnpointImage,
					Args: withLogArgs(cfg.LogArgs,
						"--role="+RoleBuildVerifier,
						fmt.Sprintf("--rcon-address=127.0.0.1:%d", rconPort),
						"--rcon-timeout="+verifierTimeout(cfg.VerifyTimeout).String(),
					),
					Env:                      []corev1.EnvVar{rconPasswordEnv(verifier.PasswordEnv, name)},
					Resources:                guaranteed(verifierCPU, verifierMemory),
					TerminationMessagePolicy: corev1.TerminationMessageReadFile,
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: new(false),
						ReadOnlyRootFilesystem:   new(true),
						Capabilities:             dropAllCapabilities(),
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: gameVolume,
					VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							ObjectMeta: metav1.ObjectMeta{Labels: labels},
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
								StorageClassName: new(cfg.VerifyStorageClass),
								DataSource: &corev1.TypedLocalObjectReference{
									APIGroup: new("snapshot.storage.k8s.io"),
									Kind:     kindVolumeSnapshot,
									Name:     snapshotName,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{corev1.ResourceStorage: size},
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
			},
		},
	}
}
