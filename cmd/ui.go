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

package main

import (
	"flag"
	"sync/atomic"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/ui"
)

const roleUI = "ui"

// uiOptions are the flags of the ui role.
type uiOptions struct {
	BindAddress string
	Config      ui.Config
	timeZone    string
}

// bindUIFlags registers the flags of the ui role on fs.
func bindUIFlags(fs *flag.FlagSet) *uiOptions {
	o := &uiOptions{Config: ui.DefaultConfig("")}
	fs.StringVar(&o.BindAddress, "ui-bind-address", ui.DefaultBindAddress,
		"UI: listen address of the status pages, /api/ui/summary, /healthz and /readyz.")
	fs.StringVar(&o.Config.LeaderLease, "ui-leader-lease", ui.DefaultLeaderLease,
		"UI: name of the controller's leader election Lease in --release-namespace.")
	fs.StringVar(&o.Config.APIDeployment, "ui-api-deployment", ui.DefaultAPIDeployment,
		"UI: name of the api Deployment in --release-namespace.")
	fs.IntVar(&o.Config.AddressPoolSize, "ui-address-pool-size", ui.DefaultAddressPoolSize,
		"UI: number of addresses in the MetalLB pool of the game server Services.")
	fs.DurationVar(&o.Config.WebhookWindow, "ui-webhook-window", ui.DefaultWebhookWindow,
		"UI: how far back WebhookGaveUp events count as recent.")
	fs.DurationVar(&o.Config.Refresh, "ui-refresh", ui.DefaultRefresh,
		"UI: auto-refresh interval of the pages (at least 5s).")
	fs.DurationVar(&o.Config.WatcherStaleAfter, "ui-version-watcher-stale-after", ui.DefaultWatcherStaleAfter,
		"UI: warn when the version watcher's last successful run (ConfigMap spawnpoint-version-watcher) is older.")
	fs.StringVar(&o.timeZone, "ui-timezone", ui.DefaultTimeZone, "UI: IANA time zone of the displayed times.")
	return o
}

// runUI runs the read-only status page: no leader election, a cache of what the pages show in the
// game namespace plus the controller's Lease and the api Deployment in the release namespace
// (never Secrets, rbac in internal/ui/rbac.go). It returns the process exit code.
func runUI(o uiOptions) int {
	log := ctrl.Log.WithName("ui")
	loc, err := time.LoadLocation(o.timeZone)
	if err != nil {
		log.Error(err, "Invalid --ui-timezone")
		return 2
	}
	o.Config.Location = loc
	if err := o.Config.Validate(); err != nil {
		log.Error(err, "Invalid ui configuration")
		return 2
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		LeaderElection:         false,
		// Only what the pages show, never Secrets; see ui.CacheOptions.
		Cache: ui.CacheOptions(o.Config),
	})
	if err != nil {
		log.Error(err, "Failed to create the manager")
		return 1
	}
	ctx := ctrl.SetupSignalHandler()
	// Informers up front, so /readyz means every page has its data.
	for _, obj := range ui.WatchedObjects() {
		if _, err := mgr.GetCache().GetInformer(ctx, obj); err != nil {
			log.Error(err, "Failed to watch", "type", obj.GetObjectKind().GroupVersionKind().Kind)
			return 1
		}
	}
	var synced atomic.Bool
	if err := mgr.Add(syncWaiter{cache: mgr.GetCache(), synced: &synced}); err != nil {
		log.Error(err, "Failed to add the cache sync check")
		return 1
	}
	// The pages read the cache only (ui.Server refuses Secrets on top of the RBAC that has none).
	srv := &ui.Server{Reader: mgr.GetCache(), Config: o.Config, Ready: synced.Load, Log: log}
	handler, err := srv.Handler()
	if err != nil {
		log.Error(err, "Failed to build the HTTP handler")
		return 1
	}
	if err := mgr.Add(httpRunnable{addr: o.BindAddress, handler: handler, writeTimeout: 30 * time.Second}); err != nil {
		log.Error(err, "Failed to add the HTTP server")
		return 1
	}
	log.Info("Starting status UI", "address", o.BindAddress, "namespace", o.Config.Namespace,
		"releaseNamespace", o.Config.ReleaseNamespace,
		"timeZone", loc.String(), "addressPoolSize", o.Config.AddressPoolSize)
	if err := mgr.Start(ctx); err != nil {
		log.Error(err, "UI stopped")
		return 1
	}
	return 0
}
