// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package power

import (
	"fmt"
	"strconv"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

// Power reports NVIDIA GPU power readings and support flags.
type Power struct {
	// Represents the GPU UUID.
	UUID string `json:"uuid"`

	// BusID is the GPU bus ID from the nvml API.
	//  e.g., "0000:0f:00.0"
	BusID string `json:"bus_id"`

	UsageMilliWatts           uint32 `json:"usage_milli_watts"`
	EnforcedLimitMilliWatts   uint32 `json:"enforced_limit_milli_watts"`
	ManagementLimitMilliWatts uint32 `json:"management_limit_milli_watts"`

	UsedPercent string `json:"used_percent"`

	GetPowerUsageSupported           bool `json:"get_power_usage_supported"`
	GetPowerLimitSupported           bool `json:"get_power_limit_supported"`
	GetPowerManagementLimitSupported bool `json:"get_power_management_limit_supported"`
}

// GetUsedPercent parses the cached percentage of used power.
func (power Power) GetUsedPercent() (float64, error) {
	return strconv.ParseFloat(power.UsedPercent, 64)
}

// GetPower queries power usage and power limits for a device.
func GetPower(uuid string, dev device.Device) (Power, error) {
	power := Power{
		UUID:  uuid,
		BusID: dev.PCIBusID(),
	}

	// ref. https://docs.nvidia.com/deploy/nvml-api/group__nvmlDeviceQueries.html#group__nvmlDeviceQueries_1g7ef7dff0ff14238d08a19ad7fb23fc87
	powerUsage, ret := dev.GetPowerUsage()
	switch {
	case nvmlerrors.IsNotSupportError(ret):
		power.GetPowerUsageSupported = false
	case ret != nvml.SUCCESS: // not a "not supported" error, not a success return, thus return an error here
		if nvmlerrors.IsGPULostError(ret) {
			return power, nvmlerrors.ErrGPULost
		}
		if nvmlerrors.IsGPURequiresReset(ret) {
			return power, nvmlerrors.ErrGPURequiresReset
		}
		return power, fmt.Errorf("failed to get device power usage: %v", nvml.ErrorString(ret))
	default:
		power.GetPowerUsageSupported = true
	}
	power.UsageMilliWatts = powerUsage

	// ref. https://docs.nvidia.com/deploy/nvml-api/group__nvmlDeviceQueries.html#group__nvmlDeviceQueries_1g263b5bf552d5ec7fcd29a088264d10ad
	enforcedPowerLimit, ret := dev.GetEnforcedPowerLimit()
	switch {
	case nvmlerrors.IsNotSupportError(ret):
		power.GetPowerLimitSupported = false
	case ret != nvml.SUCCESS: // not a "not supported" error, not a success return, thus return an error here
		if nvmlerrors.IsGPULostError(ret) {
			return power, nvmlerrors.ErrGPULost
		}
		if nvmlerrors.IsGPURequiresReset(ret) {
			return power, nvmlerrors.ErrGPURequiresReset
		}
		return power, fmt.Errorf("failed to get device power limit: %v", nvml.ErrorString(ret))
	default:
		power.GetPowerLimitSupported = true
	}
	power.EnforcedLimitMilliWatts = enforcedPowerLimit

	// ref. https://docs.nvidia.com/deploy/nvml-api/group__nvmlDeviceQueries.html#group__nvmlDeviceQueries_1gf754f109beca3a4a8c8c1cd650d7d66c
	managementPowerLimit, ret := dev.GetPowerManagementLimit()
	switch {
	case nvmlerrors.IsNotSupportError(ret):
		power.GetPowerManagementLimitSupported = false
	case ret != nvml.SUCCESS: // not a "not supported" error, not a success return, thus return an error here
		if nvmlerrors.IsGPULostError(ret) {
			return power, nvmlerrors.ErrGPULost
		}
		if nvmlerrors.IsGPURequiresReset(ret) {
			return power, nvmlerrors.ErrGPURequiresReset
		}
		return power, fmt.Errorf("failed to get device power management limit: %v", nvml.ErrorString(ret))
	default:
		power.GetPowerManagementLimitSupported = true
	}
	power.ManagementLimitMilliWatts = managementPowerLimit

	total := enforcedPowerLimit
	if total == 0 {
		total = managementPowerLimit
	}
	if total > 0 {
		power.UsedPercent = fmt.Sprintf("%.2f", float64(power.UsageMilliWatts)/float64(total)*100)
	} else {
		power.UsedPercent = "0.0"
	}

	return power, nil
}
