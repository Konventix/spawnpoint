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

// Package ui is the read-only status page of Spawnpoint (role ui, spec §13 "Status-Oberfläche"):
// server-rendered HTML over an informer cache, plus /api/ui/summary as JSON. From the game namespace
// it reads the four CRDs, Agones GameServers and Fleets, the per-GameServer Services,
// WebhookGaveUp events and the version watcher's heartbeat ConfigMap; from the release namespace (where Spawnpoint runs) only the controller's
// leader election Lease and the api Deployment; never Secrets.
package ui

import (
	"fmt"
	"time"

	// Europe/Berlin must load in the distroless image, which has no zoneinfo.
	_ "time/tzdata"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/versionwatch"
)

// Defaults of the ui flags.
const (
	DefaultBindAddress = ":8080"
	// DefaultLeaderLease is the controller's leader election Lease (LeaderElectionID in cmd/main.go).
	DefaultLeaderLease   = "f059856e.sxcs.de"
	DefaultAPIDeployment = "spawnpoint-api"
	// DefaultAddressPoolSize is the size of the MetalLB pool gameserver (10.99.142.110-150, spec §6.2).
	DefaultAddressPoolSize = 41
	DefaultWebhookWindow   = time.Hour
	DefaultTimeZone        = "Europe/Berlin"
	DefaultRefresh         = 10 * time.Second
	// DefaultWatcherStaleAfter is how old the version watcher's last successful run may be (it runs
	// every 5 minutes); the alert SpawnpointVersionWatcherStale uses the same default.
	DefaultWatcherStaleAfter = 30 * time.Minute

	// EventWebhookGaveUp is the reason of the Warning event the controller records when it gives up
	// a webhook (spec §6.1, internal/controller EventWebhookGaveUp).
	EventWebhookGaveUp = "WebhookGaveUp"
	// ServiceComponent is the app.kubernetes.io/component label of the per-GameServer Services.
	ServiceComponent = "gameserver-service"
	labelComponent   = "app.kubernetes.io/component"
)

// Config is what the page shows and how it judges health.
type Config struct {
	// Namespace is the game namespace: the Spawnpoint resources and what the controller manages.
	Namespace string
	// ReleaseNamespace is where Spawnpoint itself runs (controller Lease, api Deployment). Empty
	// means Namespace.
	ReleaseNamespace string
	// LeaderLease is the name of the controller's leader election Lease in ReleaseNamespace.
	LeaderLease string
	// APIDeployment is the name of the api Deployment in ReleaseNamespace.
	APIDeployment string
	// AddressPoolSize is the number of addresses in the MetalLB pool of the game servers.
	AddressPoolSize int
	// WebhookWindow is how far back WebhookGaveUp events count as recent.
	WebhookWindow time.Duration
	// Location is the time zone of every displayed time.
	Location *time.Location
	// Refresh is the auto-refresh interval of the pages.
	Refresh time.Duration
	// WatcherStaleAfter is how old the version watcher's last successful run may be before the
	// page warns.
	WatcherStaleAfter time.Duration
}

// DefaultConfig returns the defaults for namespace ns.
func DefaultConfig(ns string) Config {
	loc, err := time.LoadLocation(DefaultTimeZone)
	if err != nil {
		loc = time.UTC
	}
	return Config{
		Namespace:       ns,
		LeaderLease:     DefaultLeaderLease,
		APIDeployment:   DefaultAPIDeployment,
		AddressPoolSize: DefaultAddressPoolSize,
		WebhookWindow:   DefaultWebhookWindow,
		Location:        loc,
		Refresh:         DefaultRefresh,

		WatcherStaleAfter: DefaultWatcherStaleAfter,
	}
}

// Release returns the release namespace: ReleaseNamespace, or Namespace if that is empty.
func (c Config) Release() string {
	if c.ReleaseNamespace != "" {
		return c.ReleaseNamespace
	}
	return c.Namespace
}

// Validate checks the configuration.
func (c Config) Validate() error {
	switch {
	case c.Namespace == "":
		return fmt.Errorf("namespace is empty")
	case c.LeaderLease == "":
		return fmt.Errorf("leader lease name is empty")
	case c.APIDeployment == "":
		return fmt.Errorf("api deployment name is empty")
	case c.AddressPoolSize < 1:
		return fmt.Errorf("address pool size %d, want at least 1", c.AddressPoolSize)
	case c.WebhookWindow <= 0:
		return fmt.Errorf("webhook window %s, want > 0", c.WebhookWindow)
	case c.Location == nil:
		return fmt.Errorf("time zone missing")
	case c.Refresh < 5*time.Second:
		return fmt.Errorf("refresh %s, want at least 5s", c.Refresh)
	case c.WatcherStaleAfter <= 0:
		return fmt.Errorf("version watcher stale-after %s, want > 0", c.WatcherStaleAfter)
	}
	return nil
}

// WatchedObjects are the types the page reads, one informer each. The ui role's RBAC
// (rbac.go) grants exactly these; Secrets are not among them.
func WatchedObjects() []client.Object {
	return []client.Object{
		&spawnpointv1alpha1.ServerTemplate{},
		&spawnpointv1alpha1.GameBuild{},
		&spawnpointv1alpha1.ServerLease{},
		&spawnpointv1alpha1.SteamServerAccount{},
		&agonesv1.GameServer{},
		&agonesv1.Fleet{},
		&corev1.Service{},
		&coordinationv1.Lease{},
		&appsv1.Deployment{},
		&eventsv1.Event{},
		&corev1.ConfigMap{},
	}
}

// StripCached is the cache transform of the ui role: it drops what the page never shows before an
// object is stored, so the process does not even hold it in memory. GameServers lose the RCON
// password annotation (spec §9) and their pod template, Fleets their pod template; managed fields
// go everywhere.
func StripCached(obj any) (any, error) {
	if o, ok := obj.(client.Object); ok {
		o.SetManagedFields(nil)
	}
	switch o := obj.(type) {
	case *agonesv1.GameServer:
		delete(o.Annotations, spawnpointv1alpha1.AnnotationRCONPassword)
		o.Spec.Template = corev1.PodTemplateSpec{}
	case *agonesv1.Fleet:
		o.Spec.Template = agonesv1.GameServerTemplateSpec{}
	case *appsv1.Deployment:
		o.Spec.Template = corev1.PodTemplateSpec{}
	}
	return obj, nil
}

// CacheOptions is the informer cache of the ui role: the game namespace cfg.Namespace, StripCached on
// every object, and for the shared kinds only what the page needs: the per-GameServer Services and
// the WebhookGaveUp events (not every Agones event of the namespace). The leader election Lease and
// the api Deployment are cached by name in the release namespace only, so the role needs no Lease or
// Deployment access in the game namespace and nothing else in the release namespace. Of the ConfigMaps
// only the version watcher's heartbeat is cached, by name. Secrets are not in WatchedObjects and the
// RBAC has none.
func CacheOptions(cfg Config) cache.Options {
	byName := func(name string) cache.ByObject {
		return cache.ByObject{
			Namespaces: map[string]cache.Config{cfg.Release(): {}},
			Field:      fields.OneTermEqualSelector("metadata.name", name),
		}
	}
	return cache.Options{
		DefaultNamespaces: map[string]cache.Config{cfg.Namespace: {}},
		DefaultTransform:  StripCached,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Service{}:       {Label: labels.SelectorFromSet(labels.Set{labelComponent: ServiceComponent})},
			&coordinationv1.Lease{}: byName(cfg.LeaderLease),
			&appsv1.Deployment{}:    byName(cfg.APIDeployment),
			&eventsv1.Event{}:       {Field: fields.OneTermEqualSelector("reason", EventWebhookGaveUp)},
			&corev1.ConfigMap{}:     {Field: fields.OneTermEqualSelector("metadata.name", versionwatch.HeartbeatConfigMap)},
		},
	}
}
