// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package remappedrows

import (
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"

	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
)

// RemappedRows represents the row remapping data.
// The row remapping feature is used to prevent known degraded memory locations from being used.
// But may require a GPU reset to actually remap the rows.
// ref. https://docs.nvidia.com/deploy/a100-gpu-mem-error-mgmt/index.html#row-remapping
// ref. https://docs.nvidia.com/deploy/nvml-api/group__nvmlDeviceQueries.html#group__nvmlDeviceQueries_1g055e7c34f7f15b6ae9aac1dabd60870d
type RemappedRows struct {
	// Represents the GPU UUID.
	UUID string `json:"uuid"`

	// BusID is the GPU bus ID from the nvml API.
	//  e.g., "0000:0f:00.0"
	BusID string `json:"bus_id"`

	// The number of rows remapped due to correctable errors.
	RemappedDueToCorrectableErrors int `json:"remapped_due_to_correctable_errors"`

	// The number of rows remapped due to uncorrectable errors.
	RemappedDueToUncorrectableErrors int `json:"remapped_due_to_uncorrectable_errors"`

	// Indicates whether or not remappings are pending.
	// If true, GPU requires a reset to actually remap the row.
	//
	// A pending remapping won't affect future work on the GPU
	// since error-containment and dynamic page blacklisting will take care of that.
	RemappingPending bool `json:"remapping_pending"`

	// Set to true when a remapping has failed in the past.
	// A pending remapping won't affect future work on the GPU
	// since error-containment and dynamic page blacklisting will take care of that.
	RemappingFailed bool `json:"remapping_failed"`

	// Supported is true if the remapped rows are supported by the device.
	// Even for "NVIDIA GeForce RTX 4090", this "GetRemappedRows" returns no error,
	// thus "Supported" is not a reliable way to check if row remapping is supported.
	Supported bool `json:"supported"`
}

// GetRemappedRows returns the row remapping state for the given GPU.
func GetRemappedRows(uuid string, dev device.Device) (RemappedRows, error) {
	remRws := RemappedRows{
		UUID:      uuid,
		BusID:     dev.PCIBusID(),
		Supported: true,
	}

	// ref. https://docs.nvidia.com/deploy/nvml-api/group__nvmlDeviceQueries.html#group__nvmlDeviceQueries_1g055e7c34f7f15b6ae9aac1dabd60870d
	corrRows, uncRows, isPending, failureOccurred, ret := dev.GetRemappedRows()
	if nvmlerrors.IsNotSupportError(ret) {
		// even for "NVIDIA GeForce RTX 4090", this returns no error
		// thus "Supported" is not a reliable way to check if row remapping is supported
		remRws.Supported = false
		return remRws, nil
	}
	if nvmlerrors.IsGPULostError(ret) {
		return remRws, nvmlerrors.ErrGPULost
	}
	if nvmlerrors.IsGPURequiresReset(ret) {
		return remRws, nvmlerrors.ErrGPURequiresReset
	}
	if ret != nvml.SUCCESS {
		// not a "not supported" error, not a success return, thus return an error here
		return remRws, fmt.Errorf("failed to get device remapped rows: %v", nvml.ErrorString(ret))
	}

	remRws.RemappedDueToCorrectableErrors = corrRows
	remRws.RemappedDueToUncorrectableErrors = uncRows
	remRws.RemappingPending = isPending
	remRws.RemappingFailed = failureOccurred

	return remRws, nil
}

// RequiresReset reports whether a GPU needs a reset to apply pending remaps.
func (r RemappedRows) RequiresReset() bool {
	// "isPending indicates whether or not there are pending remappings. A reset will be required to actually remap the row."
	return r.RemappingPending
}

// QualifiesForRMA exposes the historical row-remapping failure flag.
// Deprecated: use RemappingFailed. NVIDIA Field Diagnostics determine RMA eligibility.
func (r RemappedRows) QualifiesForRMA() bool {
	return r.RemappingFailed
}
