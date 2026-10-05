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

// Package api is the REST facade of Spawnpoint (role api, spec §7). It implements the strict
// server interface generated from api/openapi/spawnpoint.yaml (package gen) on top of the CRDs:
// it creates and reads ServerLeases, reads ServerTemplates and GameBuilds, and keeps no state of
// its own.
package api

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/auth"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
)

// TokenVerifier validates bearer tokens.
type TokenVerifier interface {
	Verify(ctx context.Context, raw string) (*auth.Principal, error)
	Ready() bool
}

// DefaultKeepAlive is the interval of the SSE keepalive comment (spec §7).
const DefaultKeepAlive = 15 * time.Second

// Server implements gen.StrictServerInterface.
type Server struct {
	// Client reads templates and builds from the informer cache and writes leases and templates.
	Client client.Client
	// APIReader reads past the cache: leases (a lease created a moment ago must be found, and list
	// pagination needs Kubernetes continue tokens) and credentials Secrets, which are never cached.
	APIReader client.Reader
	// Namespace of the Spawnpoint resources.
	Namespace string
	// Verifier validates bearer tokens.
	Verifier TokenVerifier
	// Events feeds the SSE stream.
	Events *Hub
	// CacheSynced reports whether the informer caches have synced (readiness).
	CacheSynced func() bool
	// KeepAlive is the SSE keepalive interval. 0 means DefaultKeepAlive.
	KeepAlive time.Duration
	// MaxStreams is the maximum number of open SSE streams of this replica (--api-max-event-streams).
	// 0 means DefaultMaxStreams.
	MaxStreams int
	// Log is the request log; Audit receives one line per credentials read.
	Log   logr.Logger
	Audit logr.Logger
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

var _ gen.StrictServerInterface = (*Server)(nil)

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// GetHealthz answers the liveness probe.
func (s *Server) GetHealthz(context.Context, gen.GetHealthzRequestObject) (gen.GetHealthzResponseObject, error) {
	return gen.GetHealthz200TextResponse("ok"), nil
}

// GetReadyz answers the readiness probe: informer caches synced and signing keys loaded.
func (s *Server) GetReadyz(context.Context, gen.GetReadyzRequestObject) (gen.GetReadyzResponseObject, error) {
	switch {
	case s.CacheSynced != nil && !s.CacheSynced():
		return gen.GetReadyz503TextResponse("informer caches not synced"), nil
	case s.Verifier == nil || !s.Verifier.Ready():
		return gen.GetReadyz503TextResponse("OIDC signing keys not loaded"), nil
	}
	return gen.GetReadyz200TextResponse("ok"), nil
}
