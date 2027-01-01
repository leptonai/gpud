// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultRegistryGather(t *testing.T) {
	const name = "gpud_test_default_registry_gather"
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: name,
		Help: "Test the package default registry and gatherer.",
	})
	gauge.Set(42)
	MustRegister(gauge)
	registerer := DefaultRegisterer()
	t.Cleanup(func() {
		assert.True(t, registerer.Unregister(gauge))
	})

	families, err := DefaultGatherer().Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		assert.Equal(t, dto.MetricType_GAUGE, family.GetType())
		require.Len(t, family.GetMetric(), 1)
		require.NotNil(t, family.GetMetric()[0].GetGauge())
		assert.Equal(t, float64(42), family.GetMetric()[0].GetGauge().GetValue())
		return
	}
	t.Fatalf("metric family %q not found", name)
}
