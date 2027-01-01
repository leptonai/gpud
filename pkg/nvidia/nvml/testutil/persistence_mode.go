// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"

	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

// CreatePersistenceModeDevice creates a new mock device for persistence mode testing
func CreatePersistenceModeDevice(
	uuid string,
	persistenceMode nvml.EnableState,
	persistenceModeRet nvml.Return,
) device.Device {
	mockDevice := &mock.Device{
		GetPersistenceModeFunc: func() (nvml.EnableState, nvml.Return) {
			return persistenceMode, persistenceModeRet
		},
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}

	return NewMockDevice(mockDevice, "test-arch", "test-brand", "test-cuda", "test-pci")
}
