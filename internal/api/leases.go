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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/auth"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
)

// reservedLabelKey matches label keys under the reserved prefixes, including subdomains (spec §5.2),
// the same rule as the CRD's CEL validation.
var reservedLabelKey = regexp.MustCompile(`^([^/]*[.])?(spawnpoint[.]sxcs[.]de|agones[.]dev|kubernetes[.]io|k8s[.]io)/`)

// normalizedRequest is what the request hash covers (spec §7): the fields as sent, absent fields
// stay absent. encoding/json sorts map keys, so equal requests give equal bytes.
type normalizedRequest struct {
	Template                  string             `json:"template"`
	TTLSeconds                *int32             `json:"ttlSeconds,omitempty"`
	AllocationDeadlineSeconds *int32             `json:"allocationDeadlineSeconds,omitempty"`
	Labels                    *map[string]string `json:"labels,omitempty"`
	Placement                 *map[string]any    `json:"placement,omitempty"`
}

// RequestHash returns the hash of the normalized lease request stored in the annotation
// spawnpoint.sxcs.de/request-hash: lowercase hex SHA-256 of its canonical JSON.
func RequestHash(req *gen.LeaseRequest) string {
	n := normalizedRequest{
		Template:                  req.Template,
		TTLSeconds:                req.TtlSeconds,
		AllocationDeadlineSeconds: req.AllocationDeadlineSeconds,
	}
	if req.Labels != nil {
		m := map[string]string(*req.Labels)
		n.Labels = &m
	}
	if req.Placement != nil {
		m := map[string]any(*req.Placement)
		n.Placement = &m
	}
	data, err := json.Marshal(n)
	if err != nil {
		// Only strings, numbers and an empty placement get here; this cannot fail.
		panic(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func clientID(ctx context.Context) string {
	if p := auth.PrincipalFrom(ctx); p != nil {
		return p.ClientID
	}
	return ""
}

// checkLabels validates the label keys (values are checked by the schema) and the reserved
// prefixes.
func checkLabels(ctx context.Context, labels *gen.Labels) *Problem {
	if labels == nil {
		return nil
	}
	keys := slices.Sorted(maps.Keys(*labels))
	var invalid, reserved []gen.InvalidParam
	for _, k := range keys {
		if errs := validation.IsQualifiedName(k); len(errs) > 0 {
			invalid = append(invalid, gen.InvalidParam{Name: "labels." + k, Reason: strings.Join(errs, "; ")})
			continue
		}
		if reservedLabelKey.MatchString(k) {
			reserved = append(reserved, gen.InvalidParam{Name: "labels." + k,
				Reason: "the prefixes spawnpoint.sxcs.de/, agones.dev/, kubernetes.io/ and k8s.io/ are reserved"})
		}
	}
	if len(invalid) > 0 {
		return problem(ctx, ptValidation, "labels contain invalid Kubernetes label keys").withInvalidParams(invalid)
	}
	if len(reserved) > 0 {
		return problem(ctx, ptReservedLabel, "labels use a reserved prefix").withInvalidParams(reserved)
	}
	return nil
}

// getLease reads a lease past the cache; nil if it does not exist.
func (s *Server) getLease(ctx context.Context, id string) (*spawnpointv1alpha1.ServerLease, error) {
	lease := &spawnpointv1alpha1.ServerLease{}
	err := s.APIReader.Get(ctx, s.key(id), lease)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return lease, nil
}

func leaseNotFound(ctx context.Context, id string) *Problem {
	return blankProblem(ctx, http.StatusNotFound, fmt.Sprintf("lease %s not found", id))
}

// CreateLease creates a lease idempotently (POST /v1/leases).
func (s *Server) CreateLease(ctx context.Context, req gen.CreateLeaseRequestObject) (gen.CreateLeaseResponseObject, error) {
	body := req.Body
	if body.Placement != nil && len(*body.Placement) > 0 {
		return problem(ctx, ptPlacementUnsupported, "placement is reserved for later use and must be absent or empty").
			withInvalidParams([]gen.InvalidParam{{Name: "placement", Reason: "must be absent or empty"}}), nil
	}
	if p := checkLabels(ctx, body.Labels); p != nil {
		return p, nil
	}
	key := req.Params.IdempotencyKey
	name := spawnpointv1alpha1.LeaseNameForIdempotencyKey(key)
	hash := RequestHash(body)

	existing, err := s.getLease(ctx, name)
	if err != nil {
		return s.kubeError(ctx, err, "get lease"), nil
	}
	if existing != nil {
		return s.replay(ctx, existing, key, hash), nil
	}

	tpl, err := s.template(ctx, body.Template)
	if err != nil {
		return s.kubeError(ctx, err, "get template"), nil
	}
	if tpl == nil {
		return problem(ctx, ptUnknownTemplate, fmt.Sprintf("template %s does not exist", body.Template)).
			withInvalidParams([]gen.InvalidParam{{Name: "template", Reason: "unknown template"}}), nil
	}
	ttl := templateDefaultTTL(tpl)
	if body.TtlSeconds != nil {
		ttl = *body.TtlSeconds
	}
	if limit := templateMaxTTL(tpl); ttl > limit {
		return ttlExceedsMax(ctx, ttl, limit, tpl.Name), nil
	}
	lease := &spawnpointv1alpha1.ServerLease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   s.Namespace,
			Labels:      map[string]string{spawnpointv1alpha1.LabelTemplate: tpl.Name},
			Annotations: map[string]string{spawnpointv1alpha1.RequestHashAnnotation: hash},
		},
		Spec: spawnpointv1alpha1.ServerLeaseSpec{
			TemplateRef:               tpl.Name,
			IdempotencyKey:            key,
			TTLSeconds:                ttl,
			AllocationDeadlineSeconds: body.AllocationDeadlineSeconds,
		},
	}
	if body.Labels != nil && len(*body.Labels) > 0 {
		lease.Spec.Labels = make(map[string]spawnpointv1alpha1.LabelValue, len(*body.Labels))
		for k, v := range *body.Labels {
			lease.Spec.Labels[k] = spawnpointv1alpha1.LabelValue(v)
		}
	}
	if err := s.Client.Create(ctx, lease); err != nil {
		switch {
		case apierrors.IsAlreadyExists(err):
			// A concurrent request with the same key won; answer like a replay.
			existing, err := s.getLease(ctx, name)
			if err != nil {
				return s.kubeError(ctx, err, "get lease"), nil
			}
			if existing == nil {
				return unavailable(ctx, "the lease was created and removed concurrently, retry"), nil
			}
			return s.replay(ctx, existing, key, hash), nil
		case apierrors.IsInvalid(err):
			return problem(ctx, ptValidation, err.Error()), nil
		}
		return s.kubeError(ctx, err, "create lease"), nil
	}
	s.Log.Info("Created lease", "lease", name, "template", tpl.Name, "client", clientID(ctx))
	location := "/v1/leases/" + name
	return gen.CreateLease202JSONResponse{Body: toLease(lease), Headers: gen.CreateLease202ResponseHeaders{Location: &location}}, nil
}

// replay answers a request whose Idempotency-Key belongs to an existing lease.
func (s *Server) replay(ctx context.Context, lease *spawnpointv1alpha1.ServerLease, key, hash string) gen.CreateLeaseResponseObject {
	if !lease.DeletionTimestamp.IsZero() || lease.Status.Phase == spawnpointv1alpha1.LeasePhaseReleased {
		return problem(ctx, ptLeaseReleasing, fmt.Sprintf(
			"lease %s of Idempotency-Key %s is being released; retry once it is gone, with a new key per acquisition",
			lease.Name, key))
	}
	if lease.Annotations[spawnpointv1alpha1.RequestHashAnnotation] != hash {
		return problem(ctx, ptIdempotencyKeyMismatch, fmt.Sprintf(
			"Idempotency-Key %s belongs to lease %s, which was requested with a different body.", key, lease.Name))
	}
	return gen.CreateLease200JSONResponse(toLease(lease))
}

func ttlExceedsMax(ctx context.Context, ttl, limit int32, tpl string) *Problem {
	return problem(ctx, ptTTLExceedsMax, fmt.Sprintf("ttlSeconds %d exceeds maxTTLSeconds %d of template %s.", ttl, limit, tpl)).
		withInvalidParams([]gen.InvalidParam{{Name: "ttlSeconds", Reason: fmt.Sprintf("must be at most %d", limit)}})
}

// GetLease returns one lease (GET /v1/leases/{id}).
func (s *Server) GetLease(ctx context.Context, req gen.GetLeaseRequestObject) (gen.GetLeaseResponseObject, error) {
	lease, err := s.getLease(ctx, req.Id)
	if err != nil {
		return s.kubeError(ctx, err, "get lease"), nil
	}
	if lease == nil {
		return leaseNotFound(ctx, req.Id), nil
	}
	return gen.GetLease200JSONResponse(toLease(lease)), nil
}

// ReleaseLease deletes a lease; the controller's finalizer releases its server
// (DELETE /v1/leases/{id}).
func (s *Server) ReleaseLease(ctx context.Context, req gen.ReleaseLeaseRequestObject) (gen.ReleaseLeaseResponseObject, error) {
	lease, err := s.getLease(ctx, req.Id)
	if err != nil {
		return s.kubeError(ctx, err, "get lease"), nil
	}
	if lease == nil {
		return gen.ReleaseLease204Response{}, nil
	}
	if lease.DeletionTimestamp.IsZero() {
		err := s.Client.Delete(ctx, lease, client.Preconditions{UID: &lease.UID})
		switch {
		case apierrors.IsNotFound(err), apierrors.IsConflict(err):
			// Gone in between (a conflict means the UID no longer exists under this name).
			return gen.ReleaseLease204Response{}, nil
		case err != nil:
			return s.kubeError(ctx, err, "delete lease"), nil
		}
		s.Log.Info("Released lease", "lease", lease.Name, "phase", leasePhase(lease), "client", clientID(ctx))
	}
	return gen.ReleaseLease202Response{}, nil
}

func isTerminal(lease *spawnpointv1alpha1.ServerLease) bool {
	switch lease.Status.Phase {
	case spawnpointv1alpha1.LeasePhaseReleased, spawnpointv1alpha1.LeasePhaseExpired, spawnpointv1alpha1.LeasePhaseFailed:
		return true
	}
	return !lease.DeletionTimestamp.IsZero()
}

// RenewLease sets the lease's total TTL (POST /v1/leases/{id}/renew).
func (s *Server) RenewLease(ctx context.Context, req gen.RenewLeaseRequestObject) (gen.RenewLeaseResponseObject, error) {
	ttl := req.Body.TtlSeconds
	for range 3 {
		lease, err := s.getLease(ctx, req.Id)
		if err != nil {
			return s.kubeError(ctx, err, "get lease"), nil
		}
		if lease == nil {
			return leaseNotFound(ctx, req.Id), nil
		}
		if isTerminal(lease) {
			phase := leasePhase(lease)
			if !lease.DeletionTimestamp.IsZero() {
				phase = spawnpointv1alpha1.LeasePhaseReleased
			}
			return problem(ctx, ptLeaseTerminal, fmt.Sprintf("lease %s is %s and can no longer be renewed", lease.Name, phase)), nil
		}
		tpl, err := s.template(ctx, lease.Spec.TemplateRef)
		if err != nil {
			return s.kubeError(ctx, err, "get template"), nil
		}
		if tpl != nil {
			if limit := templateMaxTTL(tpl); ttl > limit {
				return ttlExceedsMax(ctx, ttl, limit, tpl.Name), nil
			}
		}
		switch {
		case ttl < lease.Spec.TTLSeconds:
			return problem(ctx, ptTTLDecrease, fmt.Sprintf("ttlSeconds %d is below the current ttlSeconds %d of lease %s; a renew never shortens a lease.",
				ttl, lease.Spec.TTLSeconds, lease.Name)).
				withInvalidParams([]gen.InvalidParam{{Name: "ttlSeconds", Reason: fmt.Sprintf("must be at least %d", lease.Spec.TTLSeconds)}}), nil
		case ttl == lease.Spec.TTLSeconds:
			return gen.RenewLease200JSONResponse(toLease(lease)), nil
		}
		before := lease.DeepCopy()
		lease.Spec.TTLSeconds = ttl
		err = s.Client.Patch(ctx, lease, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		switch {
		case apierrors.IsConflict(err):
			continue
		case apierrors.IsNotFound(err):
			return leaseNotFound(ctx, req.Id), nil
		case apierrors.IsInvalid(err):
			return problem(ctx, ptValidation, err.Error()), nil
		case err != nil:
			return s.kubeError(ctx, err, "patch lease"), nil
		}
		s.Log.Info("Renewed lease", "lease", lease.Name, "ttlSeconds", ttl, "client", clientID(ctx))
		return gen.RenewLease200JSONResponse(toLease(lease)), nil
	}
	return unavailable(ctx, "the lease changed concurrently, retry"), nil
}

// GetLeaseCredentials returns the credentials of a Ready lease from its Secret, read past the
// cache (GET /v1/leases/{id}/credentials). Every call is audited without the values.
func (s *Server) GetLeaseCredentials(ctx context.Context,
	req gen.GetLeaseCredentialsRequestObject) (gen.GetLeaseCredentialsResponseObject, error) {
	lease, err := s.getLease(ctx, req.Id)
	if err != nil {
		return s.kubeError(ctx, err, "get lease"), nil
	}
	if lease == nil {
		s.audit(ctx, req.Id, "not found")
		return leaseNotFound(ctx, req.Id), nil
	}
	notReady := func(why string) *Problem {
		s.audit(ctx, req.Id, "not ready")
		return problem(ctx, ptLeaseNotReady, fmt.Sprintf("lease %s %s; credentials are available in phase Ready.", lease.Name, why))
	}
	if !lease.DeletionTimestamp.IsZero() {
		return notReady("is being released"), nil
	}
	if phase := leasePhase(lease); phase != spawnpointv1alpha1.LeasePhaseReady {
		return notReady(fmt.Sprintf("is in phase %s", phase)), nil
	}
	if lease.Status.CredentialsRef == "" {
		return notReady("has no credentials yet"), nil
	}
	secret := &corev1.Secret{}
	if err := s.APIReader.Get(ctx, s.key(lease.Status.CredentialsRef), secret); err != nil {
		if apierrors.IsNotFound(err) {
			return notReady("has no credentials yet"), nil
		}
		return s.kubeError(ctx, err, "get credentials secret"), nil
	}
	rcon := string(secret.Data[spawnpointv1alpha1.CredentialsKeyRCONPassword])
	if !metav1.IsControlledBy(secret, lease) || rcon == "" {
		return notReady("has no valid credentials Secret"), nil
	}
	s.audit(ctx, req.Id, "granted")
	return gen.GetLeaseCredentials200JSONResponse{
		Body: gen.Credentials{
			RconPassword:   rcon,
			ServerPassword: string(secret.Data[spawnpointv1alpha1.CredentialsKeyServerPassword]),
		},
		Headers: gen.GetLeaseCredentials200ResponseHeaders{CacheControl: new("no-store")},
	}, nil
}

// audit writes the audit line of a credentials request: client, lease, time and outcome, never
// the credentials.
func (s *Server) audit(ctx context.Context, lease, outcome string) {
	var subject string
	if p := auth.PrincipalFrom(ctx); p != nil {
		subject = p.Subject
	}
	s.Audit.Info("Credentials requested", "client", clientID(ctx), "subject", subject, "lease", lease,
		"outcome", outcome, "time", s.now().UTC())
}
