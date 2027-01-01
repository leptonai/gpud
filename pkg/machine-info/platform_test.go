// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package machineinfo

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

type platformDevice struct {
	device.Device
	info      nvml.PlatformInfo
	ret       nvml.Return
	module    int
	moduleRet nvml.Return
}

func (d *platformDevice) GetPlatformInfo() (nvml.PlatformInfo, nvml.Return) { return d.info, d.ret }
func (d *platformDevice) GetModuleId() (int, nvml.Return)                   { return d.module, d.moduleRet }

func TestPlatformIndependentAPIsAndRawCoordinates(t *testing.T) {
	d := &platformDevice{info: nvml.PlatformInfo{SlotNumber: 0, TrayIndex: 7, HostId: 1, PeerType: 0, ModuleId: 255}, module: 3}
	copy(d.info.ChassisSerialNumber[:], "rack-test")
	p := getGPUPlatformInfo(d, 565)
	require.Equal(t, "rack-test", p.ChassisSerial)
	require.Equal(t, uint8(0), *p.SlotNumber)
	require.Equal(t, uint8(255), *p.ModuleID)
	require.Equal(t, uint32(3), *p.DeviceModuleID)
	d.ret = nvml.ERROR_NOT_SUPPORTED
	p = getGPUPlatformInfo(d, 580)
	require.Nil(t, p.SlotNumber)
	require.Equal(t, uint32(3), *p.DeviceModuleID)
	require.NotEmpty(t, p.Errors["platform"])
	d.ret = nvml.SUCCESS
	d.moduleRet = nvml.ERROR_GPU_IS_LOST
	p = getGPUPlatformInfo(d, 580)
	require.NotNil(t, p.TrayIndex)
	require.Nil(t, p.DeviceModuleID)
	require.NotEmpty(t, p.Errors["deviceModuleId"])
	// No unsupported call should be made with an older driver.
	require.Nil(t, getGPUPlatformInfo(nil, 530))
	d.moduleRet = nvml.SUCCESS
	p = getGPUPlatformInfo(d, 535)
	require.Equal(t, uint32(3), *p.DeviceModuleID)
	require.Nil(t, p.TrayIndex)
	require.Empty(t, p.Errors)
	d.info.ChassisSerialNumber = [16]byte{0xff, 0, 0x41}
	p = getGPUPlatformInfo(d, 580)
	require.Empty(t, p.ChassisSerial)
	require.Equal(t, "ff004100000000000000000000000000", p.ChassisSerialHex)
}

func TestSharedChassisSerial(t *testing.T) {
	gpus := []apiv1.MachineGPUInstance{{Platform: &apiv1.GPUPlatformInfo{ChassisSerial: "rack"}}, {Platform: &apiv1.GPUPlatformInfo{ChassisSerial: "rack"}}}
	require.Equal(t, "rack", sharedChassisSerial(gpus))
	gpus[1].Platform.ChassisSerial = "other"
	require.Empty(t, sharedChassisSerial(gpus))
	gpus[1].Platform = nil
	require.Empty(t, sharedChassisSerial(gpus))
}
