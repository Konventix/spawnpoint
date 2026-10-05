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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/api/openapi"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/auth"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
)

// The security scheme of the contract.
const securityScheme = "authentik"

var (
	requestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "spawnpoint_api_requests_total",
		Help: "REST API requests by operation and HTTP status code.",
	}, []string{"operation", "code"})
	requestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "spawnpoint_api_request_duration_seconds",
		Help:    "REST API request duration by operation (the SSE stream is not measured).",
		Buckets: prometheus.DefBuckets,
	}, []string{"operation"})
)

func init() {
	metrics.Registry.MustRegister(requestsTotal, requestDuration)
}

// LoadContract parses the embedded OpenAPI contract for routing and validation. The servers are
// dropped, so routes match on any host.
func LoadContract() (*openapi3.T, error) {
	doc, err := openapi3.NewLoader().LoadFromData(openapi.Spawnpoint)
	if err != nil {
		return nil, err
	}
	doc.Servers = nil
	return doc, nil
}

// Handler returns the HTTP handler of the API: the contract's operations behind authentication,
// scope check and request validation, plus /metrics.
func (s *Server) Handler() (http.Handler, error) {
	doc, err := LoadContract()
	if err != nil {
		return nil, fmt.Errorf("loading the OpenAPI contract: %w", err)
	}
	router, err := legacy.NewRouter(doc)
	if err != nil {
		return nil, fmt.Errorf("building the router: %w", err)
	}
	strict := gen.NewStrictHandlerWithOptions(s, nil, gen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			_ = blankProblem(r.Context(), http.StatusBadRequest, err.Error()).write(w)
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			s.Log.Error(err, "Handler failed", "path", r.URL.Path)
			_ = blankProblem(r.Context(), http.StatusInternalServerError, "internal error").write(w)
		},
	})
	ops := http.NewServeMux()
	gen.HandlerWithOptions(strict, gen.StdHTTPServerOptions{
		BaseRouter: ops,
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			_ = blankProblem(r.Context(), http.StatusBadRequest, err.Error()).write(w)
		},
	})
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{}))
	mux.Handle("/", &gate{server: s, router: router, next: ops})
	return mux, nil
}

// gate routes a request through the contract: unknown routes 404/405, then authentication and
// scope check for operations with security, then request validation, then the operation.
type gate struct {
	server *Server
	router routers.Router
	next   http.Handler
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ctx := withInstance(r.Context(), r.URL.Path)
	r = r.WithContext(ctx)
	rec := &statusRecorder{ResponseWriter: w}
	operation := "unknown"
	defer func() {
		requestsTotal.WithLabelValues(operation, strconv.Itoa(rec.status())).Inc()
		if operation != "streamEvents" {
			requestDuration.WithLabelValues(operation).Observe(time.Since(start).Seconds())
		}
	}()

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

	if scope, secured := requiredScope(route.Operation); secured {
		p, prob := g.authenticate(r, scope)
		if prob != nil {
			_ = prob.write(rec)
			return
		}
		ctx = auth.WithPrincipal(ctx, p)
		r = r.WithContext(ctx)
	}

	if route.Operation.RequestBody != nil && r.Body != nil {
		if prob := limitBody(r); prob != nil {
			_ = prob.write(rec)
			return
		}
	}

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
		_ = validationProblem(ctx, err).write(rec)
		return
	}
	g.next.ServeHTTP(rec, r)
}

// maxRequestBody is the largest request body the API reads (spec §7); larger bodies are 413.
const maxRequestBody = 64 << 10

// limitBody reads the request body up to maxRequestBody and puts it back for validation and the
// handler. A larger body is a 413 payload-too-large, before any validation.
func limitBody(r *http.Request) *Problem {
	ctx := r.Context()
	tooLarge := problem(ctx, ptPayloadTooLarge, fmt.Sprintf("the request body exceeds %d bytes", maxRequestBody))
	if r.ContentLength > maxRequestBody {
		return tooLarge
	}
	data, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxRequestBody))
	_ = r.Body.Close()
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return tooLarge
		}
		return blankProblem(ctx, http.StatusBadRequest, "reading the request body failed")
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	return nil
}

// requiredScope returns the scope an operation requires and whether it requires authentication.
func requiredScope(op *openapi3.Operation) (string, bool) {
	if op.Security == nil || len(*op.Security) == 0 {
		return "", false
	}
	for _, req := range *op.Security {
		if scopes, ok := req[securityScheme]; ok {
			if len(scopes) > 0 {
				return scopes[0], true
			}
			return "", true
		}
	}
	return "", true
}

// authenticate checks the bearer token and the scope.
func (g *gate) authenticate(r *http.Request, scope string) (*auth.Principal, *Problem) {
	ctx := r.Context()
	h := r.Header.Get("Authorization")
	scheme, raw, ok := strings.Cut(h, " ")
	if h == "" || !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(raw) == "" {
		return nil, blankProblem(ctx, http.StatusUnauthorized, "a bearer token is required").
			withHeader("WWW-Authenticate", `Bearer realm="spawnpoint"`)
	}
	p, err := g.server.Verifier.Verify(ctx, strings.TrimSpace(raw))
	if err != nil {
		g.server.Log.V(1).Info("Rejected bearer token", "reason", err.Error(), "path", r.URL.Path)
		return nil, blankProblem(ctx, http.StatusUnauthorized, "the bearer token is invalid or expired").
			withHeader("WWW-Authenticate", `Bearer realm="spawnpoint", error="invalid_token"`)
	}
	if scope != "" && !p.HasScope(scope) {
		return nil, problem(ctx, ptInsufficientScope, fmt.Sprintf("This operation requires scope %s.", scope)).
			withHeader("WWW-Authenticate", fmt.Sprintf(`Bearer realm="spawnpoint", error="insufficient_scope", scope="%s"`, scope))
	}
	return p, nil
}

// validationProblem maps request validation errors to problems: a missing or malformed
// Idempotency-Key is idempotency-key-missing, other parameter errors and unreadable bodies are a
// generic 400, schema violations of the body are 422 validation (spec §7).
func validationProblem(ctx context.Context, err error) *Problem {
	var params, body []gen.InvalidParam
	bodyMalformed := ""
	for _, re := range requestErrors(err) {
		switch {
		case re.Parameter != nil:
			if re.Parameter.In == openapi3.ParameterInHeader && strings.EqualFold(re.Parameter.Name, "Idempotency-Key") {
				return problem(ctx, ptIdempotencyKeyMissing,
					"POST /v1/leases requires the Idempotency-Key header (1 to 255 printable ASCII characters without spaces).").
					withInvalidParams([]gen.InvalidParam{{Name: "Idempotency-Key", Reason: reason(re)}})
			}
			params = append(params, gen.InvalidParam{Name: re.Parameter.Name, Reason: reason(re)})
		case re.RequestBody != nil || re.Input != nil:
			schemaErrs := schemaErrors(re.Err)
			if len(schemaErrs) == 0 {
				bodyMalformed = reason(re)
				continue
			}
			for _, se := range schemaErrs {
				body = append(body, gen.InvalidParam{Name: pointerName(se.JSONPointer()), Reason: se.Reason})
			}
		default:
			params = append(params, gen.InvalidParam{Name: "request", Reason: reason(re)})
		}
	}
	switch {
	case len(params) > 0:
		return blankProblem(ctx, http.StatusBadRequest, "invalid request parameters").withInvalidParams(params)
	case bodyMalformed != "":
		return blankProblem(ctx, http.StatusBadRequest, "malformed request body: "+bodyMalformed)
	case len(body) > 0:
		return problem(ctx, ptValidation, "the request body does not match the schema").withInvalidParams(body)
	}
	return blankProblem(ctx, http.StatusBadRequest, err.Error())
}

// requestErrors flattens the validation result into its request errors. A RequestError wraps the
// schema errors of its parameter or body, so it is matched before unwrapping further.
func requestErrors(err error) []*openapi3filter.RequestError {
	switch e := err.(type) { //nolint:errorlint // the structure matters, not the chain
	case *openapi3filter.RequestError:
		return []*openapi3filter.RequestError{e}
	case openapi3.MultiError:
		var out []*openapi3filter.RequestError
		for _, inner := range e {
			out = append(out, requestErrors(inner)...)
		}
		return out
	}
	return []*openapi3filter.RequestError{{Reason: err.Error()}}
}

func schemaErrors(err error) []*openapi3.SchemaError {
	switch e := err.(type) { //nolint:errorlint // the structure matters, not the chain
	case nil:
		return nil
	case *openapi3.SchemaError:
		return []*openapi3.SchemaError{e}
	case openapi3.MultiError:
		var out []*openapi3.SchemaError
		for _, inner := range e {
			out = append(out, schemaErrors(inner)...)
		}
		return out
	}
	if se, ok := errors.AsType[*openapi3.SchemaError](err); ok {
		return []*openapi3.SchemaError{se}
	}
	return nil
}

func reason(re *openapi3filter.RequestError) string {
	if ses := schemaErrors(re.Err); len(ses) > 0 {
		parts := make([]string, 0, len(ses))
		for _, se := range ses {
			parts = append(parts, se.Reason)
		}
		return strings.Join(parts, "; ")
	}
	if re.Err != nil {
		if re.Reason != "" {
			return re.Reason + ": " + re.Err.Error()
		}
		return re.Err.Error()
	}
	return re.Reason
}

// pointerName turns a JSON pointer into a dotted field name ("body" for the root).
func pointerName(p []string) string {
	if len(p) == 0 {
		return "body"
	}
	return strings.Join(p, ".")
}

// statusRecorder remembers the status code for the metrics and passes Flush through (SSE).
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.code == 0 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusRecorder) status() int {
	if s.code == 0 {
		return http.StatusOK
	}
	return s.code
}
