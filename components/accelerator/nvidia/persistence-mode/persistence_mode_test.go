// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package persistencemode

import (
	"errors"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/testutil"
)

type minorNumberErrorDevice struct {
	device.Device
	ret nvml.Return
}

func (d minorNumberErrorDevice) GetMinorNumber() (int, nvml.Return) {
	return 0, d.ret
}

func TestGetPersistenceModeMinorNumberError(t *testing.T) {
	dev := minorNumberErrorDevice{Device: testutil.CreatePersistenceModeDevice("test-uuid", nvml.FEATURE_ENABLED, nvml.SUCCESS), ret: nvml.ERROR_UNKNOWN}
	mode, err := GetPersistenceMode("test-uuid", dev)
	require.NoError(t, err)
	assert.Equal(t, PersistenceMode{
		UUID:        "test-uuid",
		BusID:       "test-pci",
		Enabled:     true,
		Supported:   true,
		minorNumber: -1,
	}, mode)
}

func TestGetPersistenceModeMinorNumberDeviceFault(t *testing.T) {
	for ret, want := range map[nvml.Return]error{
		nvml.ERROR_GPU_IS_LOST:    nvmlerrors.ErrGPULost,
		nvml.ERROR_RESET_REQUIRED: nvmlerrors.ErrGPURequiresReset,
	} {
		dev := minorNumberErrorDevice{Device: testutil.CreatePersistenceModeDevice("test-uuid", nvml.FEATURE_DISABLED, nvml.SUCCESS), ret: ret}
		_, err := GetPersistenceMode("test-uuid", dev)
		require.ErrorIs(t, err, want)
	}
}

func TestGetPersistenceMode(t *testing.T) {
	testCases := []struct {
		name                    string
		persistenceMode         nvml.EnableState
		persistenceModeRet      nvml.Return
		expectedPersistenceMode PersistenceMode
		expectError             bool
		expectedErrorContains   string
	}{
		{
			name:               "persistence mode enabled",
			persistenceMode:    nvml.FEATURE_ENABLED,
			persistenceModeRet: nvml.SUCCESS,
			expectedPersistenceMode: PersistenceMode{
				UUID:      "test-uuid",
				BusID:     "test-pci",
				Enabled:   true,
				Supported: true,
			},
			expectError: false,
		},
		{
			name:               "persistence mode disabled",
			persistenceMode:    nvml.FEATURE_DISABLED,
			persistenceModeRet: nvml.SUCCESS,
			expectedPersistenceMode: PersistenceMode{
				UUID:      "test-uuid",
				BusID:     "test-pci",
				Enabled:   false,
				Supported: true,
			},
			expectError: false,
		},
		{
			name:               "not supported",
			persistenceMode:    nvml.FEATURE_DISABLED,
			persistenceModeRet: nvml.ERROR_NOT_SUPPORTED,
			expectedPersistenceMode: PersistenceMode{
				UUID:      "test-uuid",
				BusID:     "test-pci",
				Enabled:   false,
				Supported: false,
			},
			expectError: false,
		},
		{
			name:                  "unrecognized enable state",
			persistenceMode:       nvml.EnableState(2),
			persistenceModeRet:    nvml.SUCCESS,
			expectError:           true,
			expectedErrorContains: "unexpected NVML persistence mode",
		},
		{
			name:                  "error case",
			persistenceMode:       nvml.FEATURE_DISABLED,
			persistenceModeRet:    nvml.ERROR_UNKNOWN,
			expectError:           true,
			expectedErrorContains: "failed to get device persistence mode",
		},
		{
			name:                  "GPU lost error",
			persistenceMode:       nvml.FEATURE_DISABLED,
			persistenceModeRet:    nvml.ERROR_GPU_IS_LOST,
			expectError:           true,
			expectedErrorContains: "GPU lost",
		},
		{
			name:                  "GPU requires reset",
			persistenceMode:       nvml.FEATURE_DISABLED,
			persistenceModeRet:    nvml.ERROR_RESET_REQUIRED,
			expectError:           true,
			expectedErrorContains: "GPU requires reset",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockDevice := testutil.CreatePersistenceModeDevice(
				"test-uuid",
				tc.persistenceMode,
				tc.persistenceModeRet,
			)

			persistenceMode, err := GetPersistenceMode("test-uuid", mockDevice)

			if tc.expectError {
				assert.Error(t, err)
				if tc.expectedErrorContains != "" {
					assert.Contains(t, err.Error(), tc.expectedErrorContains)
				}
				if tc.persistenceModeRet == nvml.ERROR_GPU_IS_LOST {
					assert.True(t, errors.Is(err, nvmlerrors.ErrGPULost), "Expected GPU lost error")
				}
				if tc.persistenceModeRet == nvml.ERROR_RESET_REQUIRED {
					assert.True(t, errors.Is(err, nvmlerrors.ErrGPURequiresReset), "Expected GPU requires reset error")
				}
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expectedPersistenceMode, persistenceMode)
			}
		})
	}
}
