/*
Copyright 2026 Markus Kohn.

SPDX-License-Identifier: AGPL-3.0-or-later
*/

package controller

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/konventix/spawnpoint/internal/versionwatch"
)

var watcherLastSuccessDesc = prometheus.NewDesc("spawnpoint_version_watcher_last_success_timestamp_seconds",
	"Unix time of the version watcher's last successful run (ConfigMap spawnpoint-version-watcher in the game namespace); "+
		"0 if it never ran there (versionWatcher.enabled false).", nil, nil)

// watcherCollector reports spawnpoint_version_watcher_last_success_timestamp_seconds (spec §6.4,
// §13). The watcher is a CronJob in the release namespace that may not exist at all, so the metric
// comes from the heartbeat it leaves in the game namespace, read on every scrape. The controller
// caches no ConfigMaps; reader is the API reader (one GET of one object per scrape).
type watcherCollector struct {
	reader    client.Reader
	namespace string
}

// NewVersionWatcherCollector returns the collector of
// spawnpoint_version_watcher_last_success_timestamp_seconds over namespace.
func NewVersionWatcherCollector(reader client.Reader, namespace string) prometheus.Collector {
	return &watcherCollector{reader: reader, namespace: namespace}
}

// RegisterVersionWatcherMetrics registers the watcher heartbeat gauge with the controller-runtime
// metrics registry. reader should be the manager's API reader.
func RegisterVersionWatcherMetrics(reader client.Reader, namespace string) error {
	return metrics.Registry.Register(NewVersionWatcherCollector(reader, namespace))
}

func (c *watcherCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- watcherLastSuccessDesc
}

func (c *watcherCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cm := &corev1.ConfigMap{}
	err := c.reader.Get(ctx, client.ObjectKey{Namespace: c.namespace, Name: versionwatch.HeartbeatConfigMap}, cm)
	switch {
	case apierrors.IsNotFound(err):
		ch <- prometheus.MustNewConstMetric(watcherLastSuccessDesc, prometheus.GaugeValue, 0)
	case err != nil:
		ch <- prometheus.NewInvalidMetric(watcherLastSuccessDesc, err)
	default:
		var v float64
		if hb, ok := versionwatch.HeartbeatOf(cm); ok {
			v = float64(hb.LastSuccess.Unix())
		}
		ch <- prometheus.MustNewConstMetric(watcherLastSuccessDesc, prometheus.GaugeValue, v)
	}
}
