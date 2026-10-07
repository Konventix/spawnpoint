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

package versionwatch

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

// HeartbeatConfigMap is the ConfigMap in the game namespace in which every successful watcher run
// records when it asked Steam and which build it saw (spec §6.4). The controller derives
// spawnpoint_version_watcher_last_success_timestamp_seconds from it and the status page warns when it
// is old or missing: a disabled or failing watcher (no CronJob in the release namespace, steamcmd
// broken) is noticed although it creates nothing. It holds no credentials.
const HeartbeatConfigMap = "spawnpoint-version-watcher"

// Data keys of HeartbeatConfigMap.
const (
	// HeartbeatKeyLastSuccess is the time of the last successful run, RFC 3339 in UTC.
	HeartbeatKeyLastSuccess = "lastSuccess"
	HeartbeatKeyGame        = "game"
	HeartbeatKeyAppID       = "appId"
	HeartbeatKeyBranch      = "branch"
	// HeartbeatKeyBuildID is the Steam build ID of the branch at the last successful run.
	HeartbeatKeyBuildID = "buildId"
)

// Heartbeat is the content of HeartbeatConfigMap.
type Heartbeat struct {
	LastSuccess time.Time
	Game        spawnpointv1alpha1.Game
	AppID       int32
	Branch      string
	BuildID     string
}

// HeartbeatOf reads a HeartbeatConfigMap. ok is false if it has no valid lastSuccess.
func HeartbeatOf(cm *corev1.ConfigMap) (hb Heartbeat, ok bool) {
	t, err := time.Parse(time.RFC3339, cm.Data[HeartbeatKeyLastSuccess])
	if err != nil {
		return Heartbeat{}, false
	}
	hb = Heartbeat{LastSuccess: t, Game: spawnpointv1alpha1.Game(cm.Data[HeartbeatKeyGame]),
		Branch: cm.Data[HeartbeatKeyBranch], BuildID: cm.Data[HeartbeatKeyBuildID]}
	if id, err := strconv.ParseInt(cm.Data[HeartbeatKeyAppID], 10, 32); err == nil {
		hb.AppID = int32(id)
	}
	return hb, true
}

// RecordHeartbeat writes hb into HeartbeatConfigMap in namespace, creating it on the first run.
// The watcher's Role allows create on ConfigMaps and get/update on this one only.
func RecordHeartbeat(ctx context.Context, c client.Client, namespace string, hb Heartbeat) error {
	data := map[string]string{
		HeartbeatKeyLastSuccess: hb.LastSuccess.UTC().Format(time.RFC3339),
		HeartbeatKeyGame:        string(hb.Game),
		HeartbeatKeyAppID:       strconv.Itoa(int(hb.AppID)),
		HeartbeatKeyBranch:      hb.Branch,
		HeartbeatKeyBuildID:     hb.BuildID,
	}
	cm := &corev1.ConfigMap{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: HeartbeatConfigMap}, cm)
	switch {
	case apierrors.IsNotFound(err):
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      HeartbeatConfigMap,
				Namespace: namespace,
				Labels:    map[string]string{LabelCreatedBy: "version-watcher"},
			},
			Data: data,
		}
		if err := c.Create(ctx, cm); err != nil {
			return fmt.Errorf("create ConfigMap %s/%s: %w", namespace, HeartbeatConfigMap, err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("get ConfigMap %s/%s: %w", namespace, HeartbeatConfigMap, err)
	}
	cm.Data = data
	if err := c.Update(ctx, cm); err != nil {
		return fmt.Errorf("update ConfigMap %s/%s: %w", namespace, HeartbeatConfigMap, err)
	}
	return nil
}
