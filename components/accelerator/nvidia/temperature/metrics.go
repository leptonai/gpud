// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package temperature

import (
	"github.com/prometheus/client_golang/prometheus"

	pkgmetrics "github.com/leptonai/gpud/pkg/metrics"
)

// SubSystem is the Prometheus subsystem name for the NVIDIA temperature component.
const SubSystem = "accelerator_nvidia_temperature"

var (
	componentLabel = prometheus.Labels{
		pkgmetrics.MetricComponentLabelKey: Name,
	}

	metricCurrentCelsius = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "",
			Subsystem: SubSystem,
			Name:      "current_celsius",
			Help:      "tracks the current temperature in celsius",
		},
		[]string{pkgmetrics.MetricComponentLabelKey, "uuid"}, // label is GPU ID
	).MustCurryWith(componentLabel)

	metricCurrentHBMCelsius = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "",
			Subsystem: SubSystem,
			Name:      "current_hbm_celsius",
			Help:      "tracks the current HBM temperature in celsius",
		},
		[]string{pkgmetrics.MetricComponentLabelKey, "uuid"}, // label is GPU ID
	).MustCurryWith(componentLabel)

	metricThresholdSlowdownCelsius = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "",
			Subsystem: SubSystem,
			Name:      "slowdown_threshold_celsius",
			Help:      "tracks the threshold temperature in celsius for slowdown",
		},
		[]string{pkgmetrics.MetricComponentLabelKey, "uuid"}, // label is GPU ID
	).MustCurryWith(componentLabel)

	metricThresholdMemMaxCelsius = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "",
			Subsystem: SubSystem,
			Name:      "mem_max_threshold_celsius",
			Help:      "tracks the memory max threshold temperature in celsius",
		},
		[]string{pkgmetrics.MetricComponentLabelKey, "uuid"}, // label is GPU ID
	).MustCurryWith(componentLabel)

	metricSlowdownUsedPercent = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "",
			Subsystem: SubSystem,
			Name:      "slowdown_used_percent",
			Help:      "tracks the percentage of slowdown used",
		},
		[]string{pkgmetrics.MetricComponentLabelKey, "uuid"}, // label is GPU ID
	).MustCurryWith(componentLabel)

	metricMemMaxUsedPercent = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "",
			Subsystem: SubSystem,
			Name:      "mem_max_used_percent",
			Help:      "tracks the percentage of memory max temperature used",
		},
		[]string{pkgmetrics.MetricComponentLabelKey, "uuid"}, // label is GPU ID
	).MustCurryWith(componentLabel)

	metricMarginCelsius = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "",
			Subsystem: SubSystem,
			Name:      "margin_celsius",
			Help:      "tracks the thermal margin in celsius to the nearest slowdown threshold (driver-defined; could be GPU core or HBM)",
		},
		[]string{pkgmetrics.MetricComponentLabelKey, "uuid"}, // label is GPU ID
	).MustCurryWith(componentLabel)
)

func init() {
	pkgmetrics.MustRegister(
		metricCurrentCelsius,
		metricCurrentHBMCelsius,
		metricThresholdSlowdownCelsius,
		metricThresholdMemMaxCelsius,
		metricSlowdownUsedPercent,
		metricMemMaxUsedPercent,
		metricMarginCelsius,
	)
}

func setTemperatureGauge(gauge *prometheus.GaugeVec, uuid string, value float64, available bool) {
	if available {
		gauge.WithLabelValues(uuid).Set(value)
	} else {
		gauge.DeleteLabelValues(uuid)
	}
}

func clearTemperatureGauges(uuid string) {
	for _, gauge := range []*prometheus.GaugeVec{metricCurrentCelsius, metricCurrentHBMCelsius, metricThresholdSlowdownCelsius, metricThresholdMemMaxCelsius, metricMarginCelsius, metricSlowdownUsedPercent, metricMemMaxUsedPercent} {
		gauge.DeleteLabelValues(uuid)
	}
}
