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
	"encoding/json"
	"net/http"
	"strconv"

	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
)

// ProblemTypeBase is the prefix of the domain-specific problem types (spec §7).
const ProblemTypeBase = "https://spawnpoint.sxcs.de/problems/"

// problemType is one RFC 9457 problem type of the contract.
type problemType struct {
	name   string
	status int
	title  string
}

// The problem types of the contract (api/openapi/spawnpoint.yaml). The title is the same for
// every occurrence of a type.
var (
	ptIdempotencyKeyMissing  = problemType{"idempotency-key-missing", http.StatusBadRequest, "Idempotency-Key header missing"}
	ptInvalidLabelSelector   = problemType{"invalid-label-selector", http.StatusBadRequest, "Invalid label selector"}
	ptInvalidContinue        = problemType{"invalid-continue", http.StatusBadRequest, "Invalid continue token"}
	ptInsufficientScope      = problemType{"insufficient-scope", http.StatusForbidden, "Insufficient scope"}
	ptLeaseReleasing         = problemType{"lease-releasing", http.StatusConflict, "Lease is being released"}
	ptLeaseNotReady          = problemType{"lease-not-ready", http.StatusConflict, "Lease not ready"}
	ptLeaseTerminal          = problemType{"lease-terminal", http.StatusConflict, "Lease has ended"}
	ptBuildNotVerified       = problemType{"build-not-verified", http.StatusConflict, "Build not verified"}
	ptTemplateNotManual      = problemType{"template-not-manual", http.StatusConflict, "Template does not use buildPolicy manual"}
	ptContinueExpired        = problemType{"continue-expired", http.StatusGone, "Continue token expired"}
	ptPayloadTooLarge        = problemType{"payload-too-large", http.StatusRequestEntityTooLarge, "Request body too large"}
	ptIdempotencyKeyMismatch = problemType{"idempotency-key-mismatch", http.StatusUnprocessableEntity,
		"Idempotency-Key reused with a different request"}
	ptUnknownTemplate      = problemType{"unknown-template", http.StatusUnprocessableEntity, "Unknown template"}
	ptTTLExceedsMax        = problemType{"ttl-exceeds-max", http.StatusUnprocessableEntity, "TTL exceeds template maximum"}
	ptTTLDecrease          = problemType{"ttl-decrease", http.StatusUnprocessableEntity, "TTL cannot be decreased"}
	ptReservedLabel        = problemType{"reserved-label", http.StatusUnprocessableEntity, "Reserved label"}
	ptPlacementUnsupported = problemType{"placement-unsupported", http.StatusUnprocessableEntity, "Placement not supported"}
	ptGameMismatch         = problemType{"game-mismatch", http.StatusUnprocessableEntity, "Game mismatch"}
	ptValidation           = problemType{"validation", http.StatusUnprocessableEntity, "Validation failed"}
)

// retryAfterSeconds is the Retry-After of 503 answers.
const retryAfterSeconds = 5

// Problem is an RFC 9457 problem response. It implements the response interface of every
// operation, so a handler returns it for any error of the contract.
type Problem struct {
	gen.Problem
	headers map[string]string
}

type ctxKey int

const instanceKey ctxKey = iota

// withInstance stores the request path for the instance member of problems.
func withInstance(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, instanceKey, path)
}

func newProblem(ctx context.Context, typ, title string, status int, detail string) *Problem {
	p := &Problem{Problem: gen.Problem{Type: typ, Title: title, Status: int32(status)}} //nolint:gosec // HTTP status
	if detail != "" {
		p.Detail = &detail
	}
	if path, ok := ctx.Value(instanceKey).(string); ok && path != "" {
		p.Instance = &path
	}
	return p
}

// problem returns a problem of a domain-specific type.
func problem(ctx context.Context, pt problemType, detail string) *Problem {
	return newProblem(ctx, ProblemTypeBase+pt.name, pt.title, pt.status, detail)
}

// blankProblem returns a generic problem (type about:blank, title from the status code).
func blankProblem(ctx context.Context, status int, detail string) *Problem {
	return newProblem(ctx, "about:blank", http.StatusText(status), status, detail)
}

// unavailable is the 503 for a failed Kubernetes API call.
func unavailable(ctx context.Context, detail string) *Problem {
	return blankProblem(ctx, http.StatusServiceUnavailable, detail).
		withHeader("Retry-After", strconv.Itoa(retryAfterSeconds))
}

func (p *Problem) withHeader(key, value string) *Problem {
	if p.headers == nil {
		p.headers = map[string]string{}
	}
	p.headers[key] = value
	return p
}

func (p *Problem) withInvalidParams(params []gen.InvalidParam) *Problem {
	if len(params) > 0 {
		p.InvalidParams = &params
	}
	return p
}

func (p *Problem) write(w http.ResponseWriter) error {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(p.Problem); err != nil {
		return err
	}
	for k, v := range p.headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(int(p.Status))
	_, err := buf.WriteTo(w)
	return err
}

// Response interfaces of all operations.

func (p *Problem) VisitGetHealthzResponse(w http.ResponseWriter) error          { return p.write(w) }
func (p *Problem) VisitGetReadyzResponse(w http.ResponseWriter) error           { return p.write(w) }
func (p *Problem) VisitListBuildsResponse(w http.ResponseWriter) error          { return p.write(w) }
func (p *Problem) VisitGetBuildResponse(w http.ResponseWriter) error            { return p.write(w) }
func (p *Problem) VisitPromoteBuildResponse(w http.ResponseWriter) error        { return p.write(w) }
func (p *Problem) VisitGetCapacityResponse(w http.ResponseWriter) error         { return p.write(w) }
func (p *Problem) VisitStreamEventsResponse(w http.ResponseWriter) error        { return p.write(w) }
func (p *Problem) VisitListLeasesResponse(w http.ResponseWriter) error          { return p.write(w) }
func (p *Problem) VisitCreateLeaseResponse(w http.ResponseWriter) error         { return p.write(w) }
func (p *Problem) VisitReleaseLeaseResponse(w http.ResponseWriter) error        { return p.write(w) }
func (p *Problem) VisitGetLeaseResponse(w http.ResponseWriter) error            { return p.write(w) }
func (p *Problem) VisitGetLeaseCredentialsResponse(w http.ResponseWriter) error { return p.write(w) }
func (p *Problem) VisitRenewLeaseResponse(w http.ResponseWriter) error          { return p.write(w) }
func (p *Problem) VisitListTemplatesResponse(w http.ResponseWriter) error       { return p.write(w) }
func (p *Problem) VisitGetTemplateResponse(w http.ResponseWriter) error         { return p.write(w) }
