// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvlink

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/pkg/nvidia/nvml/testutil"
)

func TestGetPeerNVLinkP2PStatus(t *testing.T) {
	tests := []struct {
		name    string
		status  nvml.GpuP2PStatus
		ret     nvml.Return
		want    string
		wantErr bool
	}{
		{name: "ok", status: nvml.P2P_STATUS_OK, ret: nvml.SUCCESS, want: "OK"},
		{name: "chipset unsupported", status: nvml.P2P_STATUS_CHIPSET_NOT_SUPPORTED, ret: nvml.SUCCESS, want: "CNS"},
		{name: "gpu unsupported", status: nvml.P2P_STATUS_GPU_NOT_SUPPORTED, ret: nvml.SUCCESS, want: "GNS"},
		{name: "topology unsupported", status: nvml.P2P_STATUS_IOH_TOPOLOGY_NOT_SUPPORTED, ret: nvml.SUCCESS, want: "TNS"},
		{name: "disabled by registry", status: nvml.P2P_STATUS_DISABLED_BY_REGKEY, ret: nvml.SUCCESS, want: "DR"},
		{name: "unsupported", status: nvml.P2P_STATUS_NOT_SUPPORTED, ret: nvml.SUCCESS, want: "NS"},
		{name: "unknown", status: nvml.P2P_STATUS_UNKNOWN, ret: nvml.SUCCESS, want: "U"},
		{name: "query failure", status: nvml.P2P_STATUS_OK, ret: nvml.ERROR_NOT_SUPPORTED, want: "", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			peer := &testutil.MockDevice{Device: &mock.Device{}}
			calls := 0
			dev := &testutil.MockDevice{Device: &mock.Device{
				GetP2PStatusFunc: func(gotPeer nvml.Device, index nvml.GpuP2PCapsIndex) (nvml.GpuP2PStatus, nvml.Return) {
					calls++
					assert.Same(t, peer, gotPeer)
					assert.Equal(t, nvml.P2P_CAPS_INDEX_NVLINK, index)
					return tt.status, tt.ret
				},
			}}

			got, err := getPeerNVLinkP2PStatus(dev, peer)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, 1, calls)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "failed to get nvlink p2p status:")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
