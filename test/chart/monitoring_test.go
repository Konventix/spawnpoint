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
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// The kinds the monitoring block renders (templates/monitoring).
var monitoringKinds = []string{"VMServiceScrape", "VMRule", "GrafanaDashboard"}

// The dashboards in files/dashboards and their uid and title.
var dashboards = map[string]string{
	"spawnpoint-overview":    "Spawnpoint Overview",
	"spawnpoint-logs":        "Spawnpoint Logs",
	"spawnpoint-gameservers": "Spawnpoint Game servers",
}

// Namespaces of the monitoring tests: the release (Spawnpoint's pods, scrapes, rules, dashboards)
// and the game namespace of the CI fixture (game server, build and verification pods).
const (
	releaseNS = "spawnpoint"
	gameNS    = "cs2"
)

// monitoringOn renders the CI fixture (monitoring.enabled) with extra lines below monitoring:.
func monitoringOn(t *testing.T, extra string) []object {
	t.Helper()
	return render(t, releaseNS, chartDir+"/ci/prod-values.yaml", writeValues(t, "monitoring:\n  enabled: true\n"+extra))
}

func countKind(objs []object, kind string) int {
	n := 0
	for _, o := range objs {
		if o.Kind == kind {
			n++
		}
	}
	return n
}

// Without monitoring.enabled (values.yaml, values-dev.yaml) the chart renders none of the
// monitoring objects, so it installs where their CRDs are missing (kind).
func TestMonitoringOffByDefault(t *testing.T) {
	for name, values := range map[string][]string{
		"defaults": {writeValues(t,
			"gameNamespace: cs2\napi: {oidc: {issuerURL: https://idp.example/, audience: spawnpoint}}")},
		"dev": {chartDir + "/values-dev.yaml"},
		"off": {chartDir + "/ci/prod-values.yaml", writeValues(t, "monitoring: {enabled: false}")},
	} {
		objs := render(t, releaseNS, values...)
		for _, kind := range monitoringKinds {
			if n := countKind(objs, kind); n != 0 {
				t.Errorf("%s: %d %s without monitoring.enabled", name, n, kind)
			}
		}
	}
}

func TestMonitoringSwitches(t *testing.T) {
	for _, tc := range []struct {
		extra                  string
		scrapes, rules, boards int
	}{
		{"", 2, 1, len(dashboards)},
		{"  rules: {enabled: false}\n", 2, 0, len(dashboards)},
		{"  dashboards: {enabled: false}\n", 2, 1, 0},
	} {
		objs := monitoringOn(t, tc.extra)
		got := []int{countKind(objs, "VMServiceScrape"), countKind(objs, "VMRule"), countKind(objs, "GrafanaDashboard")}
		if want := []int{tc.scrapes, tc.rules, tc.boards}; !slices.Equal(got, want) {
			t.Errorf("monitoring.enabled with %q: VMServiceScrape, VMRule, GrafanaDashboard = %v, want %v", tc.extra, got, want)
		}
	}
}

// The scrapes select exactly the pods behind the metrics Services, on ports those Services have,
// and the NetworkPolicies let the victoria-metrics namespace reach them.
func TestServiceScrapes(t *testing.T) {
	objs := monitoringOn(t, "")
	for _, tc := range []struct{ scrape, service, port, job string }{
		{"spawnpoint-controller", "spawnpoint-controller-metrics", "metrics", "spawnpoint-controller"},
		{"spawnpoint-api", "spawnpoint-api", "http", "spawnpoint-api"},
	} {
		var scrape struct {
			Metadata struct{ Namespace string }
			Spec     struct {
				Selector struct {
					MatchLabels map[string]string `json:"matchLabels"`
				}
				NamespaceSelector map[string]any `json:"namespaceSelector"`
				Endpoints         []struct {
					Port, Path, Scheme string
					RelabelConfigs     []map[string]string `json:"relabelConfigs"`
				}
			}
		}
		into(t, mustFind(t, objs, "VMServiceScrape", tc.scrape), &scrape)
		var svc corev1.Service
		into(t, mustFind(t, objs, "Service", tc.service), &svc)
		if scrape.Metadata.Namespace != releaseNS || scrape.Spec.NamespaceSelector != nil {
			t.Errorf("%s: namespace %q, namespaceSelector %v; want the release namespace", tc.scrape,
				scrape.Metadata.Namespace, scrape.Spec.NamespaceSelector)
		}
		if !subset(scrape.Spec.Selector.MatchLabels, svc.Labels) {
			t.Errorf("%s selects %v, Service %s has labels %v",
				tc.scrape, scrape.Spec.Selector.MatchLabels, tc.service, svc.Labels)
		}
		// Only this Service: the other component's Service must not match.
		for _, other := range []string{"spawnpoint-controller-metrics", "spawnpoint-api"} {
			if other == tc.service {
				continue
			}
			var o corev1.Service
			into(t, mustFind(t, objs, "Service", other), &o)
			if subset(scrape.Spec.Selector.MatchLabels, o.Labels) {
				t.Errorf("%s also selects Service %s", tc.scrape, other)
			}
		}
		if len(scrape.Spec.Endpoints) != 1 {
			t.Fatalf("%s endpoints %v", tc.scrape, scrape.Spec.Endpoints)
		}
		ep := scrape.Spec.Endpoints[0]
		if !slices.ContainsFunc(svc.Spec.Ports, func(p corev1.ServicePort) bool { return p.Name == ep.Port }) {
			t.Errorf("%s scrapes port %q, Service %s has %v", tc.scrape, ep.Port, tc.service, svc.Spec.Ports)
		}
		if ep.Path != "/metrics" || ep.Scheme != "http" {
			t.Errorf("%s endpoint %s %s", tc.scrape, ep.Scheme, ep.Path)
		}
		if !slices.ContainsFunc(ep.RelabelConfigs, func(r map[string]string) bool {
			return r["targetLabel"] == "job" && r["replacement"] == tc.job
		}) {
			t.Errorf("%s does not set job=%s: %v", tc.scrape, tc.job, ep.RelabelConfigs)
		}
	}

	for _, tc := range []struct{ policy, port string }{
		{"spawnpoint-controller", "metrics"},
		{"spawnpoint-api", "http"},
	} {
		var np networkingv1.NetworkPolicy
		into(t, mustFind(t, objs, "NetworkPolicy", tc.policy), &np)
		allowed := false
		for _, rule := range np.Spec.Ingress {
			fromVM := slices.ContainsFunc(rule.From, func(p networkingv1.NetworkPolicyPeer) bool {
				return p.NamespaceSelector != nil &&
					p.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == "victoria-metrics"
			})
			onPort := slices.ContainsFunc(rule.Ports, func(p networkingv1.NetworkPolicyPort) bool {
				return p.Port != nil && p.Port.String() == tc.port
			})
			allowed = allowed || (fromVM && onPort)
		}
		if !allowed {
			t.Errorf("NetworkPolicy %s does not admit victoria-metrics on port %s", tc.policy, tc.port)
		}
	}
}

func subset(sel, labels map[string]string) bool {
	for k, v := range sel {
		if labels[k] != v {
			return false
		}
	}
	return len(sel) > 0
}

type vmRule struct {
	Alert       string
	Expr        string
	For         string
	Labels      map[string]string
	Annotations map[string]string
}

func renderedRules(t *testing.T, objs []object) []vmRule {
	t.Helper()
	var rule struct {
		Metadata struct{ Namespace string }
		Spec     struct {
			Groups []struct {
				Name  string
				Rules []vmRule
			}
		}
	}
	into(t, mustFind(t, objs, "VMRule", "spawnpoint"), &rule)
	if rule.Metadata.Namespace != releaseNS {
		t.Errorf("VMRule namespace %q", rule.Metadata.Namespace)
	}
	var out []vmRule
	for _, g := range rule.Spec.Groups {
		out = append(out, g.Rules...)
	}
	return out
}

// Metric names the code defines (the spawnpoint_* names in internal/) plus the series of the
// stack and of controller-runtime the rules and dashboards use.
func knownMetrics(t *testing.T) map[string]bool {
	t.Helper()
	known := map[string]bool{}
	for _, name := range []string{
		"up", "ALERTS",
		"controller_runtime_reconcile_total", "controller_runtime_reconcile_errors_total",
		"controller_runtime_reconcile_time_seconds_bucket", "workqueue_depth", "process_resident_memory_bytes",
		// cAdvisor and kube-state-metrics (victoria-metrics-k8s-stack).
		"container_cpu_usage_seconds_total", "container_cpu_cfs_throttled_periods_total", "container_cpu_cfs_periods_total",
		"container_memory_working_set_bytes",
		"container_network_receive_bytes_total", "container_network_transmit_bytes_total",
		"kube_pod_container_info", "kube_pod_container_resource_limits", "kube_pod_container_status_restarts_total",
		"kube_pod_status_phase",
		// Kubelet volume stats (SpawnpointGoldenPVCFull).
		"kubelet_volume_stats_used_bytes", "kubelet_volume_stats_capacity_bytes",
	} {
		known[name] = true
	}
	re := regexp.MustCompile(`"(spawnpoint_[a-z_]+)"`)
	err := filepath.WalkDir(repoRoot+"/internal", func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range re.FindAllStringSubmatch(string(data), -1) {
			known[m[1]] = true
			for _, suffix := range []string{"_bucket", "_count", "_sum"} {
				known[m[1]+suffix] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return known
}

// checkExpr parses a MetricsQL expression (vmalert's dialect, a superset of PromQL) and reports
// metric names nobody exports.
func checkExpr(t *testing.T, where, expr string, known map[string]bool) {
	t.Helper()
	e, err := metricsql.Parse(expr)
	if err != nil {
		t.Errorf("%s: %v\n%s", where, err, expr)
		return
	}
	metricsql.VisitAll(e, func(e metricsql.Expr) {
		me, ok := e.(*metricsql.MetricExpr)
		if !ok {
			return
		}
		for _, filters := range me.LabelFilterss {
			for _, f := range filters {
				if f.Label == "__name__" && !known[f.Value] {
					t.Errorf("%s uses unknown metric %s", where, f.Value)
				}
			}
		}
	})
}

func TestVMRule(t *testing.T) {
	objs := monitoringOn(t, "")
	rules := renderedRules(t, objs)
	known := knownMetrics(t)
	ops, err := os.ReadFile(repoRoot + "/docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	// The alerts spec §13 asks for, plus availability, webhooks and the API.
	want := []string{
		"SpawnpointControllerDown", "SpawnpointAPIDown", "SpawnpointReconcileErrors", "SpawnpointAPIErrors",
		"SpawnpointNoReadyServers", "SpawnpointLeaseFailed", "SpawnpointBuildDrift", "SpawnpointBuildFailed",
		"SpawnpointSteamPoolExhausted", "SpawnpointSteamAPIErrors", "SpawnpointWebhookFailing", "SpawnpointWebhookGaveUp",
		"SpawnpointGoldenPVCFull",
	}
	seen := map[string]bool{}
	for _, r := range rules {
		if r.Alert == "" || seen[r.Alert] {
			t.Errorf("alert name %q empty or duplicate", r.Alert)
		}
		seen[r.Alert] = true
		checkExpr(t, r.Alert, r.Expr, known)
		// Spawnpoint's own metrics carry the release namespace; the kubelet's volume stats the
		// namespace of the PVC, the game namespace.
		if strings.Contains(r.Expr, "kubelet_volume_stats_") {
			if !strings.Contains(r.Expr, `namespace="`+gameNS+`", persistentvolumeclaim="cs2-golden"`) {
				t.Errorf("%s does not select the golden PVC in the game namespace: %s", r.Alert, r.Expr)
			}
		} else if !strings.Contains(r.Expr, `namespace="`+releaseNS+`"`) {
			t.Errorf("%s does not select the release namespace: %s", r.Alert, r.Expr)
		}
		if r.For != "" {
			if _, err := time.ParseDuration(r.For); err != nil {
				t.Errorf("%s for %q: %v", r.Alert, r.For, err)
			}
		}
		if r.Labels["team"] != "spawnpoint" || r.Labels["namespace"] != releaseNS ||
			(r.Labels["severity"] != "warning" && r.Labels["severity"] != "critical") {
			t.Errorf("%s labels %v", r.Alert, r.Labels)
		}
		if r.Annotations["summary"] == "" || r.Annotations["description"] == "" {
			t.Errorf("%s lacks summary or description", r.Alert)
		}
		anchor := "#" + strings.ToLower(r.Alert)
		if !strings.HasSuffix(r.Annotations["runbook_url"], "/docs/operations.md"+anchor) {
			t.Errorf("%s runbook_url %q", r.Alert, r.Annotations["runbook_url"])
		}
		if !regexp.MustCompile(`(?m)^### ` + r.Alert + `$`).Match(ops) {
			t.Errorf("docs/operations.md has no section ### %s", r.Alert)
		}
	}
	for _, name := range want {
		if !seen[name] {
			t.Errorf("no alert %s", name)
		}
	}

	// The thresholds come from the values.
	rules = renderedRules(t, monitoringOn(t,
		"  rules: {buildDriftFor: 2h, apiErrorRatio: 0.2, goldenPVCFullRatio: 0.9, goldenPVCLookback: 24h}\n"))
	for _, r := range rules {
		if r.Alert == "SpawnpointBuildDrift" && r.For != "2h" {
			t.Errorf("SpawnpointBuildDrift for %q, want 2h", r.For)
		}
		if r.Alert == "SpawnpointAPIErrors" && !strings.Contains(r.Expr, "> 0.2") {
			t.Errorf("SpawnpointAPIErrors expr %s", r.Expr)
		}
		if r.Alert == "SpawnpointGoldenPVCFull" &&
			(!strings.Contains(r.Expr, "> 0.9") || !strings.Contains(r.Expr, "[24h]")) {
			t.Errorf("SpawnpointGoldenPVCFull expr %s", r.Expr)
		}
	}
}

// Grafana variables a query may use, replaced by a sample value before parsing.
var grafanaVars = strings.NewReplacer("$__rate_interval", "1m", "$__range", "6h", "$__interval", "1m")

type dashboard struct {
	UID        string
	Title      string
	Templating struct {
		List []struct {
			Name, Type string
			Query      any
			Current    struct{ Value any }
		}
	}
	Panels []panel
}

type panel struct {
	Type       string
	Title      string
	Datasource struct{ Type, UID string }
	Targets    []struct {
		Datasource struct{ Type, UID string }
		Expr       string
	}
	Panels []panel
}

func TestGrafanaDashboards(t *testing.T) {
	objs := monitoringOn(t, "")
	known := knownMetrics(t)
	files, err := filepath.Glob(chartDir + "/files/dashboards/*.json")
	if err != nil || len(files) != len(dashboards) {
		t.Fatalf("files/dashboards: %v %v, want %d dashboards", files, err, len(dashboards))
	}
	seen := map[string]bool{}
	for _, f := range files {
		name := "spawnpoint-" + strings.TrimSuffix(filepath.Base(f), ".json")
		var cr struct {
			Metadata struct{ Namespace string }
			Spec     struct {
				Folder                    string
				AllowCrossNamespaceImport bool `json:"allowCrossNamespaceImport"`
				InstanceSelector          struct {
					MatchLabels map[string]string `json:"matchLabels"`
				} `json:"instanceSelector"`
				JSON string `json:"json"`
			}
		}
		into(t, mustFind(t, objs, "GrafanaDashboard", name), &cr)
		if cr.Metadata.Namespace != releaseNS || cr.Spec.Folder != "Spawnpoint" || !cr.Spec.AllowCrossNamespaceImport ||
			!maps.Equal(cr.Spec.InstanceSelector.MatchLabels, map[string]string{"dashboards": "grafana"}) {
			t.Errorf("%s spec: namespace %q folder %q cross-namespace %v selector %v", name, cr.Metadata.Namespace,
				cr.Spec.Folder, cr.Spec.AllowCrossNamespaceImport, cr.Spec.InstanceSelector.MatchLabels)
		}
		if strings.Contains(cr.Spec.JSON, "__NAMESPACE__") || strings.Contains(cr.Spec.JSON, "__GAME_NAMESPACE__") {
			t.Errorf("%s: __NAMESPACE__ or __GAME_NAMESPACE__ not replaced", name)
		}
		var d dashboard
		if err := json.Unmarshal([]byte(cr.Spec.JSON), &d); err != nil {
			t.Errorf("%s: dashboard JSON: %v", name, err)
			continue
		}
		if dashboards[d.UID] != d.Title || d.UID != name {
			t.Errorf("%s: uid %q title %q", name, d.UID, d.Title)
		}
		if seen[d.UID] {
			t.Errorf("duplicate uid %s", d.UID)
		}
		seen[d.UID] = true
		checkDashboard(t, name, d, known)
	}
}

func checkDashboard(t *testing.T, name string, d dashboard, known map[string]bool) {
	t.Helper()
	vars := map[string]string{}
	for _, v := range d.Templating.List {
		vars[v.Name] = v.Type
		switch v.Name {
		case "namespace":
			if v.Current.Value != releaseNS {
				t.Errorf("%s: namespace variable defaults to %v, want the release namespace", name, v.Current.Value)
			}
		case "game_namespace":
			if v.Current.Value != gameNS {
				t.Errorf("%s: game_namespace variable defaults to %v, want the game namespace", name, v.Current.Value)
			}
		case "ds":
			if v.Type != "datasource" || v.Query != "prometheus" || v.Current.Value != "VictoriaMetrics" {
				t.Errorf("%s: ds variable %+v", name, v)
			}
		case "logs":
			if v.Type != "datasource" || v.Query != "victoriametrics-logs-datasource" || v.Current.Value != "VictoriaLogs" {
				t.Errorf("%s: logs variable %+v", name, v)
			}
		}
	}
	if vars["ds"] != "datasource" || vars["namespace"] == "" {
		t.Errorf("%s: variables %v, want ds and namespace", name, vars)
	}
	var walk func([]panel)
	walk = func(ps []panel) {
		for _, p := range ps {
			walk(p.Panels)
			if p.Type == "row" {
				continue
			}
			if len(p.Targets) == 0 {
				t.Errorf("%s: panel %q has no query", name, p.Title)
			}
			for i, tg := range p.Targets {
				where := fmt.Sprintf("%s: panel %q target %d", name, p.Title, i)
				switch tg.Datasource.UID {
				case "${ds}":
					if tg.Datasource.Type != "prometheus" {
						t.Errorf("%s: datasource type %q", where, tg.Datasource.Type)
					}
					checkExpr(t, where, grafanaVars.Replace(tg.Expr), known)
					checkPromNamespaces(t, where, tg.Expr, vars)
				case "${logs}":
					if tg.Datasource.Type != "victoriametrics-logs-datasource" || vars["logs"] != "datasource" {
						t.Errorf("%s: logs datasource %+v", where, tg.Datasource)
					}
					checkLogNamespaces(t, where, tg.Expr, vars)
				default:
					t.Errorf("%s: datasource uid %q, want ${ds} or ${logs}", where, tg.Datasource.UID)
				}
			}
		}
	}
	walk(d.Panels)
}

// Spawnpoint's metrics (spawnpoint_*, up, controller-runtime) carry the release namespace of the
// scrape target; the pod metrics of the game servers (kube-state-metrics, cAdvisor) the game
// namespace. Every selector filters on the matching variable.
var metricSelector = regexp.MustCompile(`([a-zA-Z_:][a-zA-Z0-9_:]*)\{([^}]*)\}`)

func checkPromNamespaces(t *testing.T, where, expr string, vars map[string]string) {
	t.Helper()
	sels := metricSelector.FindAllStringSubmatch(expr, -1)
	if len(sels) == 0 {
		t.Errorf("%s: no selector filters on a namespace: %s", where, expr)
	}
	for _, m := range sels {
		if strings.HasPrefix(m[1], "kube_") || strings.HasPrefix(m[1], "container_") {
			if !strings.Contains(m[2], `namespace="$game_namespace"`) || vars["game_namespace"] == "" {
				t.Errorf("%s: game server pod metric does not filter on $game_namespace: %s", where, m[0])
			}
		} else if !strings.Contains(m[2], `namespace="$namespace"`) {
			t.Errorf("%s: Spawnpoint metric does not filter on $namespace: %s", where, m[0])
		}
	}
}

// Spawnpoint's containers (controller, api, watcher) log in the release namespace, the containers
// the controller creates (sidecar, token-claim, rcon-init, verifier, build) in the game namespace.
var gameContainers = regexp.MustCompile(`\b(sidecar|token-claim|rcon-init|verifier|build)\b`)

func checkLogNamespaces(t *testing.T, where, expr string, vars map[string]string) {
	t.Helper()
	if !strings.Contains(expr, `kubernetes.pod_namespace:"$namespace"`) &&
		!strings.Contains(expr, `kubernetes.pod_namespace:"$game_namespace"`) {
		t.Errorf("%s does not filter on $namespace or $game_namespace: %s", where, expr)
	}
	if gameContainers.MatchString(expr) &&
		(!strings.Contains(expr, `kubernetes.pod_namespace:"$game_namespace"`) || vars["game_namespace"] == "") {
		t.Errorf("%s reads game server containers without $game_namespace: %s", where, expr)
	}
}

// The dashboard files are valid JSON on their own (before Helm), so they can be imported by hand.
func TestDashboardFilesParse(t *testing.T) {
	files, _ := filepath.Glob(chartDir + "/files/dashboards/*.json")
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var v any
		if err := utilyaml.Unmarshal(data, &v); err != nil || json.Unmarshal(data, &v) != nil {
			t.Errorf("%s is not valid JSON: %v", f, err)
		}
	}
}
