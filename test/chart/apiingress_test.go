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

package chart

import (
	"slices"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
)

// api.ingress (Konventix outside the cluster): the internal Ingress routes only /v1 to the Service
// port http. /metrics, /healthz and /readyz (same port, unauthenticated) and the internal claim
// endpoints (/internal/..., port internal) are never reachable through it. The api NetworkPolicy
// admits the internal ingress controller to the http port only.
func TestAPIIngress(t *testing.T) {
	for name, tc := range map[string]struct {
		values []string
		host   string
	}{
		"prod": {[]string{chartDir + "/ci/prod-values.yaml"}, "spawnpoint-api.cloud.sxcs.de"},
		"dev":  {[]string{chartDir + "/values-dev.yaml"}, "spawnpoint-api-dev.cloud.sxcs.de"},
	} {
		t.Run(name, func(t *testing.T) {
			objs := render(t, "spawnpoint", tc.values...)
			var ing networkingv1.Ingress
			into(t, mustFind(t, objs, "Ingress", "spawnpoint-api"), &ing)
			if ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != "nginx" ||
				ing.Annotations["nginx.ingress.kubernetes.io/whitelist-source-range"] != "10.0.0.0/8" ||
				ing.Annotations["cert-manager.io/cluster-issuer"] != "letsencrypt-prod" {
				t.Errorf("Ingress spawnpoint-api class %v annotations %v", ing.Spec.IngressClassName, ing.Annotations)
			}
			if len(ing.Spec.TLS) != 1 || !slices.Equal(ing.Spec.TLS[0].Hosts, []string{tc.host}) || ing.Spec.TLS[0].SecretName == "" {
				t.Errorf("Ingress TLS %+v", ing.Spec.TLS)
			}
			if len(ing.Spec.Rules) != 1 || ing.Spec.Rules[0].Host != tc.host || ing.Spec.Rules[0].HTTP == nil {
				t.Fatalf("Ingress rules %+v", ing.Spec.Rules)
			}
			if ing.Spec.DefaultBackend != nil {
				t.Errorf("Ingress has a default backend %+v", ing.Spec.DefaultBackend)
			}
			paths := ing.Spec.Rules[0].HTTP.Paths
			if len(paths) != 1 {
				t.Fatalf("Ingress paths %+v, want only /v1", paths)
			}
			p := paths[0]
			if p.Path != "/v1" || p.PathType == nil || *p.PathType != networkingv1.PathTypePrefix ||
				p.Backend.Service == nil || p.Backend.Service.Name != "spawnpoint-api" || p.Backend.Service.Port.Name != "http" {
				t.Errorf("Ingress path %+v, want /v1 Prefix -> spawnpoint-api:http", p)
			}
			// Prefix /v1 matches /v1 and /v1/..., never these.
			for _, unrouted := range []string{"/", "/metrics", "/healthz", "/readyz", "/internal/v1/claim"} {
				if strings.HasPrefix(unrouted, p.Path) {
					t.Errorf("Ingress path %s exposes %s", p.Path, unrouted)
				}
			}
			if p.Backend.Service != nil && (p.Backend.Service.Port.Number != 0 || p.Backend.Service.Port.Name == "internal") {
				t.Errorf("Ingress routes port %+v, want only the named port http", p.Backend.Service.Port)
			}

			checkAPIIngressPeer(t, objs)
		})
	}

	// values.yaml default: no api Ingress and no ingress controller peer.
	objs := render(t, "spawnpoint", chartDir+"/ci/prod-values.yaml", writeValues(t, "api: {ingress: {enabled: false}}"))
	if _, ok := find(t, objs, "Ingress", "spawnpoint-api"); ok {
		t.Error("api.ingress.enabled=false renders an Ingress")
	}
	var np networkingv1.NetworkPolicy
	into(t, mustFind(t, objs, "NetworkPolicy", "spawnpoint-api"), &np)
	for _, rule := range np.Spec.Ingress {
		for _, peer := range rule.From {
			if peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == "kube-system" {
				t.Error("api NetworkPolicy admits the ingress controller without api.ingress")
			}
		}
	}
}

// checkAPIIngressPeer: the api NetworkPolicy admits RKE2's ingress-nginx in kube-system, to the
// http port only.
func checkAPIIngressPeer(t *testing.T, objs []object) {
	t.Helper()
	var np networkingv1.NetworkPolicy
	into(t, mustFind(t, objs, "NetworkPolicy", "spawnpoint-api"), &np)
	found := false
	for _, rule := range np.Spec.Ingress {
		for _, peer := range rule.From {
			if peer.NamespaceSelector == nil || peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "kube-system" {
				continue
			}
			found = true
			if peer.PodSelector == nil || peer.PodSelector.MatchLabels["app.kubernetes.io/name"] != "rke2-ingress-nginx" {
				t.Errorf("kube-system peer without the ingress-nginx pod selector: %+v", peer)
			}
			if len(rule.Ports) != 1 || rule.Ports[0].Port.String() != "http" {
				t.Errorf("the ingress controller may reach api ports %+v, want only http", rule.Ports)
			}
		}
	}
	if !found {
		t.Error("api NetworkPolicy does not admit the internal ingress controller")
	}
}
