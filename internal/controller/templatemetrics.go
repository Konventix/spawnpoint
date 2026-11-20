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

package controller

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

// Label names of the spawnpoint_* metrics.
const (
	metricLabelTemplate = "template"
	metricLabelPhase    = "phase"
	metricLabelGame     = "game"
)

// Build IDs are reported as the metric value, not as a label, so a new Steam build adds no series.
// Steam build IDs have about eight digits, well inside the exact range of a float64.
var (
	readyServersDesc = prometheus.NewDesc("spawnpoint_ready_servers",
		"Ready game servers of a template (status.readyReplicas of its Fleet).", []string{metricLabelTemplate}, nil)
	allocatedServersDesc = prometheus.NewDesc("spawnpoint_allocated_servers",
		"Allocated game servers of a template (status.allocatedReplicas of its Fleet).", []string{metricLabelTemplate}, nil)
	bufferSizeDesc = prometheus.NewDesc("spawnpoint_template_buffer_size",
		"Ready servers a template asks for (spec.bufferSize); 0 means no idle servers by design.", []string{metricLabelTemplate}, nil)
	minReplicasDesc = prometheus.NewDesc("spawnpoint_template_min_replicas",
		"Fewest game servers a template's Fleet holds, Ready and allocated together (spec.minReplicas; 0 without one or with bufferSize 0).",
		[]string{metricLabelTemplate}, nil)
	maxServersDesc = prometheus.NewDesc("spawnpoint_template_max_servers",
		"Most game servers a template's Fleet may grow to (maxReplicas of its FleetAutoscaler: --fleet-max-replicas, at least spec.bufferSize and spec.minReplicas).",
		[]string{metricLabelTemplate}, nil)
	buildInstalledDesc = prometheus.NewDesc("spawnpoint_build_installed",
		"Steam build ID of the template's active build (status.activeBuild); 0 without an active build.",
		[]string{metricLabelTemplate, metricLabelGame, "policy"}, nil)
	buildLatestDesc = prometheus.NewDesc("spawnpoint_build_latest",
		"Highest Steam build ID of all GameBuilds of a game, whatever their phase (the newest the version watcher saw).",
		[]string{metricLabelGame}, nil)
	buildsDesc = prometheus.NewDesc("spawnpoint_builds",
		"Number of GameBuilds by game and phase.", []string{metricLabelGame, metricLabelPhase}, nil)
	// Only while the active build has the condition UpToDate (the version check ran on it): a
	// series per template and active build, so a new build replaces the series.
	buildUpToDateDesc = prometheus.NewDesc("spawnpoint_template_build_up_to_date",
		"1 if Steam accepts the reportedVersion of the template's active build, 0 if Steam requires a newer version "+
			"(condition UpToDate of the GameBuild, --steam-version-check-interval); absent while unchecked.",
		[]string{metricLabelTemplate, "build"}, nil)
)

// buildPhases are reported for every game that has a build, zero if none is in that phase.
var buildPhases = []spawnpointv1alpha1.GameBuildPhase{
	spawnpointv1alpha1.GameBuildPhasePending, spawnpointv1alpha1.GameBuildPhaseDownloading,
	spawnpointv1alpha1.GameBuildPhaseSnapshotting, spawnpointv1alpha1.GameBuildPhaseVerifying,
	spawnpointv1alpha1.GameBuildPhaseVerified, spawnpointv1alpha1.GameBuildPhaseFailed,
}

// buildDuration is spawnpoint_build_duration_seconds{phase} (spec §13): how long a GameBuild spent
// in Downloading, Snapshotting and Verifying, observed once when it leaves the phase, and Total
// from status.startedAt to Verified.
var buildDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "spawnpoint_build_duration_seconds",
	Help:    "Time a GameBuild spent in a phase (Downloading, Snapshotting, Verifying), and Total from the Job start to Verified.",
	Buckets: []float64{5, 15, 30, 60, 120, 300, 600, 900, 1200, 1800, 3600, 7200, 10800},
}, []string{metricLabelPhase})

// Phase label of buildDuration for the whole build.
const buildDurationTotal = "Total"

func init() {
	metrics.Registry.MustRegister(buildDuration)
}

// observeBuildPhase records the duration of the phase a GameBuild just left. old and cur are the
// status before and after a successful status patch; a patch that conflicts is never observed, so
// every transition counts once.
func observeBuildPhase(old, cur *spawnpointv1alpha1.GameBuildStatus, now time.Time) {
	if old.Phase == cur.Phase {
		return
	}
	var (
		phase spawnpointv1alpha1.GameBuildPhase
		start time.Time
	)
	switch {
	case cur.Phase == spawnpointv1alpha1.GameBuildPhaseSnapshotting && cur.StartedAt != nil:
		phase, start = spawnpointv1alpha1.GameBuildPhaseDownloading, cur.StartedAt.Time
	case cur.Phase == spawnpointv1alpha1.GameBuildPhaseVerifying && old.Phase == spawnpointv1alpha1.GameBuildPhaseSnapshotting:
		// Snapshotting began when the download finished.
		if c := meta.FindStatusCondition(old.Conditions, spawnpointv1alpha1.GameBuildConditionDownloaded); c != nil {
			phase, start = spawnpointv1alpha1.GameBuildPhaseSnapshotting, c.LastTransitionTime.Time
		}
	case old.Phase == spawnpointv1alpha1.GameBuildPhaseVerifying:
		// Verified stays Unknown from entering Verifying until the decision.
		if c := meta.FindStatusCondition(old.Conditions, spawnpointv1alpha1.GameBuildConditionVerified); c != nil {
			phase, start = spawnpointv1alpha1.GameBuildPhaseVerifying, c.LastTransitionTime.Time
		}
	}
	if phase != "" && !start.IsZero() {
		buildDuration.WithLabelValues(string(phase)).Observe(now.Sub(start).Seconds())
	}
	if cur.Phase == spawnpointv1alpha1.GameBuildPhaseVerified && cur.StartedAt != nil {
		buildDuration.WithLabelValues(buildDurationTotal).Observe(now.Sub(cur.StartedAt.Time).Seconds())
	}
}

// templateCollector reports the per-template server counts and active builds and the per-game
// build state (spec §13), counted from the cache on every scrape.
type templateCollector struct {
	reader    client.Reader
	namespace string
	// maxReplicas is --fleet-max-replicas (FleetConfig.MaxReplicas).
	maxReplicas int32
}

// NewTemplateCollector returns the collector of spawnpoint_ready_servers,
// spawnpoint_allocated_servers, spawnpoint_template_buffer_size, spawnpoint_template_max_servers,
// spawnpoint_build_installed, spawnpoint_build_latest, spawnpoint_builds and
// spawnpoint_template_build_up_to_date over namespace.
// maxReplicas is --fleet-max-replicas.
func NewTemplateCollector(reader client.Reader, namespace string, maxReplicas int32) prometheus.Collector {
	return &templateCollector{reader: reader, namespace: namespace, maxReplicas: maxReplicas}
}

// RegisterTemplateMetrics registers the template and build gauges with the controller-runtime
// metrics registry.
func RegisterTemplateMetrics(reader client.Reader, namespace string, maxReplicas int32) error {
	return metrics.Registry.Register(NewTemplateCollector(reader, namespace, maxReplicas))
}

func (c *templateCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{readyServersDesc, allocatedServersDesc, bufferSizeDesc, minReplicasDesc, maxServersDesc,
		buildInstalledDesc, buildLatestDesc, buildsDesc, buildUpToDateDesc} {
		ch <- d
	}
}

func (c *templateCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	builds := &spawnpointv1alpha1.GameBuildList{}
	if err := c.reader.List(ctx, builds, client.InNamespace(c.namespace)); err != nil {
		for _, d := range []*prometheus.Desc{buildInstalledDesc, buildLatestDesc, buildsDesc} {
			ch <- prometheus.NewInvalidMetric(d, err)
		}
	} else {
		latest := map[spawnpointv1alpha1.Game]float64{}
		phases := map[spawnpointv1alpha1.Game]map[spawnpointv1alpha1.GameBuildPhase]int{}
		for _, b := range builds.Items {
			game := b.Spec.Game
			if phases[game] == nil {
				phases[game] = map[spawnpointv1alpha1.GameBuildPhase]int{}
			}
			phase := b.Status.Phase
			if phase == "" {
				phase = spawnpointv1alpha1.GameBuildPhasePending
			}
			phases[game][phase]++
			if b.DeletionTimestamp.IsZero() {
				latest[game] = max(latest[game], buildIDValue(b.Spec.BuildID))
			}
		}
		for game, byPhase := range phases {
			for _, phase := range buildPhases {
				ch <- prometheus.MustNewConstMetric(buildsDesc, prometheus.GaugeValue, float64(byPhase[phase]), string(game), string(phase))
			}
			if v, ok := latest[game]; ok {
				ch <- prometheus.MustNewConstMetric(buildLatestDesc, prometheus.GaugeValue, v, string(game))
			}
		}
	}

	templates := &spawnpointv1alpha1.ServerTemplateList{}
	if err := c.reader.List(ctx, templates, client.InNamespace(c.namespace)); err != nil {
		for _, d := range []*prometheus.Desc{readyServersDesc, allocatedServersDesc, bufferSizeDesc, minReplicasDesc, maxServersDesc,
			buildInstalledDesc, buildUpToDateDesc} {
			ch <- prometheus.NewInvalidMetric(d, err)
		}
		return
	}
	buildIDs := map[string]string{}
	upToDate := map[string]metav1.ConditionStatus{}
	for _, b := range builds.Items {
		buildIDs[b.Name] = b.Spec.BuildID
		if c := meta.FindStatusCondition(b.Status.Conditions, spawnpointv1alpha1.GameBuildConditionUpToDate); c != nil {
			upToDate[b.Name] = c.Status
		}
	}
	for _, t := range templates.Items {
		ch <- prometheus.MustNewConstMetric(readyServersDesc, prometheus.GaugeValue, float64(t.Status.ReadyReplicas), t.Name)
		ch <- prometheus.MustNewConstMetric(allocatedServersDesc, prometheus.GaugeValue, float64(t.Status.AllocatedReplicas), t.Name)
		ch <- prometheus.MustNewConstMetric(bufferSizeDesc, prometheus.GaugeValue, float64(bufferSize(&t)), t.Name)
		ch <- prometheus.MustNewConstMetric(minReplicasDesc, prometheus.GaugeValue, float64(minReplicas(&t)), t.Name)
		// Same bound as the FleetAutoscaler the template controller writes (newFleetAutoscaler).
		ch <- prometheus.MustNewConstMetric(maxServersDesc, prometheus.GaugeValue,
			float64(maxServers(&t, c.maxReplicas)), t.Name)
		ch <- prometheus.MustNewConstMetric(buildInstalledDesc, prometheus.GaugeValue,
			installedBuildID(t, buildIDs), t.Name, string(t.Spec.Game), string(t.Spec.BuildPolicy))
		switch upToDate[t.Status.ActiveBuild] {
		case metav1.ConditionTrue:
			ch <- prometheus.MustNewConstMetric(buildUpToDateDesc, prometheus.GaugeValue, 1, t.Name, t.Status.ActiveBuild)
		case metav1.ConditionFalse:
			ch <- prometheus.MustNewConstMetric(buildUpToDateDesc, prometheus.GaugeValue, 0, t.Name, t.Status.ActiveBuild)
		}
	}
}

// installedBuildID is the Steam build ID of the template's active build. A deleted GameBuild stays
// active (spec §5.1); its build ID then comes from the name <game>-<buildid>.
func installedBuildID(t spawnpointv1alpha1.ServerTemplate, buildIDs map[string]string) float64 {
	name := t.Status.ActiveBuild
	if name == "" {
		return 0
	}
	if id, ok := buildIDs[name]; ok {
		return buildIDValue(id)
	}
	return buildIDValue(strings.TrimPrefix(name, string(t.Spec.Game)+"-"))
}

// buildIDValue parses a Steam build ID; anything else is 0.
func buildIDValue(id string) float64 {
	v, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return 0
	}
	return float64(v)
}
