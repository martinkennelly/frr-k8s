// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	Namespace = "frrk8s"
	Subsystem = "k8s_client"

	updates = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: Subsystem,
		Name:      "updates_total",
		Help:      "Number of k8s object updates that have been processed.",
	})

	updateErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: Subsystem,
		Name:      "update_errors_total",
		Help:      "Number of k8s object updates that failed for some reason.",
	})

	configLoaded = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: Namespace,
		Subsystem: Subsystem,
		Name:      "config_loaded_bool",
		Help:      "1 if the MetalLB configuration was successfully loaded at least once.",
	})

	configStale = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: Namespace,
		Subsystem: Subsystem,
		Name:      "config_stale_bool",
		Help:      "1 if running on a stale configuration, because the latest config failed to load.",
	})

	frrConfigCacheObjects = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: Namespace,
		Subsystem: Subsystem,
		Name:      "frrconfiguration_cache_objects",
		Help:      "Number of FRRConfigurations observed per cache source during the last reconcile.",
	}, []string{"source"})

	frrConfigInitialListObjects = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: Namespace,
		Subsystem: Subsystem,
		Name:      "frrconfiguration_initial_list_objects",
		Help:      "Number of FRRConfigurations returned by the first list per cache source.",
	}, []string{"source"})

	frrConfigInitialListBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: Namespace,
		Subsystem: Subsystem,
		Name:      "frrconfiguration_initial_list_bytes",
		Help:      "Serialized bytes returned by the first list per cache source.",
	}, []string{"source"})

	frrConfigWatchEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: Subsystem,
		Name:      "frrconfiguration_watch_events_total",
		Help:      "Number of FRRConfiguration watch events per cache source and event type.",
	}, []string{"source", "event"})

	frrConfigReconcileDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: Namespace,
		Subsystem: Subsystem,
		Name:      "frrconfiguration_reconcile_duration_seconds",
		Help:      "Duration of FRRConfiguration reconciles.",
		Buckets:   []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120},
	})

	frrConfigLabelContractViolations = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: Namespace,
		Subsystem: Subsystem,
		Name:      "frrconfiguration_label_contract_violations_total",
		Help:      "Number of FRRConfigurations rejected by the OVN per-node label authority contract.",
	})
)

func init() {
	// Register custom metrics with the global prometheus registry
	metrics.Registry.MustRegister(updates, updateErrors, configLoaded, configStale,
		frrConfigCacheObjects, frrConfigInitialListObjects, frrConfigInitialListBytes,
		frrConfigWatchEvents, frrConfigReconcileDuration, frrConfigLabelContractViolations)
}
