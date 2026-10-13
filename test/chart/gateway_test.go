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

import "testing"

// Minimal shapes of the Gateway API objects the chart renders (no gateway-api module dependency;
// encoding/json matches field names case-insensitively).
type gwRef struct{ Name string }

type gwListener struct {
	Name, Protocol, Hostname string
	Port                     int
	TLS                      *struct{ CertificateRefs []gwRef }
}

type gwGateway struct {
	Metadata struct{ Annotations map[string]string }
	Spec     struct {
		GatewayClassName string
		Listeners        []gwListener
	}
}

type gwRoute struct {
	Spec struct {
		ParentRefs []gwRef
		Hostnames  []string
		Rules      []struct {
			Matches []struct {
				Path struct{ Type, Value string }
			}
			BackendRefs []struct {
				Name string
				Port int
			}
		}
	}
}

// api.gateway / ui.gateway (the SXCS platform's ADR-0038): the Gateway API successor of the internal
// Ingress. Per component one Gateway of class internal (HTTP listener on 8000, HTTPS on 8443 with
// the TLS secret, cert-manager issuer annotation) and one HTTPRoute with the Ingress's paths: the
// api only /v1, the ui everything, to the Service port number. The api NetworkPolicy keeps
// admitting the internal controller when only the Gateway is on.
func TestInternalGateway(t *testing.T) {
	objs := render(t, "spawnpoint", chartDir+"/ci/gateway-values.yaml")
	for _, tc := range []struct {
		name, host, secret, service, path string
	}{
		{"spawnpoint-api", "spawnpoint-api.cloud.sxcs.de", "spawnpoint-api-gw-tls", "spawnpoint-api", "/v1"},
		{"spawnpoint-ui", "spawnpoint.cloud.sxcs.de", "spawnpoint-ui-gw-tls", "spawnpoint-ui", "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := find(t, objs, "Ingress", tc.name); ok {
				t.Errorf("ingress.enabled=false still renders Ingress %s", tc.name)
			}
			var gw gwGateway
			into(t, mustFind(t, objs, "Gateway", tc.name), &gw)
			issuer := gw.Metadata.Annotations["cert-manager.io/cluster-issuer"]
			if gw.Spec.GatewayClassName != "internal" || issuer != "letsencrypt-prod" {
				t.Errorf("Gateway %s class %q annotations %v", tc.name, gw.Spec.GatewayClassName, gw.Metadata.Annotations)
			}
			if len(gw.Spec.Listeners) != 2 {
				t.Fatalf("Gateway %s listeners %+v, want http + https", tc.name, gw.Spec.Listeners)
			}
			for _, l := range gw.Spec.Listeners {
				if l.Hostname != tc.host {
					t.Errorf("listener %s hostname %q, want %q", l.Name, l.Hostname, tc.host)
				}
				switch l.Protocol {
				case "HTTP":
					if l.Port != 8000 || l.TLS != nil {
						t.Errorf("HTTP listener %+v, want port 8000 without TLS", l)
					}
				case "HTTPS":
					if l.Port != 8443 || l.TLS == nil || len(l.TLS.CertificateRefs) != 1 ||
						l.TLS.CertificateRefs[0].Name != tc.secret {
						t.Errorf("HTTPS listener %+v, want port 8443 with secret %s", l, tc.secret)
					}
				default:
					t.Errorf("unexpected listener protocol %q", l.Protocol)
				}
			}
			var rt gwRoute
			into(t, mustFind(t, objs, "HTTPRoute", tc.name), &rt)
			if len(rt.Spec.ParentRefs) != 1 || rt.Spec.ParentRefs[0].Name != tc.name ||
				len(rt.Spec.Hostnames) != 1 || rt.Spec.Hostnames[0] != tc.host {
				t.Errorf("HTTPRoute %s parents %+v hostnames %v", tc.name, rt.Spec.ParentRefs, rt.Spec.Hostnames)
			}
			if len(rt.Spec.Rules) != 1 || len(rt.Spec.Rules[0].Matches) != 1 || len(rt.Spec.Rules[0].BackendRefs) != 1 {
				t.Fatalf("HTTPRoute %s rules %+v, want one match and one backend", tc.name, rt.Spec.Rules)
			}
			m, b := rt.Spec.Rules[0].Matches[0].Path, rt.Spec.Rules[0].BackendRefs[0]
			if m.Type != "PathPrefix" || m.Value != tc.path || b.Name != tc.service || b.Port != 80 {
				t.Errorf("HTTPRoute %s routes %+v -> %+v, want PathPrefix %s -> %s:80", tc.name, m, b, tc.path, tc.service)
			}
		})
	}
	checkAPIIngressPeer(t, objs)

	// Default: no Gateway API objects.
	objs = render(t, "spawnpoint", chartDir+"/ci/prod-values.yaml")
	for _, kind := range []string{"Gateway", "HTTPRoute"} {
		for _, name := range []string{"spawnpoint-api", "spawnpoint-ui"} {
			if _, ok := find(t, objs, kind, name); ok {
				t.Errorf("gateway.enabled defaults to false, but %s %s renders", kind, name)
			}
		}
	}
}
