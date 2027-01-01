// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package persistencemode

import (
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

// PersistenceMode is the persistence mode of the device.
// Implements "DCGM_FR_PERSISTENCE_MODE" in DCGM.
// ref. https://github.com/NVIDIA/DCGM/blob/903d745504f50153be8293f8566346f9de3b3c93/nvvs/plugin_src/software/Software.cpp#L526-L553
//
// Persistence mode keeps the GPU initialized between clients.
// ref. https://developer.nvidia.com/management-library-nvml
//
// Once all clients have closed the device file, the driver can tear down the GPU state.
// ref. https://docs.nvidia.com/deploy/driver-persistence/index.html
//
// NVIDIA Persistence Daemon provides a more robust implementation of persistence mode on Linux.
// ref. https://docs.nvidia.com/deploy/driver-persistence/index.html#usage
//
// nvidia-smi transparently uses nvidia-persistenced's per-GPU RPC interface
// when the daemon is running, and otherwise falls back to legacy persistence.
type PersistenceMode struct {
	UUID  string `json:"uuid"`
	BusID string `json:"bus_id"`
	// Enabled is the effective persistence state. It normally comes directly
	// from NVML; on daemon-managed systems where NVML reports disabled, gpud
	// verifies that nvidia-persistenced holds the GPU device open.
	Enabled bool `json:"enabled"`
	// Supported is true if the persistence mode is supported by the device.
	Supported bool `json:"supported"`
	// NVMLReportedEnabled preserves the raw nvmlDeviceGetPersistenceMode
	// result when daemon device handles determined the effective state.
	NVMLReportedEnabled *bool `json:"nvml_reported_enabled,omitempty"`
	// EffectiveStateSource is "nvidia-persistenced" when Enabled was verified
	// from the daemon's open GPU device handles rather than taken from NVML.
	EffectiveStateSource string `json:"effective_state_source,omitempty"`
	minorNumber          int
}

// GetPersistenceMode returns the persistence mode for a device.
func GetPersistenceMode(uuid string, dev device.Device) (PersistenceMode, error) {
	mode := PersistenceMode{
		UUID:      uuid,
		BusID:     dev.PCIBusID(),
		Supported: true,
	}
	minorNumber, ret := dev.GetMinorNumber()
	switch ret {
	case nvml.SUCCESS:
		mode.minorNumber = minorNumber
	case nvml.ERROR_GPU_IS_LOST:
		return mode, nvmlerrors.ErrGPULost
	case nvml.ERROR_RESET_REQUIRED:
		return mode, nvmlerrors.ErrGPURequiresReset
	default:
		mode.minorNumber = -1
	}

	// ref. https://docs.nvidia.com/deploy/nvml-api/latest/api/group__nvmlDeviceQueries.html
	pm, ret := dev.GetPersistenceMode()
	if nvmlerrors.IsNotSupportError(ret) {
		mode.Supported = false
		return mode, nil
	}
	if nvmlerrors.IsGPULostError(ret) {
		return mode, nvmlerrors.ErrGPULost
	}
	if nvmlerrors.IsGPURequiresReset(ret) {
		return mode, nvmlerrors.ErrGPURequiresReset
	}
	// not a "not supported" error, not a success return, thus return an error here
	if ret != nvml.SUCCESS {
		return mode, fmt.Errorf("failed to get device persistence mode: %v", nvml.ErrorString(ret))
	}
	switch pm {
	case nvml.FEATURE_ENABLED:
		mode.Enabled = true
	case nvml.FEATURE_DISABLED:
		// Only an explicit disabled value is eligible for the daemon check.
	default:
		return mode, fmt.Errorf("unexpected NVML persistence mode: %d", pm)
	}

	return mode, nil
}
