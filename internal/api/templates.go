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
	"fmt"
	"net/http"
	"slices"
	"strings"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
)

// kubeError turns an unexpected Kubernetes API error into a 503 and logs it.
func (s *Server) kubeError(ctx context.Context, err error, what string) *Problem {
	s.Log.Error(err, "Kubernetes API call failed", "call", what)
	return unavailable(ctx, "the Kubernetes API is not available, retry later")
}

func (s *Server) key(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: s.Namespace, Name: name}
}

// template reads a template from the cache; a NotFound is confirmed with the API, because a
// template created a moment ago may not be cached yet. It returns nil if it does not exist.
func (s *Server) template(ctx context.Context, name string) (*spawnpointv1alpha1.ServerTemplate, error) {
	tpl := &spawnpointv1alpha1.ServerTemplate{}
	err := s.Client.Get(ctx, s.key(name), tpl)
	if apierrors.IsNotFound(err) {
		err = s.APIReader.Get(ctx, s.key(name), tpl)
	}
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return tpl, nil
}

// ListTemplates lists all templates (GET /v1/templates).
func (s *Server) ListTemplates(ctx context.Context, _ gen.ListTemplatesRequestObject) (gen.ListTemplatesResponseObject, error) {
	list := &spawnpointv1alpha1.ServerTemplateList{}
	if err := s.Client.List(ctx, list, client.InNamespace(s.Namespace)); err != nil {
		return s.kubeError(ctx, err, "list templates"), nil
	}
	return gen.ListTemplates200JSONResponse{Items: toTemplates(list.Items)}, nil
}

// GetTemplate returns one template (GET /v1/templates/{name}).
func (s *Server) GetTemplate(ctx context.Context, req gen.GetTemplateRequestObject) (gen.GetTemplateResponseObject, error) {
	tpl, err := s.template(ctx, req.Name)
	if err != nil {
		return s.kubeError(ctx, err, "get template"), nil
	}
	if tpl == nil {
		return blankProblem(ctx, http.StatusNotFound, fmt.Sprintf("template %s not found", req.Name)), nil
	}
	return gen.GetTemplate200JSONResponse(toTemplate(tpl)), nil
}

// GetCapacity returns ready and allocated servers per template (GET /v1/capacity).
func (s *Server) GetCapacity(ctx context.Context, _ gen.GetCapacityRequestObject) (gen.GetCapacityResponseObject, error) {
	list := &spawnpointv1alpha1.ServerTemplateList{}
	if err := s.Client.List(ctx, list, client.InNamespace(s.Namespace)); err != nil {
		return s.kubeError(ctx, err, "list templates"), nil
	}
	out := gen.Capacity{Templates: make([]gen.TemplateCapacity, 0, len(list.Items))}
	for _, t := range list.Items {
		out.Templates = append(out.Templates, gen.TemplateCapacity{
			Template:         t.Name,
			ReadyServers:     max(t.Status.ReadyReplicas, 0),
			AllocatedServers: max(t.Status.AllocatedReplicas, 0),
		})
	}
	slices.SortFunc(out.Templates, func(a, b gen.TemplateCapacity) int { return strings.Compare(a.Template, b.Template) })
	return gen.GetCapacity200JSONResponse(out), nil
}

// ListBuilds lists all builds, newest first (GET /v1/builds).
func (s *Server) ListBuilds(ctx context.Context, _ gen.ListBuildsRequestObject) (gen.ListBuildsResponseObject, error) {
	list := &spawnpointv1alpha1.GameBuildList{}
	if err := s.Client.List(ctx, list, client.InNamespace(s.Namespace)); err != nil {
		return s.kubeError(ctx, err, "list builds"), nil
	}
	return gen.ListBuilds200JSONResponse{Items: toBuilds(list.Items)}, nil
}

// GetBuild returns one build (GET /v1/builds/{name}).
func (s *Server) GetBuild(ctx context.Context, req gen.GetBuildRequestObject) (gen.GetBuildResponseObject, error) {
	gb := &spawnpointv1alpha1.GameBuild{}
	if err := s.Client.Get(ctx, s.key(req.Name), gb); err != nil {
		if apierrors.IsNotFound(err) {
			return blankProblem(ctx, http.StatusNotFound, fmt.Sprintf("build %s not found", req.Name)), nil
		}
		return s.kubeError(ctx, err, "get build"), nil
	}
	return gen.GetBuild200JSONResponse(toBuild(gb)), nil
}

// notPromotable returns why a Verified build cannot be promoted although its phase allows it: it is
// being deleted (build retention, spec §8) or its VolumeSnapshot (status.snapshotName, else the
// build's name) is missing, being deleted or not ready. "" means it can be promoted.
func (s *Server) notPromotable(ctx context.Context, gb *spawnpointv1alpha1.GameBuild) (string, error) {
	if !gb.DeletionTimestamp.IsZero() {
		return "it is being deleted", nil
	}
	name := gb.Status.SnapshotName
	if name == "" {
		name = gb.Name
	}
	snap := &snapshotv1.VolumeSnapshot{}
	if err := s.APIReader.Get(ctx, s.key(name), snap); err != nil {
		if apierrors.IsNotFound(err) {
			return "its VolumeSnapshot " + name + " does not exist", nil
		}
		return "", err
	}
	switch {
	case !snap.DeletionTimestamp.IsZero():
		return "its VolumeSnapshot " + name + " is being deleted", nil
	case snap.Status == nil || snap.Status.ReadyToUse == nil || !*snap.Status.ReadyToUse:
		return "its VolumeSnapshot " + name + " is not ready", nil
	}
	return "", nil
}

// PromoteBuild makes a verified build the promoted build of a template with buildPolicy manual
// (POST /v1/builds/{name}/promote). The template reconciler switches activeBuild.
func (s *Server) PromoteBuild(ctx context.Context, req gen.PromoteBuildRequestObject) (gen.PromoteBuildResponseObject, error) {
	gb := &spawnpointv1alpha1.GameBuild{}
	if err := s.APIReader.Get(ctx, s.key(req.Name), gb); err != nil {
		if apierrors.IsNotFound(err) {
			return blankProblem(ctx, http.StatusNotFound, fmt.Sprintf("build %s not found", req.Name)), nil
		}
		return s.kubeError(ctx, err, "get build"), nil
	}
	for range 3 {
		tpl := &spawnpointv1alpha1.ServerTemplate{}
		if err := s.APIReader.Get(ctx, s.key(req.Body.Template), tpl); err != nil {
			if apierrors.IsNotFound(err) {
				return problem(ctx, ptUnknownTemplate, fmt.Sprintf("template %s does not exist", req.Body.Template)).
					withInvalidParams([]gen.InvalidParam{{Name: "template", Reason: "unknown template"}}), nil
			}
			return s.kubeError(ctx, err, "get template"), nil
		}
		switch {
		case tpl.Spec.Game != gb.Spec.Game:
			return problem(ctx, ptGameMismatch, fmt.Sprintf("build %s is for game %s, template %s for game %s",
				gb.Name, gb.Spec.Game, tpl.Name, tpl.Spec.Game)), nil
		case tpl.Spec.BuildPolicy != spawnpointv1alpha1.BuildPolicyManual:
			return problem(ctx, ptTemplateNotManual, fmt.Sprintf(
				"template %s has buildPolicy %s; it always follows the newest verified build", tpl.Name, toTemplate(tpl).BuildPolicy)), nil
		case gb.Status.Phase != spawnpointv1alpha1.GameBuildPhaseVerified:
			return problem(ctx, ptBuildNotVerified, fmt.Sprintf("build %s is in phase %s; only Verified builds can be promoted",
				gb.Name, toBuild(gb).Phase)), nil
		case tpl.Spec.PromotedBuild == gb.Name:
			return gen.PromoteBuild202JSONResponse(toTemplate(tpl)), nil
		}
		if reason, err := s.notPromotable(ctx, gb); err != nil {
			return s.kubeError(ctx, err, "get build snapshot"), nil
		} else if reason != "" {
			return problem(ctx, ptBuildNotVerified, fmt.Sprintf("build %s cannot be promoted: %s", gb.Name, reason)), nil
		}
		before := tpl.DeepCopy()
		tpl.Spec.PromotedBuild = gb.Name
		err := s.Client.Patch(ctx, tpl, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return s.kubeError(ctx, err, "patch template"), nil
		}
		s.Log.Info("Promoted build", "build", gb.Name, "template", tpl.Name, "client", clientID(ctx))
		return gen.PromoteBuild202JSONResponse(toTemplate(tpl)), nil
	}
	return unavailable(ctx, "the template changed concurrently, retry"), nil
}
