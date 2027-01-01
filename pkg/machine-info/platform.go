// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package machineinfo

import (
	"encoding/hex"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

func getGPUPlatformInfo(dev device.Device, driverMajor int) *apiv1.GPUPlatformInfo {
	// nvmlDeviceGetModuleId shipped in R535, independently of platform info in R565.
	if driverMajor < 535 {
		return nil
	}
	result := &apiv1.GPUPlatformInfo{Errors: make(map[string]string)}
	if driverMajor >= minDriverMajorForNVMLPlatformInfo {
		platform, ret := dev.GetPlatformInfo()
		if ret == nvml.SUCCESS {
			// NVIDIA renamed the v1 rack GUID to chassis serial in v2.
			// Only promote a printable identifier to the machine's text serial.
			raw := strings.TrimRight(string(platform.ChassisSerialNumber[:]), "\x00")
			if strings.IndexFunc(raw, func(r rune) bool { return r < 0x20 || r > 0x7e }) >= 0 {
				result.ChassisSerialHex = hex.EncodeToString(platform.ChassisSerialNumber[:])
			} else {
				result.ChassisSerial = raw
			}
			result.IBGUID = hex.EncodeToString(platform.IbGuid[:])
			result.Version = platform.Version
			result.SlotNumber = &platform.SlotNumber
			result.TrayIndex = &platform.TrayIndex
			result.HostID = &platform.HostId
			result.PeerType = &platform.PeerType
			result.ModuleID = &platform.ModuleId
		} else {
			result.Errors["platform"] = nvml.ErrorString(ret)
		}
	}
	module, ret := dev.GetModuleId()
	if ret == nvml.SUCCESS {
		value := uint32(module)
		result.DeviceModuleID = &value
	} else {
		result.Errors["deviceModuleId"] = nvml.ErrorString(ret)
	}
	return result
}
