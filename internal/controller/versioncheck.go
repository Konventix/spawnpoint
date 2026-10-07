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
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/steam"
)

// DefaultSteamVersionCheckInterval is the default of --steam-version-check-interval.
const DefaultSteamVersionCheckInterval = 10 * time.Minute

// Reasons of the GameBuild condition UpToDate (spec §6.4).
const (
	ReasonSteamUpToDate      = "SteamUpToDate"
	ReasonSteamRequiresNewer = "SteamRequiresNewer"
)

// UpToDateChecker asks Steam whether a server version is current (steam.VersionChecker).
type UpToDateChecker interface {
	UpToDateCheck(ctx context.Context, appID int32, version string) (steam.VersionStatus, error)
}

// BuildVersionChecker is the controller's periodic version check (spec §6.4): every Interval it
// asks Steam (ISteamApps/UpToDateCheck) whether the reportedVersion of each ServerTemplate's
// active build is still current and records the answer in the GameBuild's condition UpToDate.
// spawnpoint_template_build_up_to_date, the alert SpawnpointTemplateBuildOutdated and the status
// page read that condition. The version watcher creates the newer GameBuild independently; this
// check notices when that did not happen (watcher off or broken) and clients cannot join.
//
// Steam being unreachable changes nothing: the condition keeps its last value and the run is
// logged. It runs on the leader only (manager Runnable).
type BuildVersionChecker struct {
	Client    client.Client
	Namespace string
	Steam     UpToDateChecker
	Interval  time.Duration
	Log       logr.Logger
}

// Start runs the check right away and then every Interval until ctx ends.
func (c *BuildVersionChecker) Start(ctx context.Context) error {
	t := time.NewTicker(c.Interval)
	defer t.Stop()
	for {
		if err := c.CheckOnce(ctx); err != nil && ctx.Err() == nil {
			c.Log.Info("Steam version check incomplete; UpToDate conditions keep their last value", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// CheckOnce checks the active build of every template once. It stops at the first failed Steam
// call (Steam down or the LAN offline: the next call would fail too) and returns that error.
func (c *BuildVersionChecker) CheckOnce(ctx context.Context) error {
	templates := &spawnpointv1alpha1.ServerTemplateList{}
	if err := c.Client.List(ctx, templates, client.InNamespace(c.Namespace)); err != nil {
		return fmt.Errorf("list ServerTemplates: %w", err)
	}
	var active []string
	for _, t := range templates.Items {
		if t.Status.ActiveBuild != "" && !slices.Contains(active, t.Status.ActiveBuild) {
			active = append(active, t.Status.ActiveBuild)
		}
	}
	slices.Sort(active)
	type key struct {
		appID   int32
		version string
	}
	answers := map[key]steam.VersionStatus{}
	for _, name := range active {
		gb := &spawnpointv1alpha1.GameBuild{}
		if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: name}, gb); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("get GameBuild %s: %w", name, err)
		}
		version := gb.Status.ReportedVersion
		if version == "" || !gb.DeletionTimestamp.IsZero() {
			continue
		}
		k := key{gb.Spec.SteamAppID, version}
		st, ok := answers[k]
		if !ok {
			var err error
			if st, err = c.Steam.UpToDateCheck(ctx, k.appID, k.version); err != nil {
				return fmt.Errorf("gamebuild %s version %s: %w", name, version, err)
			}
			answers[k] = st
		}
		if err := c.record(ctx, client.ObjectKeyFromObject(gb), version, st); err != nil {
			return err
		}
	}
	return nil
}

// upToDateCondition is the condition UpToDate for Steam's answer about version.
func upToDateCondition(version string, st steam.VersionStatus, generation int64) metav1.Condition {
	c := metav1.Condition{Type: spawnpointv1alpha1.GameBuildConditionUpToDate, ObservedGeneration: generation}
	switch {
	case st.UpToDate:
		c.Status, c.Reason, c.Message = metav1.ConditionTrue, ReasonSteamUpToDate,
			fmt.Sprintf("Steam accepts version %s", version)
	case st.RequiredVersion != "":
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, ReasonSteamRequiresNewer,
			fmt.Sprintf("Steam requires version %s, this build reports %s", st.RequiredVersion, version)
	default:
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, ReasonSteamRequiresNewer,
			fmt.Sprintf("Steam no longer accepts version %s: %s", version, st.Message)
	}
	return c
}

// record sets the condition UpToDate of the GameBuild if it changed. The patch carries the
// resourceVersion (the conditions list is replaced as a whole), so it retries on conflicts with a
// fresh copy instead of overwriting the build controller's conditions.
func (c *BuildVersionChecker) record(ctx context.Context, key client.ObjectKey, version string, st steam.VersionStatus) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		gb := &spawnpointv1alpha1.GameBuild{}
		if err := c.Client.Get(ctx, key, gb); err != nil {
			return client.IgnoreNotFound(err)
		}
		if gb.Status.ReportedVersion != version {
			return nil
		}
		before := gb.DeepCopy()
		cond := upToDateCondition(version, st, gb.Generation)
		if !meta.SetStatusCondition(&gb.Status.Conditions, cond) {
			return nil
		}
		if err := c.Client.Status().Patch(ctx, gb, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		c.Log.Info("GameBuild version checked against Steam", "gamebuild", key.Name, "upToDate", st.UpToDate,
			"reportedVersion", version, "requiredVersion", st.RequiredVersion)
		return nil
	})
}
