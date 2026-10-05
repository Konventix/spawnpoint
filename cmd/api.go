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
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/auth"
)

const roleAPI = "api"

// apiOptions are the flags of the api role.
type apiOptions struct {
	BindAddress string
	Namespace   string
	IssuerURL   string
	Audience    string
	// InternalBindAddress serves the internal endpoints (token claim); empty disables them.
	InternalBindAddress      string
	InternalAudience         string
	GameServerServiceAccount string
	// MaxEventStreams caps the open SSE streams of this replica.
	MaxEventStreams int
}

// runAPI runs the REST API (spec §7): stateless, no leader election, a cache of the Spawnpoint
// resources in one namespace (Secrets are never cached). Health, readiness and metrics are served
// on the API listener. It returns the process exit code.
func runAPI(o apiOptions) int {
	log := ctrl.Log.WithName("api")
	verifier, err := auth.New(auth.Config{IssuerURL: o.IssuerURL, Audience: o.Audience})
	if err != nil {
		log.Error(err, "Invalid OIDC configuration (--oidc-issuer-url, --oidc-audience)")
		return 2
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		LeaderElection:         false,
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{o.Namespace: {}}},
		Client:                 client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}},
	})
	if err != nil {
		log.Error(err, "Failed to create the manager")
		return 1
	}
	ctx := ctrl.SetupSignalHandler()
	hub := api.NewHub()
	// Informers are created up front, so readiness means they have synced and the SSE stream sees
	// every phase change from the start.
	if err := hub.Watch(ctx, mgr.GetCache()); err != nil {
		log.Error(err, "Failed to watch ServerLeases and GameBuilds")
		return 1
	}
	if _, err := mgr.GetCache().GetInformer(ctx, &spawnpointv1alpha1.ServerTemplate{}); err != nil {
		log.Error(err, "Failed to watch ServerTemplates")
		return 1
	}
	var synced atomic.Bool
	if err := mgr.Add(syncWaiter{cache: mgr.GetCache(), synced: &synced}); err != nil {
		log.Error(err, "Failed to add the cache sync check")
		return 1
	}
	if err := mgr.Add(verifier); err != nil {
		log.Error(err, "Failed to add the OIDC key loader")
		return 1
	}
	srv := &api.Server{
		Client:      mgr.GetClient(),
		APIReader:   mgr.GetAPIReader(),
		Namespace:   o.Namespace,
		Verifier:    verifier,
		Events:      hub,
		CacheSynced: synced.Load,
		MaxStreams:  o.MaxEventStreams,
		Log:         log,
		Audit:       ctrl.Log.WithName("audit"),
	}
	handler, err := srv.Handler()
	if err != nil {
		log.Error(err, "Failed to build the HTTP handler")
		return 1
	}
	if err := mgr.Add(httpRunnable{addr: o.BindAddress, handler: handler}); err != nil {
		log.Error(err, "Failed to add the HTTP server")
		return 1
	}
	if o.InternalBindAddress != "" {
		internal := &api.InternalServer{
			Client:         mgr.GetClient(),
			APIReader:      mgr.GetAPIReader(),
			Namespace:      o.Namespace,
			ServiceAccount: o.GameServerServiceAccount,
			Audience:       o.InternalAudience,
			Reviewer:       api.KubeTokenReviewer{Client: mgr.GetClient()},
			Log:            log.WithName("internal"),
			Audit:          ctrl.Log.WithName("audit"),
		}
		internalHandler, err := internal.Handler()
		if err != nil {
			log.Error(err, "Failed to build the internal HTTP handler")
			return 1
		}
		if err := mgr.Add(httpRunnable{addr: o.InternalBindAddress, handler: internalHandler, writeTimeout: time.Minute}); err != nil {
			log.Error(err, "Failed to add the internal HTTP server")
			return 1
		}
		log.Info("Serving internal endpoints", "address", o.InternalBindAddress, "audience", o.InternalAudience,
			"serviceAccount", o.GameServerServiceAccount)
	}
	log.Info("Starting API", "address", o.BindAddress, "namespace", o.Namespace, "issuer", o.IssuerURL)
	if err := mgr.Start(ctx); err != nil {
		log.Error(err, "API stopped")
		return 1
	}
	return 0
}

// syncWaiter flips synced once the informer caches have synced.
type syncWaiter struct {
	cache  cache.Cache
	synced *atomic.Bool
}

func (s syncWaiter) Start(ctx context.Context) error {
	if s.cache.WaitForCacheSync(ctx) {
		s.synced.Store(true)
	}
	return nil
}

func (syncWaiter) NeedLeaderElection() bool { return false }

// httpRunnable serves the API until the manager stops. Request contexts derive from the manager's
// context, so open SSE streams end on shutdown.
type httpRunnable struct {
	addr    string
	handler http.Handler
	// writeTimeout is 0 for the REST listener (SSE streams stay open).
	writeTimeout time.Duration
}

func (h httpRunnable) Start(ctx context.Context) error {
	srv := &http.Server{
		Addr:              h.addr,
		Handler:           h.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// No WriteTimeout on the REST listener: the SSE stream stays open.
		WriteTimeout: h.writeTimeout,
		IdleTimeout:  2 * time.Minute,
		BaseContext:  func(net.Listener) context.Context { return ctx },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (httpRunnable) NeedLeaderElection() bool { return false }
