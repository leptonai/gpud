// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvlink

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"

	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/testutil"
)

func TestLegacyNVLinkRangeAndErrorTolerance(t *testing.T) {
	mockey.PatchConvey("legacy families retain 18 links and tolerant counters", t, func() {
		called := 0
		mockey.Mock(nvml.DeviceGetNvLinkState).To(func(_ nvml.Device, link int) (nvml.EnableState, nvml.Return) {
			called++
			require.Less(t, link, 18)
			if link == 2 {
				return nvml.FEATURE_DISABLED, nvml.ERROR_INVALID_ARGUMENT
			}
			if link == 1 {
				return nvml.FEATURE_DISABLED, nvml.ERROR_UNKNOWN
			}
			return nvml.FEATURE_ENABLED, nvml.SUCCESS
		}).Build()
		mockey.Mock(nvml.DeviceGetNvLinkErrorCounter).Return(uint64(0), nvml.ERROR_UNKNOWN).Build()
		dev := testutil.NewMockDevice(&mock.Device{}, "hopper", "NVIDIA", "9.0", "")
		result, err := GetNVLink("GPU-h100", dev)
		require.NoError(t, err)
		require.Equal(t, 18, called)
		require.Len(t, result.States, 16)
		require.Equal(t, 17, result.States[len(result.States)-1].Link)
	})
}

func TestLegacyNVLinkStateResetRequired(t *testing.T) {
	mockey.PatchConvey("reset-required state retains earlier link telemetry", t, func() {
		var queried []int
		mockey.Mock(nvml.DeviceGetNvLinkState).To(func(_ nvml.Device, link int) (nvml.EnableState, nvml.Return) {
			queried = append(queried, link)
			if link == 0 {
				return nvml.FEATURE_ENABLED, nvml.SUCCESS
			}
			return nvml.FEATURE_DISABLED, nvml.ERROR_RESET_REQUIRED
		}).Build()
		mockey.Mock(nvml.DeviceGetNvLinkErrorCounter).Return(uint64(7), nvml.SUCCESS).Build()
		dev := testutil.NewMockDevice(&mock.Device{}, "hopper", "NVIDIA", "9.0", "0000:01:00.0")

		result, err := GetNVLink("GPU-h100", dev)
		require.ErrorIs(t, err, nvmlerrors.ErrGPURequiresReset)
		require.Equal(t, "GPU-h100", result.UUID)
		require.Equal(t, "0000:01:00.0", result.BusID)
		require.True(t, result.Supported)
		require.Equal(t, NVLinkStates{{
			Link: 0, FeatureEnabled: true, ReplayErrors: 7, RecoveryErrors: 7, CRCErrors: 7,
			Errors: map[string]string{"throughput_raw_tx_bytes": "not_collected", "throughput_raw_rx_bytes": "not_collected"},
		}}, result.States)
		require.Equal(t, []int{0, 1}, queried)
	})
}
