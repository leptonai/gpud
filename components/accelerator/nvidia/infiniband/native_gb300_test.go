// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	infinibandclass "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/class"
	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

type nativeGB300Instance struct{ mockNVMLInstance }

func (*nativeGB300Instance) Devices() map[string]device.Device {
	return map[string]device.Device{"GPU-a": nil}
}

func TestGB300DefaultThroughNativeSysfsCollector(t *testing.T) {
	root := copyTestClassDir(t, testClassDir)
	keep := map[string]bool{"mlx5_0": true, "mlx5_1": true, "mlx5_8": true, "mlx5_9": true}
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	for _, entry := range entries {
		if !keep[entry.Name()] {
			require.NoError(t, os.RemoveAll(filepath.Join(root, entry.Name())))
		}
	}
	for name := range keep {
		updatePortState(t, root, name, 1, "Active")
		updatePortPhysState(t, root, name, 1, "LinkUp")
		updatePortRate(t, root, name, 1, "800 Gb/sec (4X XDR)")
	}
	enabled := true
	profile := types.ExpectedPortStates{Enabled: &enabled}
	c := &component{
		ctx:               context.Background(),
		nvmlInstance:      &nativeGB300Instance{mockNVMLInstance{exists: true, productName: "NVIDIA GB300"}},
		getTimeNowFunc:    time.Now,
		getThresholdsFunc: func() types.ExpectedPortStates { return profile },
		ignoreFiles:       make(map[string]struct{}),
		getClassDevicesFunc: func(ignore map[string]struct{}) (infinibandclass.Devices, error) {
			return infinibandclass.LoadDevices(root, infinibandclass.WithIgnoreFiles(ignore))
		},
	}
	state := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeHealthy, state.Health)
	require.True(t, *state.Evaluated)
	for _, logicalState := range []string{"Init", "Armed"} {
		updatePortState(t, root, "mlx5_0", 1, logicalState)
		state = c.Check().HealthStates()[0]
		require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
		require.Contains(t, state.Reason, "only 3 port(s)")
	}
	updatePortState(t, root, "mlx5_0", 1, "Active")
	updatePortRate(t, root, "mlx5_0", 1, "400 Gb/sec (4X NDR)")
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Contains(t, state.Reason, "expect >=4 port(s)")
	require.True(t, *state.Evaluated)
	profile.AtLeastPorts, profile.AtLeastRate = 4, 400
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeHealthy, state.Health)
	for name := range keep {
		require.NoError(t, os.WriteFile(filepath.Join(root, name, "ports", "1", "link_layer"), []byte("Ethernet"), 0600))
	}
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Contains(t, state.Reason, "only 0 port(s)")
	require.True(t, *state.Evaluated)
	profile.Enabled = nil
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	c.nvmlInstance = &nativeGB300Instance{mockNVMLInstance{exists: true, productName: "NVIDIA GB200"}}
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	for name := range keep {
		require.NoError(t, os.WriteFile(filepath.Join(root, name, "ports", "1", "link_layer"), []byte("InfiniBand"), 0600))
	}
	updatePortState(t, root, "mlx5_0", 1, "Init")
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Contains(t, state.Reason, "only 3 port(s)")
	enabled = false
	profile.Enabled = &enabled
	state = c.Check().HealthStates()[0]
	require.False(t, *state.Evaluated)
	require.Equal(t, apiv1.NotEvaluatedPortStates, state.NotEvaluatedReason)
}
