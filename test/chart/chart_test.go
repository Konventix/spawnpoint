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

func generatedRules(t *testing.T, file string) []rbacv1.PolicyRule {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, file))
	if err != nil {
		t.Fatal(err)
	}
	// controller-gen writes one document per scope (ClusterRole and/or Role); take the rules of all.
	docs := regexp.MustCompile(`(?m)^---\s*$`).Split(string(data), -1)
	rules := make([]rbacv1.PolicyRule, 0, len(docs))
	for _, doc := range docs {
		var role rbacv1.ClusterRole // Role and ClusterRole share the rules field.
		if err := utilyaml.Unmarshal([]byte(doc), &role); err != nil {
			t.Fatalf("decode %s: %v", file, err)
		}
		rules = append(rules, role.Rules...)
	}
	if len(rules) == 0 {
		t.Fatalf("%s has no rules", file)
	}
	return rules
}

func isClusterScoped(triple string) bool {
	groupResource := triple[:strings.LastIndex(triple, ":")]
	group, resource, _ := strings.Cut(groupResource, "/")
	resource, _, _ = strings.Cut(resource, "/") // subresources
	return clusterScoped[group+"/"+resource]
}

func TestRBACMatchesGeneratedRules(t *testing.T) {
	const ns = "cs2-test"
	objs := render(t, ns, chartDir+"/ci/prod-values.yaml")
	for role, file := range map[string]string{
		"controller": "config/rbac/role.yaml",
		"api":        "config/rbac/api/role.yaml",
		"ui":         "config/rbac/ui/role.yaml",
	} {
		t.Run(role, func(t *testing.T) {
			want := triples(generatedRules(t, file))
			var r rbacv1.Role
			into(t, mustFind(t, objs, "Role", "spawnpoint-"+role), &r)
			if r.Namespace != ns {
				t.Errorf("Role spawnpoint-%s in namespace %q, want the release namespace %q", role, r.Namespace, ns)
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
			var rb rbacv1.RoleBinding
			into(t, mustFind(t, objs, "RoleBinding", "spawnpoint-"+role), &rb)
			if rb.RoleRef.Name != "spawnpoint-"+role || len(rb.Subjects) != 1 ||
				rb.Subjects[0].Name != "spawnpoint-"+role || rb.Subjects[0].Namespace != ns {
				t.Errorf("RoleBinding spawnpoint-%s: roleRef %v subjects %v", role, rb.RoleRef, rb.Subjects)
			}
		})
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
// Role; the chart moves it into a ClusterRole named after the namespace.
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
	objs := renderChart(t, chart, "cs2", chartDir+"/ci/prod-values.yaml")
	var role rbacv1.Role
	into(t, mustFind(t, objs, "Role", "spawnpoint-controller"), &role)
	var cr rbacv1.ClusterRole
	into(t, mustFind(t, objs, "ClusterRole", "spawnpoint-controller-cs2"), &cr)
	mustFind(t, objs, "ClusterRoleBinding", "spawnpoint-controller-cs2")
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
	for name, values := range map[string][]string{
		"prod": {chartDir + "/ci/prod-values.yaml"},
		"dev":  {chartDir + "/values-dev.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			objs := render(t, "cs2", values...)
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
			for _, want := range []string{"--role=controller", "--leader-elect=true", "--namespace=cs2"} {
				if !strings.Contains(args, want) {
					t.Errorf("controller args lack %s: %s", want, args)
				}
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
			apiArgs := strings.Join(api.Spec.Template.Spec.Containers[0].Args, " ")
			if !strings.Contains(apiArgs, "--internal-bind-address=:8082") ||
				!strings.Contains(apiArgs, "--gameserver-service-account=agones-sdk") {
				t.Errorf("api args lack the internal listener: %s", apiArgs)
			}
			if !strings.Contains(args, "--internal-api-url=http://spawnpoint-api.cs2.svc.cluster.local:8082") ||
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
				if (o.Kind == "ClusterRole" || o.Kind == "ClusterRoleBinding") &&
					!strings.HasPrefix(o.Name, "spawnpoint-controller-") && !strings.HasPrefix(o.Name, "spawnpoint-api-") {
					t.Errorf("unexpected cluster-wide RBAC %s %s", o.Kind, o.Name)
				}
			}
		})
	}
}

// api.internal.enabled=false switches the listener off explicitly (the binary listens by default)
// and drops the Service port; without imagePullSecrets the controller gets no flag.
func TestInternalDisabledAndNoPullSecrets(t *testing.T) {
	objs := render(t, "cs2", chartDir+"/ci/prod-values.yaml",
		writeValues(t, "imagePullSecrets: []\napi: {internal: {enabled: false}}\ncontroller: {steamToken: disabled}"))
	var controller, api appsv1.Deployment
	into(t, mustFind(t, objs, "Deployment", "spawnpoint-controller"), &controller)
	into(t, mustFind(t, objs, "Deployment", "spawnpoint-api"), &api)
	apiArgs := api.Spec.Template.Spec.Containers[0].Args
	if !slices.Contains(apiArgs, "--internal-bind-address=") {
		t.Errorf("api args do not disable the internal listener: %v", apiArgs)
	}
	args := strings.Join(controller.Spec.Template.Spec.Containers[0].Args, " ")
	if strings.Contains(args, "--image-pull-secrets") || !strings.Contains(args, "--steam-token=disabled") {
		t.Errorf("controller args %s", args)
	}
	var svc corev1.Service
	into(t, mustFind(t, objs, "Service", "spawnpoint-api"), &svc)
	if len(svc.Spec.Ports) != 1 {
		t.Errorf("Service ports %v", svc.Spec.Ports)
	}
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
