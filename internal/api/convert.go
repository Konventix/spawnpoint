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
	"cmp"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api/gen"
)

// Template defaults of the CRD (spec §5.1), for templates stored before a default existed.
const (
	defaultTTLSeconds int32 = 7200
	defaultMaxTTL     int32 = 21600
)

func templateDefaultTTL(t *spawnpointv1alpha1.ServerTemplate) int32 {
	if t.Spec.DefaultTTLSeconds == nil {
		return defaultTTLSeconds
	}
	return *t.Spec.DefaultTTLSeconds
}

func templateMaxTTL(t *spawnpointv1alpha1.ServerTemplate) int32 {
	if t.Spec.MaxTTLSeconds == nil {
		return defaultMaxTTL
	}
	return *t.Spec.MaxTTLSeconds
}

func toTemplate(t *spawnpointv1alpha1.ServerTemplate) gen.Template {
	out := gen.Template{
		Name:              t.Name,
		Game:              string(t.Spec.Game),
		BuildPolicy:       gen.BuildPolicy(cmp.Or(t.Spec.BuildPolicy, spawnpointv1alpha1.BuildPolicyAuto)),
		ReadyServers:      max(t.Status.ReadyReplicas, 0),
		DefaultTTLSeconds: templateDefaultTTL(t),
		MaxTTLSeconds:     templateMaxTTL(t),
	}
	if t.Status.ActiveBuild != "" {
		out.ActiveBuild = new(t.Status.ActiveBuild)
	}
	return out
}

func toTemplates(items []spawnpointv1alpha1.ServerTemplate) []gen.Template {
	out := make([]gen.Template, 0, len(items))
	for i := range items {
		out = append(out, toTemplate(&items[i]))
	}
	slices.SortFunc(out, func(a, b gen.Template) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func leasePhase(l *spawnpointv1alpha1.ServerLease) spawnpointv1alpha1.LeasePhase {
	return cmp.Or(l.Status.Phase, spawnpointv1alpha1.LeasePhasePending)
}

func timePtr(t *metav1.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

func toLease(l *spawnpointv1alpha1.ServerLease) gen.Lease {
	labels := gen.Labels{}
	for k, v := range l.Spec.Labels {
		labels[k] = string(v)
	}
	out := gen.Lease{
		Id:          l.Name,
		Template:    l.Spec.TemplateRef,
		Phase:       gen.LeasePhase(leasePhase(l)),
		Labels:      labels,
		TtlSeconds:  l.Spec.TTLSeconds,
		CreatedAt:   l.CreationTimestamp.UTC(),
		AllocatedAt: timePtr(l.Status.AllocatedAt),
		ExpiresAt:   timePtr(l.Status.ExpiresAt),
	}
	if l.Status.Build != "" {
		out.Build = new(l.Status.Build)
	}
	if e := l.Status.Endpoint; e != nil {
		out.Endpoint = &gen.Endpoint{Host: e.Host, Port: e.Port, TvPort: e.TVPort}
	}
	// Why a lease is not Ready (pending, failed, expired, released), from the Ready condition.
	if out.Phase != gen.LeasePhase(spawnpointv1alpha1.LeasePhaseReady) {
		if c := meta.FindStatusCondition(l.Status.Conditions, spawnpointv1alpha1.ServerLeaseConditionReady); c != nil && c.Message != "" {
			out.Message = new(c.Message)
		}
	}
	return out
}

func toBuild(b *spawnpointv1alpha1.GameBuild) gen.Build {
	out := gen.Build{
		Name:       b.Name,
		Game:       string(b.Spec.Game),
		BuildId:    b.Spec.BuildID,
		Phase:      gen.BuildPhase(cmp.Or(b.Status.Phase, spawnpointv1alpha1.GameBuildPhasePending)),
		StartedAt:  timePtr(b.Status.StartedAt),
		FinishedAt: timePtr(b.Status.FinishedAt),
	}
	if b.Status.ReportedVersion != "" {
		out.ReportedVersion = new(b.Status.ReportedVersion)
	}
	return out
}

// toBuilds orders builds newest first by startedAt, builds without startedAt first, then by name.
func toBuilds(items []spawnpointv1alpha1.GameBuild) []gen.Build {
	out := make([]gen.Build, 0, len(items))
	for i := range items {
		out = append(out, toBuild(&items[i]))
	}
	slices.SortFunc(out, func(a, b gen.Build) int {
		switch {
		case a.StartedAt == nil && b.StartedAt != nil:
			return -1
		case a.StartedAt != nil && b.StartedAt == nil:
			return 1
		case a.StartedAt != nil && !a.StartedAt.Equal(*b.StartedAt):
			return b.StartedAt.Compare(*a.StartedAt)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}
