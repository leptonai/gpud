// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"github.com/prometheus/client_golang/prometheus"

	pkgmetrics "github.com/leptonai/gpud/pkg/metrics"
)

// SubSystem is the Prometheus subsystem name for XID metrics.
const SubSystem = "accelerator_nvidia_xid"

var (
	componentLabel = prometheus.Labels{
		pkgmetrics.MetricComponentLabelKey: Name,
	}

	metricXIDErrs = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "",
			Subsystem: SubSystem,
			Name:      "errors_total",
			Help:      "tracks the error counts per GPU UUID and XID code",
		},
		[]string{pkgmetrics.MetricComponentLabelKey,
			"uuid", // label is GPU ID
			"xid",  // label is XID error code
		},
	).MustCurryWith(componentLabel)
)

func init() {
	pkgmetrics.MustRegister(
		metricXIDErrs,
	)
}
