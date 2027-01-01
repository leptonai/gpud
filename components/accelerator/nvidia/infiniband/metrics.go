// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"strconv"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	pkgmetrics "github.com/leptonai/gpud/pkg/metrics"
)

// SubSystem is the Prometheus subsystem name for NVIDIA InfiniBand metrics.
const SubSystem = "accelerator_nvidia_infiniband"

var (
	componentLabel = prometheus.Labels{
		pkgmetrics.MetricComponentLabelKey: Name,
	}

	metricIbLinkedDowned = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "",
			Subsystem: SubSystem,
			Name:      "link_downed",
			Help:      "tracks counters/link_downed - Number of times the link has gone down due to error thresholds being exceeded",
		},
		[]string{pkgmetrics.MetricComponentLabelKey, "device_port"}, // label is device name + "_" + port name (e.g., "mlx5_0_1")
	).MustCurryWith(componentLabel)

	// Device and port identify the sysfs path that supplied each observation.
	portStateDesc = prometheus.NewDesc(SubSystem+"_port_state",
		"Logical InfiniBand port state reported by the kernel (4 = ACTIVE).",
		[]string{"device", "port"}, componentLabel)
	localAckTimeoutsDesc = prometheus.NewDesc(SubSystem+"_local_ack_timeouts_total",
		"Number of recoverable sender ACK timer expirations reported by the RDMA function at this sysfs port.",
		[]string{"device", "port"}, componentLabel)
	retryExceededDesc = prometheus.NewDesc(SubSystem+"_req_transport_retries_exceeded_total",
		"Number of requester transport retry-exceeded errors reported at this sysfs port.",
		[]string{"device", "port"}, componentLabel)
	portMetrics portCollector
)

func init() {
	pkgmetrics.MustRegister(
		metricIbLinkedDowned,
		&portMetrics,
	)
}

// portCollector reads the running component's last completed check on scrape.
type portCollector struct {
	active atomic.Pointer[component]
}

func (*portCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- portStateDesc
	ch <- localAckTimeoutsDesc
	ch <- retryExceededDesc
}

func (m *portCollector) Collect(ch chan<- prometheus.Metric) {
	c := m.active.Load()
	if c == nil || c.ctx.Err() != nil {
		return
	}
	c.lastMu.RLock()
	result := c.lastCheckResult
	c.lastMu.RUnlock()
	if result == nil || result.err != nil {
		return
	}
	for _, device := range result.ClassDevices {
		for _, port := range device.Ports {
			if !types.IsInfiniBand(port.LinkLayer) {
				continue
			}
			number := strconv.FormatUint(uint64(port.Port), 10)
			// Export each present hardware total at scrape time. A driver reset can
			// lower the absolute value, and an unavailable counter has no series.
			ch <- prometheus.MustNewConstMetric(portStateDesc, prometheus.GaugeValue, float64(port.StateID), device.Name, number)
			if count := port.HWCounters.LocalAckTimeoutErr; count != nil {
				ch <- prometheus.MustNewConstMetric(localAckTimeoutsDesc, prometheus.CounterValue, float64(*count), device.Name, number)
			}
			if count := port.HWCounters.ReqTransportRetriesExceeded; count != nil {
				ch <- prometheus.MustNewConstMetric(retryExceededDesc, prometheus.CounterValue, float64(*count), device.Name, number)
			}
		}
	}
}

// Publish a complete inventory so a missing counter or port expires its old series.
func (c *component) publishLinkDownCounters(current map[string]uint64) {
	c.lastMu.Lock()
	defer c.lastMu.Unlock()
	for label := range c.linkDownCounters {
		if _, present := current[label]; !present {
			metricIbLinkedDowned.DeleteLabelValues(label)
		}
	}
	for label, value := range current {
		metricIbLinkedDowned.WithLabelValues(label).Set(float64(value))
	}
	c.linkDownCounters = current
}
