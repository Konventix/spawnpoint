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

var steamAccountsDesc = prometheus.NewDesc("spawnpoint_steam_accounts",
	"Number of SteamServerAccounts by phase (Pending: no Steam account yet).", []string{metricLabelPhase}, nil)

// steamAccountPhases are always reported, zero if no account is in that phase.
var steamAccountPhases = []string{
	"Pending", string(spawnpointv1alpha1.SteamAccountPhaseFree), string(spawnpointv1alpha1.SteamAccountPhaseAssigned),
	string(spawnpointv1alpha1.SteamAccountPhaseExpired), string(spawnpointv1alpha1.SteamAccountPhaseFailed),
}

// steamAccountCollector reports spawnpoint_steam_accounts{phase} (spec §13), counted from the
// cache on every scrape.
type steamAccountCollector struct {
	reader    client.Reader
	namespace string
}

// NewSteamAccountCollector returns the collector of spawnpoint_steam_accounts over namespace.
func NewSteamAccountCollector(reader client.Reader, namespace string) prometheus.Collector {
	return &steamAccountCollector{reader: reader, namespace: namespace}
}

// RegisterSteamAccountMetrics registers spawnpoint_steam_accounts with the controller-runtime
// metrics registry.
func RegisterSteamAccountMetrics(reader client.Reader, namespace string) error {
	return metrics.Registry.Register(NewSteamAccountCollector(reader, namespace))
}

func (c *steamAccountCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- steamAccountsDesc
}

func (c *steamAccountCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	accounts := &spawnpointv1alpha1.SteamServerAccountList{}
	if err := c.reader.List(ctx, accounts, client.InNamespace(c.namespace)); err != nil {
		ch <- prometheus.NewInvalidMetric(steamAccountsDesc, err)
		return
	}
	counts := map[string]int{}
	for _, a := range accounts.Items {
		phase := string(a.Status.Phase)
		if phase == "" {
			phase = "Pending"
		}
		counts[phase]++
	}
	for _, phase := range steamAccountPhases {
		ch <- prometheus.MustNewConstMetric(steamAccountsDesc, prometheus.GaugeValue, float64(counts[phase]), phase)
	}
}
