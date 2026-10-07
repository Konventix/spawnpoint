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

// Package chart checks the rendered Helm chart (charts/spawnpoint) against the generated manifests:
// the Roles grant exactly the rules controller-gen made from the RBAC markers, the CRDs are the
// generated ones, and every Deployment runs the chart's image with probes, resources and a
// restricted security context. It needs the helm binary ($HELM, default helm); without it the test
// skips, unless CHART_TEST_REQUIRED=1 (make chart-test, CI).
package chart

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

const (
	repoRoot = "../.."
	chartDir = repoRoot + "/charts/spawnpoint"
)

// Cluster-scoped resources a generated rule may name (templates/_helpers.tpl,
// spawnpoint.clusterScopedResources). The chart grants them through a ClusterRole.
var clusterScoped = map[string]bool{
	"authentication.k8s.io/tokenreviews":            true,
	"authorization.k8s.io/subjectaccessreviews":     true,
	"authorization.k8s.io/selfsubjectaccessreviews": true,
	"/nodes":                        true,
	"/namespaces":                   true,
	"/persistentvolumes":            true,
	"storage.k8s.io/storageclasses": true,
	"snapshot.storage.k8s.io/volumesnapshotclasses":  true,
	"snapshot.storage.k8s.io/volumesnapshotcontents": true,
	"apiextensions.k8s.io/customresourcedefinitions": true,
	"rbac.authorization.k8s.io/clusterroles":         true,
	"rbac.authorization.k8s.io/clusterrolebindings":  true,
}

type object struct {
	Kind     string
	Name     string
	Raw      []byte
	Unstruct map[string]any
}

func helm(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("HELM")
	if bin == "" {
		bin = "helm"
	}
	if _, err := exec.LookPath(bin); err != nil {
		if os.Getenv("CHART_TEST_REQUIRED") == "1" {
			t.Fatalf("helm binary %q not found", bin)
		}
		t.Skipf("helm binary %q not found, skipping the chart test", bin)
	}
	return bin
}

// render runs helm template with the given values files in namespace ns.
func render(t *testing.T, ns string, valuesFiles ...string) []object {
	t.Helper()
	return renderChart(t, chartDir, ns, valuesFiles...)
}

func renderChart(t *testing.T, chart, ns string, valuesFiles ...string) []object {
	t.Helper()
	args := make([]string, 0, 5+2*len(valuesFiles))
	args = append(args, "template", "spawnpoint", chart, "--namespace", ns)
	for _, f := range valuesFiles {
		args = append(args, "-f", f)
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(helm(t), args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("helm %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return decodeAll(t, stdout.Bytes())
}

func decodeAll(t *testing.T, data []byte) []object {
	t.Helper()
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var out []object
	for {
		var raw runtime.RawExtension
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				return out
			}
			t.Fatalf("decode rendered manifests: %v", err)
		}
		if len(bytes.TrimSpace(raw.Raw)) == 0 || string(raw.Raw) == "null" {
			continue
		}
		var u map[string]any
		if err := utilyaml.Unmarshal(raw.Raw, &u); err != nil {
			t.Fatalf("decode object: %v", err)
		}
		meta, _ := u["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		kind, _ := u["kind"].(string)
		out = append(out, object{Kind: kind, Name: name, Raw: raw.Raw, Unstruct: u})
	}
}

func find(t *testing.T, objs []object, kind, name string) (object, bool) {
	t.Helper()
	for _, o := range objs {
		if o.Kind == kind && o.Name == name {
			return o, true
		}
	}
	return object{}, false
}

func mustFind(t *testing.T, objs []object, kind, name string) object {
	t.Helper()
	o, ok := find(t, objs, kind, name)
	if !ok {
		t.Fatalf("rendered chart has no %s %s", kind, name)
	}
	return o
}

func into(t *testing.T, o object, v any) {
	t.Helper()
	if err := utilyaml.Unmarshal(o.Raw, v); err != nil {
		t.Fatalf("decode %s %s: %v", o.Kind, o.Name, err)
	}
}

// triples flattens rules into sorted "group/resource:verb" entries, so rules that controller-gen
// grouped differently still compare equal.
func triples(rules []rbacv1.PolicyRule) []string {
	set := map[string]bool{}
	for _, r := range rules {
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, v := range r.Verbs {
					set[fmt.Sprintf("%s/%s:%s", g, res, v)] = true
				}
			}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// releaseMarkerNamespace is the marker namespace that stands for the release namespace
// (templates/_helpers.tpl, spawnpoint.releaseMarkerNamespace); every other generated rule is for the
// game namespace.
const releaseMarkerNamespace = "spawnpoint"

// generatedRules returns the rules of a generated RBAC file: those for the game namespace
// (ClusterRole and Roles of any marker namespace but spawnpoint) and those for the release namespace
// (Roles of marker namespace spawnpoint).
func generatedRules(t *testing.T, file string) (game, release []rbacv1.PolicyRule) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, file))
	if err != nil {
		t.Fatal(err)
	}
	// controller-gen writes one document per scope (ClusterRole and one Role per namespace).
	docs := regexp.MustCompile(`(?m)^---\s*$`).Split(string(data), -1)
	for _, doc := range docs {
		var role rbacv1.ClusterRole // Role and ClusterRole share the rules field.
		if err := utilyaml.Unmarshal([]byte(doc), &role); err != nil {
			t.Fatalf("decode %s: %v", file, err)
		}
		if role.Kind == "Role" && role.Namespace == releaseMarkerNamespace {
			release = append(release, role.Rules...)
		} else {
			game = append(game, role.Rules...)
		}
	}
	if len(game)+len(release) == 0 {
		t.Fatalf("%s has no rules", file)
	}
	return game, release
}

func isClusterScoped(triple string) bool {
	groupResource := triple[:strings.LastIndex(triple, ":")]
	group, resource, _ := strings.Cut(groupResource, "/")
	resource, _, _ = strings.Cut(resource, "/") // subresources
	return clusterScoped[group+"/"+resource]
}

// The generated rules are granted in the game namespace (Roles there, bound to the ServiceAccounts
// in the release namespace); the ui's release-namespace rules go into spawnpoint-ui-release.
func TestRBACMatchesGeneratedRules(t *testing.T) {
	const ns, game = "spawnpoint-test", "cs2-test"
	objs := render(t, ns, chartDir+"/ci/prod-values.yaml", writeValues(t, "gameNamespace: "+game))
	for role, file := range map[string]string{
		"controller": "config/rbac/role.yaml",
		"api":        "config/rbac/api/role.yaml",
		"ui":         "config/rbac/ui/role.yaml",
	} {
		t.Run(role, func(t *testing.T) {
			gameRules, releaseRules := generatedRules(t, file)
			want := triples(gameRules)
			if len(releaseRules) > 0 {
				var rr rbacv1.Role
				into(t, mustFind(t, objs, "Role", "spawnpoint-"+role+"-release"), &rr)
				if rr.Namespace != ns {
					t.Errorf("Role spawnpoint-%s-release in namespace %q, want the release namespace %q", role, rr.Namespace, ns)
				}
				if got, w := triples(rr.Rules), triples(releaseRules); !reflect.DeepEqual(got, w) {
					t.Errorf("release namespace rules differ from %s (run make manifests)\n got: %v\nwant: %v", file, got, w)
				}
				checkBinding(t, objs, "spawnpoint-"+role+"-release", "spawnpoint-"+role, ns, ns)
			} else if _, ok := find(t, objs, "Role", "spawnpoint-"+role+"-release"); ok {
				t.Errorf("Role spawnpoint-%s-release rendered without release namespace rules in %s", role, file)
			}
			var r rbacv1.Role
			into(t, mustFind(t, objs, "Role", "spawnpoint-"+role), &r)
			if r.Namespace != game {
				t.Errorf("Role spawnpoint-%s in namespace %q, want the game namespace %q", role, r.Namespace, game)
			}
			got := triples(r.Rules)
			for _, tr := range got {
				if isClusterScoped(tr) {
					t.Errorf("Role spawnpoint-%s grants cluster-scoped %s", role, tr)
				}
			}
			var wantCluster []string
			for _, tr := range want {
				if isClusterScoped(tr) {
					wantCluster = append(wantCluster, tr)
				}
			}
			if cr, ok := find(t, objs, "ClusterRole", "spawnpoint-"+role+"-"+ns); ok {
				var c rbacv1.ClusterRole
				into(t, cr, &c)
				got = append(got, triples(c.Rules)...)
				slices.Sort(got)
			} else if len(wantCluster) > 0 {
				t.Errorf("generated rules need cluster-scoped %v, but no ClusterRole was rendered", wantCluster)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("rendered rules differ from %s (run make manifests)\n got: %v\nwant: %v", file, got, want)
			}
			checkBinding(t, objs, "spawnpoint-"+role, "spawnpoint-"+role, game, ns)
		})
	}
}

// checkBinding checks that RoleBinding name in namespace bindNS grants Role name to ServiceAccount sa
// of the release namespace ns.
func checkBinding(t *testing.T, objs []object, name, sa, bindNS, ns string) {
	t.Helper()
	var rb rbacv1.RoleBinding
	into(t, mustFind(t, objs, "RoleBinding", name), &rb)
	if rb.Namespace != bindNS || rb.RoleRef.Kind != "Role" || rb.RoleRef.Name != name || len(rb.Subjects) != 1 ||
		rb.Subjects[0].Kind != "ServiceAccount" || rb.Subjects[0].Name != sa || rb.Subjects[0].Namespace != ns {
		t.Errorf("RoleBinding %s in %q: roleRef %v subjects %v, want ServiceAccount %s/%s in %s",
			name, rb.Namespace, rb.RoleRef, rb.Subjects, ns, sa, bindNS)
	}
}

// Managed resources (spec §5): only Roles in the game namespace may grant them. Spawnpoint's own
// objects (leader election Lease, api Deployment): only Roles in the release namespace. Every
// ServiceAccount lives in the release namespace.
func TestRoleNamespaces(t *testing.T) {
	const ns, game = "spawnpoint", "cs2"
	objs := render(t, ns, chartDir+"/ci/prod-values.yaml")
	managedGroups := map[string]bool{
		"spawnpoint.sxcs.de": true, "agones.dev": true, "autoscaling.agones.dev": true,
		"allocation.agones.dev": true, "snapshot.storage.k8s.io": true, "batch": true,
	}
	managedCore := map[string]bool{
		"secrets": true, "pods": true, "services": true, "configmaps": true, "persistentvolumeclaims": true,
	}
	ownGroups := map[string]bool{"coordination.k8s.io": true, "apps": true}
	inRelease := map[string]bool{}
	for _, o := range objs {
		switch o.Kind {
		case "ServiceAccount":
			var sa corev1.ServiceAccount
			into(t, o, &sa)
			if sa.Namespace != ns {
				t.Errorf("ServiceAccount %s in %q, want the release namespace", sa.Name, sa.Namespace)
			}
		case "Role":
			var r rbacv1.Role
			into(t, o, &r)
			switch r.Namespace {
			case ns:
				inRelease[r.Name] = true
				for _, rule := range r.Rules {
					for _, g := range rule.APIGroups {
						for _, res := range rule.Resources {
							if managedGroups[g] || (g == "" && managedCore[res]) {
								t.Errorf("Role %s in the release namespace grants managed %s/%s", r.Name, g, res)
							}
						}
					}
				}
			case game:
				for _, rule := range r.Rules {
					for _, g := range rule.APIGroups {
						if ownGroups[g] {
							t.Errorf("Role %s in the game namespace grants %s %v (Spawnpoint's own objects)", r.Name, g, rule.Resources)
						}
					}
				}
			default:
				t.Errorf("Role %s in namespace %q, neither release nor game namespace", r.Name, r.Namespace)
			}
		case "RoleBinding":
			var rb rbacv1.RoleBinding
			into(t, o, &rb)
			for _, s := range rb.Subjects {
				if s.Namespace != ns {
					t.Errorf("RoleBinding %s/%s binds %s/%s outside the release namespace", rb.Namespace, rb.Name, s.Namespace, s.Name)
				}
			}
		}
	}
	want := map[string]bool{"spawnpoint-leader-election": true, "spawnpoint-ui-release": true}
	if !reflect.DeepEqual(inRelease, want) {
		t.Errorf("Roles in the release namespace %v, want %v", inRelease, want)
	}
	// The golden PVC belongs to the game namespace like the build Jobs that mount it.
	var pvc corev1.PersistentVolumeClaim
	into(t, mustFind(t, objs, "PersistentVolumeClaim", "cs2-golden"), &pvc)
	if pvc.Namespace != game {
		t.Errorf("golden PVC in %q, want the game namespace %q", pvc.Namespace, game)
	}
}

// gameNamespace is required: without it the chart does not render.
func TestGameNamespaceRequired(t *testing.T) {
	args := []string{"template", "spawnpoint", chartDir, "--namespace", "spawnpoint",
		"-f", chartDir + "/ci/prod-values.yaml", "--set", "gameNamespace="}
	out, err := exec.Command(helm(t), args...).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "gameNamespace is required") {
		t.Errorf("helm template without gameNamespace: err %v, output %s", err, out)
	}
}

func TestCRDsMatchGenerated(t *testing.T) {
	objs := render(t, "cs2", chartDir+"/ci/prod-values.yaml")
	files, err := filepath.Glob(filepath.Join(repoRoot, "config/crd/bases/*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no generated CRDs: %v", err)
	}
	rendered := 0
	for _, o := range objs {
		if o.Kind == "CustomResourceDefinition" {
			rendered++
		}
	}
	if rendered != len(files) {
		t.Errorf("chart renders %d CRDs, config/crd/bases has %d (run make manifests)", rendered, len(files))
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var want map[string]any
		if err := utilyaml.Unmarshal(data, &want); err != nil {
			t.Fatal(err)
		}
		name := want["metadata"].(map[string]any)["name"].(string)
		got := mustFind(t, objs, "CustomResourceDefinition", name)
		if !reflect.DeepEqual(got.Unstruct["spec"], want["spec"]) {
			t.Errorf("CRD %s differs from %s (run make manifests)", name, f)
		}
		annotations := got.Unstruct["metadata"].(map[string]any)["annotations"].(map[string]any)
		if annotations["helm.sh/resource-policy"] != "keep" {
			t.Errorf("CRD %s lacks helm.sh/resource-policy: keep", name)
		}
	}

	off := render(t, "cs2-dev", chartDir+"/ci/prod-values.yaml", writeValues(t, "crds: {install: false}"))
	for _, o := range off {
		if o.Kind == "CustomResourceDefinition" {
			t.Errorf("crds.install=false still renders CRD %s", o.Name)
		}
	}
}

// A marker on a cluster-scoped resource (TokenReview for the token claim, M8) cannot go into a
// Role; the chart moves it into a ClusterRole named after the release namespace.
func TestClusterScopedRulesSplit(t *testing.T) {
	chart := filepath.Join(t.TempDir(), "spawnpoint")
	if out, err := exec.Command("cp", "-r", chartDir, chart).CombinedOutput(); err != nil {
		t.Fatalf("copy chart: %v: %s", err, out)
	}
	rolePath := filepath.Join(chart, "files/rbac/controller-role.yaml")
	data, err := os.ReadFile(rolePath)
	if err != nil {
		t.Fatal(err)
	}
	extra := "- apiGroups:\n  - authentication.k8s.io\n  - \"\"\n" +
		"  resources:\n  - tokenreviews\n  - pods\n  verbs:\n  - create\n"
	if err := os.WriteFile(rolePath, append(data, []byte(extra)...), 0o600); err != nil {
		t.Fatal(err)
	}
	objs := renderChart(t, chart, "spawnpoint", chartDir+"/ci/prod-values.yaml")
	var role rbacv1.Role
	into(t, mustFind(t, objs, "Role", "spawnpoint-controller"), &role)
	var cr rbacv1.ClusterRole
	into(t, mustFind(t, objs, "ClusterRole", "spawnpoint-controller-spawnpoint"), &cr)
	mustFind(t, objs, "ClusterRoleBinding", "spawnpoint-controller-spawnpoint")
	roleTriples, crTriples := strings.Join(triples(role.Rules), " "), triples(cr.Rules)
	if strings.Contains(roleTriples, "tokenreviews") || !strings.Contains(roleTriples, "/pods:create") {
		t.Errorf("Role rules %s", roleTriples)
	}
	if !reflect.DeepEqual(crTriples, []string{"/tokenreviews:create", "authentication.k8s.io/tokenreviews:create"}) {
		t.Errorf("ClusterRole rules %v", crTriples)
	}
}

func writeValues(t *testing.T, content string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestWorkloads(t *testing.T) {
	for name, tc := range map[string]struct {
		ns, game string
		values   []string
	}{
		"prod": {"spawnpoint", "cs2", []string{chartDir + "/ci/prod-values.yaml"}},
		"dev":  {"spawnpoint-dev", "cs2-dev", []string{chartDir + "/values-dev.yaml"}},
	} {
		t.Run(name, func(t *testing.T) {
			objs := render(t, tc.ns, tc.values...)
			var controller, api appsv1.Deployment
			into(t, mustFind(t, objs, "Deployment", "spawnpoint-controller"), &controller)
			into(t, mustFind(t, objs, "Deployment", "spawnpoint-api"), &api)

			image := controller.Spec.Template.Spec.Containers[0].Image
			if strings.HasSuffix(image, ":latest") || !strings.HasPrefix(image, "registry.sxcs.de/spawnpoint/spawnpoint:") {
				t.Errorf("controller image %q", image)
			}
			if got := env(controller.Spec.Template.Spec.Containers[0], "SPAWNPOINT_IMAGE"); got != image {
				t.Errorf("SPAWNPOINT_IMAGE %q, want the controller's own image %q", got, image)
			}
			if got := api.Spec.Template.Spec.Containers[0].Image; got != image {
				t.Errorf("api image %q, want %q", got, image)
			}
			if *controller.Spec.Replicas != 1 {
				t.Errorf("controller replicas %d", *controller.Spec.Replicas)
			}
			args := strings.Join(controller.Spec.Template.Spec.Containers[0].Args, " ")
			for _, want := range []string{"--role=controller", "--leader-elect=true", "--namespace=" + tc.game + " "} {
				if !strings.Contains(args, want) {
					t.Errorf("controller args lack %s: %s", want, args)
				}
			}
			// Every role works on the game namespace; the controller's Lease goes into the pod's
			// own namespace (POD_NAMESPACE, the default of --release-namespace).
			apiArgs := strings.Join(api.Spec.Template.Spec.Containers[0].Args, " ")
			if !strings.Contains(apiArgs, "--namespace="+tc.game+" ") {
				t.Errorf("api args lack --namespace=%s: %s", tc.game, apiArgs)
			}
			if !podNamespaceEnv(controller.Spec.Template.Spec.Containers[0]) {
				t.Errorf("controller lacks POD_NAMESPACE from the Downward API")
			}
			if strings.Contains(args, "--release-namespace") {
				t.Errorf("controller args set --release-namespace; it comes from POD_NAMESPACE: %s", args)
			}
			for _, d := range []appsv1.Deployment{controller, api} {
				checkPod(t, d.Name, d.Spec.Template.Spec)
			}
			// The pods the controller creates run the same private image: the chart's pull secrets
			// reach them through --image-pull-secrets.
			if !strings.Contains(args, "--image-pull-secrets=spawnpoint-registry-pull") {
				t.Errorf("controller args lack --image-pull-secrets: %s", args)
			}
			// Token claim (M8): the api serves the internal port that the controller points
			// token-claim at, and the Service and NetworkPolicy expose it.
			if !strings.Contains(apiArgs, "--internal-bind-address=:8082") ||
				!strings.Contains(apiArgs, "--gameserver-service-account=agones-sdk") {
				t.Errorf("api args lack the internal listener: %s", apiArgs)
			}
			// The game server pods (game namespace) reach the api in the release namespace.
			if !strings.Contains(args, "--internal-api-url=http://spawnpoint-api."+tc.ns+".svc.cluster.local:8082") ||
				!strings.Contains(args, "--steam-token=") {
				t.Errorf("controller args lack the token claim settings: %s", args)
			}

			var svc corev1.Service
			into(t, mustFind(t, objs, "Service", "spawnpoint-api"), &svc)
			if svc.Spec.Ports[0].Port != 80 || svc.Spec.Ports[0].TargetPort.String() != "http" {
				t.Errorf("Service spawnpoint-api ports %v", svc.Spec.Ports)
			}
			_, hasPDB := find(t, objs, "PodDisruptionBudget", "spawnpoint-api")
			if hasPDB != (*api.Spec.Replicas > 1) {
				t.Errorf("PodDisruptionBudget rendered %v with %d api replicas", hasPDB, *api.Spec.Replicas)
			}
			for _, o := range objs {
				// The aggregated roles for people bind nobody (aggregate_test.go).
				if o.Kind == "ClusterRole" && (o.Name == "spawnpoint-aggregate-view" || o.Name == "spawnpoint-aggregate-edit") {
					continue
				}
				if (o.Kind == "ClusterRole" || o.Kind == "ClusterRoleBinding") &&
					!strings.HasPrefix(o.Name, "spawnpoint-controller-") && !strings.HasPrefix(o.Name, "spawnpoint-api-") {
					t.Errorf("unexpected cluster-wide RBAC %s %s", o.Kind, o.Name)
				}
			}
		})
	}
}

// The api's internal claim port admits the game namespace (where the game server pods run), not
// the release namespace's own pods; the policy itself lives in the release namespace.
func TestInternalClaimNetworkPolicy(t *testing.T) {
	objs := render(t, "spawnpoint", chartDir+"/ci/prod-values.yaml")
	var np networkingv1.NetworkPolicy
	into(t, mustFind(t, objs, "NetworkPolicy", "spawnpoint-api"), &np)
	if np.Namespace != "spawnpoint" {
		t.Errorf("NetworkPolicy spawnpoint-api in %q, want the release namespace", np.Namespace)
	}
	var found bool
	for _, rule := range np.Spec.Ingress {
		if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || rule.Ports[0].Port.String() != "internal" {
			continue
		}
		found = true
		if len(rule.From) != 1 || rule.From[0].PodSelector != nil || rule.From[0].NamespaceSelector == nil ||
			!maps.Equal(rule.From[0].NamespaceSelector.MatchLabels, map[string]string{"kubernetes.io/metadata.name": "cs2"}) {
			t.Errorf("internal port peers %+v, want only namespace cs2", rule.From)
		}
	}
	if !found {
		t.Errorf("NetworkPolicy spawnpoint-api has no rule for the internal port")
	}
}

// api.internal.enabled=false does not render: every game server stores its RCON password through
// the internal endpoint (spec §7, §9). Without imagePullSecrets the controller gets no flag.
func TestInternalRequiredAndNoPullSecrets(t *testing.T) {
	args := []string{"template", "spawnpoint", chartDir, "--namespace", "spawnpoint",
		"-f", chartDir + "/ci/prod-values.yaml", "--set", "api.internal.enabled=false"}
	out, err := exec.Command(helm(t), args...).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "api.internal.enabled=false is no longer supported") {
		t.Errorf("helm template with api.internal.enabled=false: err %v, output %s", err, out)
	}

	objs := render(t, "cs2", chartDir+"/ci/prod-values.yaml",
		writeValues(t, "imagePullSecrets: []\ncontroller: {steamToken: disabled}"))
	var controller appsv1.Deployment
	into(t, mustFind(t, objs, "Deployment", "spawnpoint-controller"), &controller)
	joined := strings.Join(controller.Spec.Template.Spec.Containers[0].Args, " ")
	if strings.Contains(joined, "--image-pull-secrets") || !strings.Contains(joined, "--steam-token=disabled") ||
		!strings.Contains(joined, "--internal-api-url=") {
		t.Errorf("controller args %s", joined)
	}
}

// podNamespaceEnv reports whether c gets POD_NAMESPACE from metadata.namespace.
func podNamespaceEnv(c corev1.Container) bool {
	for _, e := range c.Env {
		if e.Name == "POD_NAMESPACE" {
			return e.ValueFrom != nil && e.ValueFrom.FieldRef != nil && e.ValueFrom.FieldRef.FieldPath == "metadata.namespace"
		}
	}
	return false
}

func env(c corev1.Container, name string) string {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

func checkPod(t *testing.T, name string, spec corev1.PodSpec) {
	t.Helper()
	if spec.SecurityContext == nil || spec.SecurityContext.RunAsNonRoot == nil || !*spec.SecurityContext.RunAsNonRoot {
		t.Errorf("%s: pod not runAsNonRoot", name)
	}
	for _, c := range spec.Containers {
		if c.LivenessProbe == nil || c.LivenessProbe.HTTPGet == nil || c.LivenessProbe.HTTPGet.Path != "/healthz" {
			t.Errorf("%s/%s: no /healthz liveness probe", name, c.Name)
		}
		if c.ReadinessProbe == nil || c.ReadinessProbe.HTTPGet == nil || c.ReadinessProbe.HTTPGet.Path != "/readyz" {
			t.Errorf("%s/%s: no /readyz readiness probe", name, c.Name)
		}
		if c.Resources.Requests.Memory().IsZero() || c.Resources.Limits.Memory().IsZero() {
			t.Errorf("%s/%s: memory request or limit missing", name, c.Name)
		}
		sc := c.SecurityContext
		if sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem ||
			sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
			t.Errorf("%s/%s: security context not restricted", name, c.Name)
		}
		hasMetrics := false
		for _, p := range c.Ports {
			if p.Name == "metrics" || p.Name == "http" {
				hasMetrics = true
			}
		}
		if !hasMetrics {
			t.Errorf("%s/%s: no metrics port", name, c.Name)
		}
	}
}

// The version watcher's Role (game namespace): GameBuilds, and of the ConfigMaps only its heartbeat
// spawnpoint-version-watcher by name (create cannot be limited by name, spec §6.4).
func TestVersionWatcherRole(t *testing.T) {
	objs := render(t, "spawnpoint", chartDir+"/ci/prod-values.yaml")
	var role rbacv1.Role
	into(t, mustFind(t, objs, "Role", "spawnpoint-version-watcher"), &role)
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"spawnpoint.sxcs.de"}, Resources: []string{"gamebuilds"}, Verbs: []string{"get", "create"}},
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"create"}},
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"spawnpoint-version-watcher"},
			Verbs: []string{"get", "update"}},
	}
	if !reflect.DeepEqual(role.Rules, want) {
		t.Errorf("Role spawnpoint-version-watcher rules %+v, want %+v", role.Rules, want)
	}
	off := render(t, "spawnpoint", chartDir+"/ci/prod-values.yaml", writeValues(t, "versionWatcher: {enabled: false}"))
	if _, ok := find(t, off, "Role", "spawnpoint-version-watcher"); ok {
		t.Error("versionWatcher.enabled=false still renders the Role")
	}
}
