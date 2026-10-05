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

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
	"github.com/go-logr/logr"
	authenticationv1 "k8s.io/api/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/api/openapi"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/internalgen"
)

// Defaults of the internal API (spec §7, internal endpoints).
const (
	DefaultInternalAudience  = "spawnpoint-internal"
	DefaultGameServerSA      = "agones-sdk"
	internalRealm            = "spawnpoint-internal"
	extraPodName             = "authentication.kubernetes.io/pod-name"
	extraPodUID              = "authentication.kubernetes.io/pod-uid"
	poolExhaustedRetryAfter  = 10
	defaultClaimRounds       = 10
	internalRequestBodyLimit = 4 << 10
)

// The problem types of the internal contract (api/openapi/internal.yaml).
var (
	ptGameServerMismatch = problemType{"game-server-mismatch", http.StatusForbidden, "Game server does not match token"}
	ptTokenPoolExhausted = problemType{"token-pool-exhausted", http.StatusServiceUnavailable, "No free Steam server account"}
)

// TokenReviewer authenticates a ServiceAccount token for audiences.
type TokenReviewer interface {
	Review(ctx context.Context, token string, audiences []string) (*authenticationv1.TokenReviewStatus, error)
}

// KubeTokenReviewer asks the Kubernetes API (TokenReview, cluster-scoped: the api role's only
// cluster permission, spec §7).
type KubeTokenReviewer struct {
	Client client.Client
}

// Review creates a TokenReview.
func (k KubeTokenReviewer) Review(ctx context.Context, token string, audiences []string) (*authenticationv1.TokenReviewStatus, error) {
	tr := &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: audiences}}
	if err := k.Client.Create(ctx, tr); err != nil {
		return nil, err
	}
	return &tr.Status, nil
}

// InternalServer implements the internal API (internalgen.StrictServerInterface): the token claim
// and the RCON password of the game server pods (spec §7, §6.5, §9).
type InternalServer struct {
	// Client patches the status of SteamServerAccounts and creates RCON password Secrets.
	Client client.Client
	// APIReader reads pods, GameServers, SteamServerAccounts, token and RCON Secrets past any cache.
	APIReader client.Reader
	// Namespace of the game servers and the token pool.
	Namespace string
	// ServiceAccount is the ServiceAccount of the game server pods (DefaultGameServerSA).
	ServiceAccount string
	// Audience the projected tokens must carry (DefaultInternalAudience).
	Audience string
	// Reviewer authenticates the tokens.
	Reviewer TokenReviewer
	// Log is the request log; Audit receives one line per call, never with the token or password.
	Log   logr.Logger
	Audit logr.Logger
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

var _ internalgen.StrictServerInterface = (*InternalServer)(nil)

func (s *InternalServer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// LoadInternalContract parses the embedded internal contract for routing and validation.
func LoadInternalContract() (*openapi3.T, error) {
	doc, err := openapi3.NewLoader().LoadFromData(openapi.Internal)
	if err != nil {
		return nil, err
	}
	doc.Servers = nil
	return doc, nil
}

// Handler returns the HTTP handler of the internal listener: only the operations of the internal
// contract, each behind TokenReview and request validation.
func (s *InternalServer) Handler() (http.Handler, error) {
	doc, err := LoadInternalContract()
	if err != nil {
		return nil, fmt.Errorf("loading the internal OpenAPI contract: %w", err)
	}
	router, err := legacy.NewRouter(doc)
	if err != nil {
		return nil, fmt.Errorf("building the internal router: %w", err)
	}
	strict := internalgen.NewStrictHandlerWithOptions(s, nil, internalgen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			_ = blankProblem(r.Context(), http.StatusBadRequest, "malformed request body").write(w)
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			s.Log.Error(err, "Handler failed", "path", r.URL.Path)
			_ = blankProblem(r.Context(), http.StatusInternalServerError, "internal error").write(w)
		},
	})
	ops := http.NewServeMux()
	internalgen.HandlerWithOptions(strict, internalgen.StdHTTPServerOptions{
		BaseRouter: ops,
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			_ = blankProblem(r.Context(), http.StatusBadRequest, err.Error()).write(w)
		},
	})
	return &internalGate{server: s, router: router, next: ops}, nil
}

// podIdentity is the caller as the TokenReview reported it.
type podIdentity struct {
	username string
	podName  string
	podUID   string
}

const identityKey ctxKey = 1

// internalGate routes a request through the internal contract: unknown routes 404/405, then the
// TokenReview, then request validation, then the operation. Bodies are never logged.
type internalGate struct {
	server *InternalServer
	router routers.Router
	next   http.Handler
}

func (g *internalGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ctx := withInstance(r.Context(), r.URL.Path)
	r = r.WithContext(ctx)
	rec := &statusRecorder{ResponseWriter: w}
	operation := "unknown"
	defer func() {
		requestsTotal.WithLabelValues(operation, strconv.Itoa(rec.status())).Inc()
		requestDuration.WithLabelValues(operation).Observe(time.Since(start).Seconds())
	}()
	r.Body = http.MaxBytesReader(rec, r.Body, internalRequestBodyLimit)

	route, pathParams, err := g.router.FindRoute(r)
	if err != nil {
		status := http.StatusNotFound
		if errors.Is(err, routers.ErrMethodNotAllowed) || strings.Contains(err.Error(), routers.ErrMethodNotAllowed.Error()) {
			status = http.StatusMethodNotAllowed
		}
		_ = blankProblem(ctx, status, fmt.Sprintf("%s %s is not an operation of this API", r.Method, r.URL.Path)).write(rec)
		return
	}
	operation = route.Operation.OperationID

	id, prob := g.authenticate(r)
	if prob != nil {
		_ = prob.write(rec)
		return
	}
	ctx = context.WithValue(ctx, identityKey, id)
	r = r.WithContext(ctx)

	if err := openapi3filter.ValidateRequest(ctx, &openapi3filter.RequestValidationInput{
		Request:    r,
		PathParams: pathParams,
		Route:      route,
		Options: &openapi3filter.Options{
			MultiError:          true,
			SkipSettingDefaults: true,
			AuthenticationFunc:  openapi3filter.NoopAuthenticationFunc,
		},
	}); err != nil {
		// The internal contract has no 422: every invalid request is a 400.
		_ = blankProblem(ctx, http.StatusBadRequest, internalValidationDetail(err)).write(rec)
		return
	}
	g.next.ServeHTTP(rec, r)
}

// internalValidationDetail summarizes validation errors without echoing values.
func internalValidationDetail(err error) string {
	var parts []string
	for _, re := range requestErrors(err) {
		if ses := schemaErrors(re.Err); len(ses) > 0 {
			for _, se := range ses {
				parts = append(parts, pointerName(se.JSONPointer())+": "+se.Reason)
			}
			continue
		}
		parts = append(parts, reason(re))
	}
	if len(parts) == 0 {
		return "invalid request"
	}
	return "invalid request: " + strings.Join(parts, "; ")
}

// authenticate reviews the bearer token (spec §7): 401 if Kubernetes does not authenticate it for
// the audience, 403 if it is not a pod-bound token of the game server ServiceAccount, 503 if the
// TokenReview fails.
func (g *internalGate) authenticate(r *http.Request) (*podIdentity, *Problem) {
	ctx := r.Context()
	s := g.server
	unauthorized := func(detail, header string) *Problem {
		return blankProblem(ctx, http.StatusUnauthorized, detail).withHeader("WWW-Authenticate", header)
	}
	h := r.Header.Get("Authorization")
	scheme, raw, ok := strings.Cut(h, " ")
	raw = strings.TrimSpace(raw)
	if h == "" || !ok || !strings.EqualFold(scheme, "Bearer") || raw == "" {
		return nil, unauthorized("a bearer token is required", fmt.Sprintf(`Bearer realm="%s"`, internalRealm))
	}
	status, err := s.Reviewer.Review(ctx, raw, []string{s.Audience})
	if err != nil {
		s.Log.Error(err, "TokenReview failed")
		return nil, unavailable(ctx, "the token cannot be reviewed right now")
	}
	invalid := fmt.Sprintf(`Bearer realm="%s", error="invalid_token"`, internalRealm)
	if !status.Authenticated {
		s.Log.V(1).Info("Rejected token", "reason", status.Error)
		return nil, unauthorized("the token is invalid or expired", invalid)
	}
	// The reviewer must confirm the audience; an empty list (an authenticator that ignores
	// spec.audiences) is not enough.
	if !slices.Contains(status.Audiences, s.Audience) {
		return nil, unauthorized("the token is not for audience "+s.Audience, invalid)
	}
	wantUser := fmt.Sprintf("system:serviceaccount:%s:%s", s.Namespace, s.ServiceAccount)
	if status.User.Username != wantUser {
		s.Log.Info("Rejected token of another identity", "user", status.User.Username)
		return nil, blankProblem(ctx, http.StatusForbidden, "only game server pods may call the internal API")
	}
	id := &podIdentity{username: status.User.Username}
	if v := status.User.Extra[extraPodName]; len(v) == 1 {
		id.podName = v[0]
	}
	if v := status.User.Extra[extraPodUID]; len(v) == 1 {
		id.podUID = v[0]
	}
	if id.podName == "" || id.podUID == "" {
		return nil, blankProblem(ctx, http.StatusForbidden, "the token is not bound to a pod")
	}
	return id, nil
}

func identityFrom(ctx context.Context) *podIdentity {
	id, _ := ctx.Value(identityKey).(*podIdentity)
	return id
}

// VisitClaimTokenResponse lets a Problem answer the claim operation.
func (p *Problem) VisitClaimTokenResponse(w http.ResponseWriter) error { return p.write(w) }
