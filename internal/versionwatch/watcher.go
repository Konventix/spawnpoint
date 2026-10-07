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
	"os"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

// LabelCreatedBy marks GameBuilds the version watcher created.
const LabelCreatedBy = "spawnpoint.sxcs.de/created-by"

// Options configure one version watcher run.
type Options struct {
	// AppInfoFile holds the output of steamcmd "+app_info_print <AppID>".
	AppInfoFile string
	Namespace   string
	Game        spawnpointv1alpha1.Game
	AppID       int32
	Branch      string
	// Now returns the time recorded in the heartbeat. Nil means time.Now.
	Now func() time.Time
}

// EnsureGameBuild makes sure GameBuild "<game>-<buildID>" exists in the namespace. It returns true
// if it created it. An existing GameBuild of that name counts as success, whatever its state:
// the name is the idempotency key (spec §6.4).
// This short-lived CronJob pod is not scraped: the controller derives spawnpoint_build_latest
// (spec §13) from the GameBuilds instead.
func EnsureGameBuild(ctx context.Context, c client.Client, namespace string, game spawnpointv1alpha1.Game,
	appID int32, branch, buildID string) (bool, error) {
	if !digits.MatchString(buildID) {
		return false, fmt.Errorf("invalid build ID %q", buildID)
	}
	gb := &spawnpointv1alpha1.GameBuild{
		ObjectMeta: metav1.ObjectMeta{
			Name:      spawnpointv1alpha1.GameBuildName(game, buildID),
			Namespace: namespace,
			Labels:    map[string]string{LabelCreatedBy: "version-watcher"},
		},
		Spec: spawnpointv1alpha1.GameBuildSpec{
			Game:       game,
			SteamAppID: appID,
			Branch:     branch,
			BuildID:    buildID,
		},
	}
	if err := c.Create(ctx, gb); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("create GameBuild %s/%s: %w", namespace, gb.Name, err)
	}
	return true, nil
}

// Run reads the app info file, extracts the branch's build ID, ensures the GameBuild exists and
// records the run in HeartbeatConfigMap. A run that fails before records nothing, so the heartbeat
// goes stale and the controller's metric and the status page show it.
func Run(ctx context.Context, c client.Client, o Options) error {
	log := logf.FromContext(ctx)
	out, err := os.ReadFile(o.AppInfoFile)
	if err != nil {
		return fmt.Errorf("read app info: %w", err)
	}
	info, err := ParseAppInfo(string(out), o.AppID)
	if err != nil {
		return err
	}
	buildID, err := info.BranchBuildID(o.Branch)
	if err != nil {
		return err
	}
	created, err := EnsureGameBuild(ctx, c, o.Namespace, o.Game, o.AppID, o.Branch, buildID)
	if err != nil {
		return err
	}
	name := spawnpointv1alpha1.GameBuildName(o.Game, buildID)
	if created {
		log.Info("Created GameBuild for new Steam build", "gamebuild", name, "branch", o.Branch, "buildId", buildID)
	} else {
		log.Info("GameBuild for current Steam build exists", "gamebuild", name, "branch", o.Branch, "buildId", buildID)
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	return RecordHeartbeat(ctx, c, o.Namespace, Heartbeat{LastSuccess: now(), Game: o.Game, AppID: o.AppID,
		Branch: o.Branch, BuildID: buildID})
}
