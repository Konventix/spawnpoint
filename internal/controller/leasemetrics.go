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
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
)

// allocationDuration is spawnpoint_allocation_duration_seconds (spec §13): time from creating a
// lease until it is Ready.
var allocationDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "spawnpoint_allocation_duration_seconds",
	Help:    "Time from creating a ServerLease until it is Ready.",
	Buckets: []float64{1, 2, 5, 10, 20, 30, 60, 120, 300, 600},
}, []string{metricLabelTemplate})

func init() {
	metrics.Registry.MustRegister(allocationDuration)
}

var leasesDesc = prometheus.NewDesc("spawnpoint_leases",
	"Number of ServerLeases by phase and template.", []string{metricLabelPhase, metricLabelTemplate}, nil)

// leasePhases are reported for every template that has a lease, zero if none is in that phase.
var leasePhases = []spawnpointv1alpha1.LeasePhase{
	spawnpointv1alpha1.LeasePhasePending, spawnpointv1alpha1.LeasePhaseAllocating, spawnpointv1alpha1.LeasePhaseReady,
	spawnpointv1alpha1.LeasePhaseReleased, spawnpointv1alpha1.LeasePhaseExpired, spawnpointv1alpha1.LeasePhaseFailed,
}

// leaseCollector reports spawnpoint_leases{phase,template} (spec §13). It counts the leases from the
// cache on every scrape, so it keeps no state of its own.
type leaseCollector struct {
	reader    client.Reader
	namespace string
}

// NewLeaseCollector returns the collector of spawnpoint_leases over the leases in namespace.
func NewLeaseCollector(reader client.Reader, namespace string) prometheus.Collector {
	return &leaseCollector{reader: reader, namespace: namespace}
}

// RegisterLeaseMetrics registers spawnpoint_leases with the controller-runtime metrics registry.
func RegisterLeaseMetrics(reader client.Reader, namespace string) error {
	return metrics.Registry.Register(NewLeaseCollector(reader, namespace))
}

func (c *leaseCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- leasesDesc
}

func (c *leaseCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	leases := &spawnpointv1alpha1.ServerLeaseList{}
	if err := c.reader.List(ctx, leases, client.InNamespace(c.namespace)); err != nil {
		ch <- prometheus.NewInvalidMetric(leasesDesc, err)
		return
	}
	counts := map[string]map[spawnpointv1alpha1.LeasePhase]int{}
	for _, l := range leases.Items {
		phase := l.Status.Phase
		if phase == "" {
			phase = spawnpointv1alpha1.LeasePhasePending
		}
		if counts[l.Spec.TemplateRef] == nil {
			counts[l.Spec.TemplateRef] = map[spawnpointv1alpha1.LeasePhase]int{}
		}
		counts[l.Spec.TemplateRef][phase]++
	}
	for tpl, byPhase := range counts {
		for _, phase := range leasePhases {
			ch <- prometheus.MustNewConstMetric(leasesDesc, prometheus.GaugeValue, float64(byPhase[phase]), string(phase), tpl)
		}
	}
}
