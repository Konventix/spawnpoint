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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
)

// The status page (role ui, docs/ui.md): one pod with the chart's image, its own Service, an
// Ingress on the internal face only, a NetworkPolicy that admits only the internal ingress
// controller, and a read-only Role without Secrets.
func TestUI(t *testing.T) {
	for name, tc := range map[string]struct {
		values     []string
		host, game string
	}{
		"prod": {[]string{chartDir + "/ci/prod-values.yaml"}, "spawnpoint.cloud.sxcs.de", "cs2"},
		"dev":  {[]string{chartDir + "/values-dev.yaml"}, "spawnpoint-dev.cloud.sxcs.de", "cs2-dev"},
	} {
		t.Run(name, func(t *testing.T) {
			objs := render(t, "spawnpoint", tc.values...)
			var ui, controller appsv1.Deployment
			into(t, mustFind(t, objs, "Deployment", "spawnpoint-ui"), &ui)
			into(t, mustFind(t, objs, "Deployment", "spawnpoint-controller"), &controller)
			checkPod(t, ui.Name, ui.Spec.Template.Spec)
			c := ui.Spec.Template.Spec.Containers[0]
			if c.Image != controller.Spec.Template.Spec.Containers[0].Image {
				t.Errorf("ui image %q, want the chart's image", c.Image)
			}
			if *ui.Spec.Replicas != 1 || ui.Spec.Template.Spec.ServiceAccountName != "spawnpoint-ui" {
				t.Errorf("ui replicas %d, ServiceAccount %q", *ui.Spec.Replicas, ui.Spec.Template.Spec.ServiceAccountName)
			}
			args := strings.Join(c.Args, " ")
			for _, want := range []string{"--role=ui", "--namespace=" + tc.game + " ", "--ui-bind-address=:8080",
				"--ui-api-deployment=spawnpoint-api", "--ui-address-pool-size=41", "--ui-timezone=Europe/Berlin"} {
				if !strings.Contains(args, want) {
					t.Errorf("ui args lack %s: %s", want, args)
				}
			}
			// No credential reaches the ui pod: no Secret volume, no Secret env.
			for _, v := range ui.Spec.Template.Spec.Volumes {
				if v.Secret != nil {
					t.Errorf("ui mounts Secret %s", v.Secret.SecretName)
				}
			}
			for _, e := range c.Env {
				if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
					t.Errorf("ui env %s from a Secret", e.Name)
				}
			}
			// The controller's Lease and the api Deployment are read from the pod's own namespace.
			if !podNamespaceEnv(c) {
				t.Errorf("ui lacks POD_NAMESPACE from the Downward API")
			}

			var svc corev1.Service
			into(t, mustFind(t, objs, "Service", "spawnpoint-ui"), &svc)
			if svc.Spec.Type != "" && svc.Spec.Type != corev1.ServiceTypeClusterIP || svc.Spec.Ports[0].Port != 80 ||
				svc.Spec.Ports[0].TargetPort.String() != "http" {
				t.Errorf("Service spawnpoint-ui %v %v", svc.Spec.Type, svc.Spec.Ports)
			}

			checkUIIngress(t, objs, tc.host)
			checkUINetworkPolicyAndRole(t, objs)
			if _, ok := find(t, objs, "ClusterRole", "spawnpoint-ui-spawnpoint"); ok {
				t.Error("ui has a ClusterRole")
			}
		})
	}
}

// ui.enabled=false (values.yaml) renders nothing of the ui; without the ingress or the
// NetworkPolicies the rest stays.
func TestUIToggles(t *testing.T) {
	objs := render(t, "spawnpoint", chartDir+"/ci/prod-values.yaml", writeValues(t, "ui: {enabled: false}"))
	for _, o := range objs {
		if strings.HasPrefix(o.Name, "spawnpoint-ui") {
			t.Errorf("ui.enabled=false renders %s %s", o.Kind, o.Name)
		}
	}
	objs = render(t, "spawnpoint", chartDir+"/ci/prod-values.yaml",
		writeValues(t, "ui: {ingress: {enabled: false}}\nnetworkPolicy: {enabled: false}"))
	mustFind(t, objs, "Deployment", "spawnpoint-ui")
	mustFind(t, objs, "Service", "spawnpoint-ui")
	for _, kind := range []string{"Ingress", "NetworkPolicy"} {
		if _, ok := find(t, objs, kind, "spawnpoint-ui"); ok {
			t.Errorf("%s spawnpoint-ui rendered although disabled", kind)
		}
	}
}

func checkUIIngress(t *testing.T, objs []object, host string) {
	t.Helper()
	var ing networkingv1.Ingress
	into(t, mustFind(t, objs, "Ingress", "spawnpoint-ui"), &ing)
	if ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != "nginx" {
		t.Errorf("Ingress class %v, want nginx (internal face)", ing.Spec.IngressClassName)
	}
	if len(ing.Spec.Rules) != 1 || ing.Spec.Rules[0].Host != host ||
		ing.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name != "spawnpoint-ui" {
		t.Errorf("Ingress rules %+v", ing.Spec.Rules)
	}
	if len(ing.Spec.TLS) != 1 || !slices.Equal(ing.Spec.TLS[0].Hosts, []string{host}) || ing.Spec.TLS[0].SecretName == "" {
		t.Errorf("Ingress TLS %+v", ing.Spec.TLS)
	}
	if ing.Annotations["nginx.ingress.kubernetes.io/whitelist-source-range"] != "10.0.0.0/8" ||
		ing.Annotations["cert-manager.io/cluster-issuer"] != "letsencrypt-prod" {
		t.Errorf("Ingress annotations %v", ing.Annotations)
	}

}

func checkUINetworkPolicyAndRole(t *testing.T, objs []object) {
	t.Helper()
	var np networkingv1.NetworkPolicy
	into(t, mustFind(t, objs, "NetworkPolicy", "spawnpoint-ui"), &np)
	if np.Spec.PodSelector.MatchLabels["app.kubernetes.io/component"] != "ui" || len(np.Spec.Ingress) != 1 {
		t.Fatalf("NetworkPolicy spawnpoint-ui %+v", np.Spec)
	}
	peers := np.Spec.Ingress[0].From
	if len(peers) != 1 || peers[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "kube-system" ||
		peers[0].PodSelector == nil || peers[0].PodSelector.MatchLabels["app.kubernetes.io/name"] != "rke2-ingress-nginx" {
		t.Errorf("NetworkPolicy peers %+v, want only RKE2's ingress-nginx in kube-system", peers)
	}
	if p := np.Spec.Ingress[0].Ports; len(p) != 1 || p[0].Port.String() != "http" {
		t.Errorf("NetworkPolicy ports %+v", p)
	}

	for _, name := range []string{"spawnpoint-ui", "spawnpoint-ui-release"} {
		var role rbacv1.Role
		into(t, mustFind(t, objs, "Role", name), &role)
		// Of the ConfigMaps only the version watcher's heartbeat, by name (no credentials in it).
		var rules []rbacv1.PolicyRule
		for _, r := range role.Rules {
			if name == "spawnpoint-ui" && slices.Equal(r.Resources, []string{"configmaps"}) &&
				slices.Equal(r.ResourceNames, []string{"spawnpoint-version-watcher"}) {
				continue
			}
			rules = append(rules, r)
		}
		for _, tr := range triples(rules) {
			verb := tr[strings.LastIndex(tr, ":")+1:]
			if strings.Contains(tr, "secrets") || strings.Contains(tr, "pods") || strings.Contains(tr, "configmaps") ||
				!slices.Contains([]string{"get", "list", "watch"}, verb) {
				t.Errorf("%s Role grants %s", name, tr)
			}
		}
	}
}
