// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package command

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/cmd/gpud/common"
	"github.com/leptonai/gpud/components"
	clockspeed "github.com/leptonai/gpud/components/accelerator/nvidia/clock-speed"
	"github.com/leptonai/gpud/components/accelerator/nvidia/sxid"
	"github.com/leptonai/gpud/components/accelerator/nvidia/xid"
	"github.com/leptonai/gpud/components/all"
	"github.com/leptonai/gpud/pkg/firmware"
	machineinfo "github.com/leptonai/gpud/pkg/machine-info"
	"github.com/leptonai/gpud/pkg/nvidia/nvml"
)

func TestScanPassesCollectorChoiceToComponents(t *testing.T) {
	for _, tc := range []struct {
		flag string
		want bool
	}{{}, {"--experimental-health-validation", true}, {"--experimental-health-validation=false", false}} {
		t.Run(tc.flag, func(t *testing.T) {
			mockey.PatchConvey("run the scan CLI through component construction", t, func() {
				mockey.Mock(common.ApplyOSBlockedProcessThresholds).Return(nil).Build()
				mockey.Mock(xid.SetLookbackPeriod).Return().Build()
				mockey.Mock(sxid.SetLookbackPeriod).Return().Build()
				mockey.Mock(nvml.New).Return(nvml.NewNoOp(), nil).Build()
				mockey.Mock(firmware.RefreshWithin).Return(true).Build()
				mockey.Mock(machineinfo.GetMachineInfo).Return(&apiv1.MachineInfo{}, nil).Build()
				mockey.Mock(machineinfo.GetProviderWithContext).Return(nil).Build()
				mockey.Mock(all.All).Return([]all.Component{{InitFunc: func(instance *components.GPUdInstance) (components.Component, error) {
					require.Equal(t, tc.want, instance.ExperimentalHealthValidation)
					require.Equal(t, []string{"mlx5_0", "mlx5_2"}, instance.NVIDIAToolOverwrites.ExcludedInfinibandDevices)
					return clockspeed.New(instance)
				}}}).Build()
				args := []string{"gpud", "scan", "--output-format=json", "--infiniband-exclude-devices=mlx5_0, , mlx5_2"}
				if tc.flag != "" {
					args = append(args, tc.flag)
				}
				var stdout bytes.Buffer
				app := App()
				app.Writer = &stdout
				require.NoError(t, app.Run(args))
				var report struct{ Components []json.RawMessage }
				require.NoError(t, json.Unmarshal(stdout.Bytes(), &report))
				require.NotNil(t, report.Components)
			})
		})
	}
}
