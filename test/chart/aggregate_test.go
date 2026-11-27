/*
Copyright 2026 Markus Kohn.

SPDX-License-Identifier: AGPL-3.0-or-later
*/

package chart

import (
	"reflect"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

// The aggregated ClusterRoles for people (templates/aggregate-rbac.yaml): the generated rules, the
// aggregation labels, nothing but the four CRDs, read-only for view, no status for edit.
func TestAggregatedRoles(t *testing.T) {
	objs := render(t, releaseNS, chartDir+"/ci/prod-values.yaml")
	crds := []string{"gamebuilds", "serverleases", "servertemplates", "steamserveraccounts"}
	for _, tc := range []struct {
		name, file string
		labels     []string
		verbs      []string
	}{
		{"spawnpoint-aggregate-view", "config/rbac/aggregate/view/role.yaml", []string{"view"},
			[]string{"get", "list", "watch"}},
		{"spawnpoint-aggregate-edit", "config/rbac/aggregate/edit/role.yaml", []string{"edit", "admin"},
			[]string{"create", "delete", "get", "list", "patch", "update", "watch"}},
	} {
		var cr rbacv1.ClusterRole
		into(t, mustFind(t, objs, "ClusterRole", tc.name), &cr)
		for _, l := range tc.labels {
			if cr.Labels["rbac.authorization.k8s.io/aggregate-to-"+l] != "true" {
				t.Errorf("%s lacks label aggregate-to-%s: %v", tc.name, l, cr.Labels)
			}
		}
		if tc.name == "spawnpoint-aggregate-view" && (cr.Labels["rbac.authorization.k8s.io/aggregate-to-edit"] != "" ||
			cr.Labels["rbac.authorization.k8s.io/aggregate-to-admin"] != "") {
			t.Errorf("%s aggregates into more than view: %v", tc.name, cr.Labels)
		}
		game, _ := generatedRules(t, tc.file)
		if got, want := triples(cr.Rules), triples(game); !reflect.DeepEqual(got, want) {
			t.Errorf("%s rules differ from %s (run make manifests)\n got: %v\nwant: %v", tc.name, tc.file, got, want)
		}
		var want []string
		for _, res := range crds {
			for _, v := range tc.verbs {
				want = append(want, "spawnpoint.sxcs.de/"+res+":"+v)
			}
		}
		got := triples(cr.Rules)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s grants %v, want %v", tc.name, got, want)
		}
		for _, tr := range got {
			if strings.Contains(tr, "/status") || strings.Contains(tr, "secrets") {
				t.Errorf("%s grants %s", tc.name, tr)
			}
		}
	}

	// Cluster-wide like the CRDs: only the release that installs them, and only when asked for.
	for name, values := range map[string]string{
		"crds.install false": "crds: {install: false}",
		"aggregation off":    "rbac: {aggregateToDefaultRoles: false}",
	} {
		for _, o := range render(t, releaseNS, chartDir+"/ci/prod-values.yaml", writeValues(t, values)) {
			if o.Kind == "ClusterRole" && strings.HasPrefix(o.Name, "spawnpoint-aggregate-") {
				t.Errorf("%s still renders ClusterRole %s", name, o.Name)
			}
		}
	}
}
