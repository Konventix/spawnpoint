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
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
)

// continueToken is the opaque continue token of GET /v1/leases: the Kubernetes continue token of
// the next page plus a hash of the filters, so a token is only accepted with the filters it was
// issued for.
type continueToken struct {
	V      int    `json:"v"`
	Kube   string `json:"k"`
	Filter string `json:"f"`
}

const continueTokenVersion = 1

// maxKubePagesPerList bounds the Kubernetes list calls of one GET /v1/leases with limit: a small
// limit with filters that match little would otherwise walk all leases in pages of a few items.
// When it is reached the page is returned short (maybe empty) with a continue token.
const maxKubePagesPerList = 10

func encodeContinue(t continueToken) string {
	data, _ := json.Marshal(t)
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeContinue(s string) (continueToken, bool) {
	var t continueToken
	data, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(data, &t) != nil || t.V != continueTokenVersion || t.Kube == "" {
		return continueToken{}, false
	}
	return t, true
}

// parseEqualitySelector parses a Kubernetes label selector that may only use = and ==.
func parseEqualitySelector(s string) (labels.Selector, error) {
	sel, err := labels.Parse(s)
	if err != nil {
		return nil, err
	}
	reqs, _ := sel.Requirements()
	if len(reqs) == 0 {
		return nil, fmt.Errorf("selector %q has no requirements", s)
	}
	for _, r := range reqs {
		if op := r.Operator(); op != selection.Equals && op != selection.DoubleEquals {
			return nil, fmt.Errorf("operator %q is not supported, only key=value requirements", op)
		}
	}
	return sel, nil
}

// filterHash identifies the filters of a list request.
func filterHash(label string, phases []spawnpointv1alpha1.LeasePhase) string {
	sum := sha256.Sum256([]byte(label + "\x00" + strings.Join(phasesAsStrings(phases), ",")))
	return hex.EncodeToString(sum[:8])
}

func phasesAsStrings(phases []spawnpointv1alpha1.LeasePhase) []string {
	out := make([]string, 0, len(phases))
	for _, p := range phases {
		out = append(out, string(p))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// leaseLabels are the labels of a lease as the API shows them (spec.labels).
func leaseLabels(l *spawnpointv1alpha1.ServerLease) labels.Set {
	out := make(labels.Set, len(l.Spec.Labels))
	for k, v := range l.Spec.Labels {
		out[k] = string(v)
	}
	return out
}

// ListLeases lists leases with optional equality label selector, phase filter and Kubernetes-style
// pagination (GET /v1/leases). It reads from the API, not the cache: continue tokens are
// Kubernetes continue tokens, so the pages of one list come from one consistent snapshot and
// expire like Kubernetes tokens (410). The filters apply to spec.labels and status.phase, which
// Kubernetes cannot select on, so a page is filled from Kubernetes pages, at most
// maxKubePagesPerList of them; then it is returned short with a continue token.
func (s *Server) ListLeases(ctx context.Context, req gen.ListLeasesRequestObject) (gen.ListLeasesResponseObject, error) {
	p := req.Params
	opts := []client.ListOption{client.InNamespace(s.Namespace)}
	var label string
	sel := labels.Everything()
	if p.Label != nil {
		label = *p.Label
		var err error
		if sel, err = parseEqualitySelector(label); err != nil {
			return problem(ctx, ptInvalidLabelSelector, fmt.Sprintf("label: %v", err)).
				withInvalidParams([]gen.InvalidParam{{Name: "label", Reason: err.Error()}}), nil
		}
	}
	var phases []spawnpointv1alpha1.LeasePhase
	if p.Phase != nil {
		for _, ph := range *p.Phase {
			phases = append(phases, spawnpointv1alpha1.LeasePhase(ph))
		}
	}
	filter := filterHash(label, phases)
	var kubeContinue string
	if p.Continue != nil {
		t, ok := decodeContinue(*p.Continue)
		if !ok {
			return problem(ctx, ptInvalidContinue, "the continue token is malformed"), nil
		}
		if t.Filter != filter {
			return problem(ctx, ptInvalidContinue, "the continue token belongs to a list with other filters"), nil
		}
		kubeContinue = t.Kube
	}
	var limit int
	if p.Limit != nil {
		limit = int(*p.Limit)
	}

	items := []gen.Lease{}
	for pages := 1; ; pages++ {
		pageOpts := slices.Clone(opts)
		if limit > 0 {
			pageOpts = append(pageOpts, client.Limit(int64(limit-len(items))))
		}
		if kubeContinue != "" {
			pageOpts = append(pageOpts, client.Continue(kubeContinue))
		}
		list := &spawnpointv1alpha1.ServerLeaseList{}
		if err := s.APIReader.List(ctx, list, pageOpts...); err != nil {
			switch {
			case kubeContinue != "" && (apierrors.IsResourceExpired(err) || apierrors.IsGone(err)):
				return problem(ctx, ptContinueExpired, "The continue token has expired; restart the list without continue."), nil
			case kubeContinue != "" && apierrors.IsBadRequest(err):
				return problem(ctx, ptInvalidContinue, "the continue token is not valid"), nil
			}
			return s.kubeError(ctx, err, "list leases"), nil
		}
		for i := range list.Items {
			l := &list.Items[i]
			if (len(phases) == 0 || slices.Contains(phases, leasePhase(l))) && sel.Matches(leaseLabels(l)) {
				items = append(items, toLease(l))
			}
		}
		kubeContinue = list.Continue
		if kubeContinue == "" || limit == 0 || len(items) >= limit || pages >= maxKubePagesPerList {
			break
		}
	}
	slices.SortFunc(items, func(a, b gen.Lease) int { return strings.Compare(a.Id, b.Id) })
	out := gen.LeaseList{Items: items}
	if kubeContinue != "" {
		out.Continue = new(encodeContinue(continueToken{V: continueTokenVersion, Kube: kubeContinue, Filter: filter}))
	}
	return gen.ListLeases200JSONResponse(out), nil
}
