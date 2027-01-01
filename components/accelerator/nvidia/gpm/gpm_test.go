// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package gpm

import (
	"errors"
	"math"
	"strconv"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"

	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/testutil"
)

func TestUint32FromInt(t *testing.T) {
	type testCase struct {
		name    string
		input   int
		want    uint32
		wantErr string
	}
	tests := []testCase{
		{name: "negative", input: -1, wantErr: "value -1 overflows uint32"},
		{name: "zero", input: 0, want: 0},
		{name: "metric count limit", input: 98, want: 98},
	}
	if strconv.IntSize == 64 {
		max := int64(math.MaxUint32)
		tests = append(tests,
			testCase{name: "maximum", input: int(max), want: math.MaxUint32},
			testCase{name: "above maximum", input: int(max + 1), wantErr: "value 4294967296 overflows uint32"},
		)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := uint32FromInt(tt.input)
			assert.Equal(t, tt.want, got)
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else if assert.Error(t, err) {
				assert.EqualError(t, err, tt.wantErr)
			}
		})
	}
}

func TestSupportedByDevice(t *testing.T) {
	testCases := []struct {
		name                  string
		gpmDeviceSupport      nvml.GpmSupport
		gpmDeviceSupportRet   nvml.Return
		expectedSupported     bool
		expectError           bool
		expectedErrorContains string
	}{
		{
			name: "supported",
			gpmDeviceSupport: nvml.GpmSupport{
				IsSupportedDevice: 1,
			},
			gpmDeviceSupportRet: nvml.SUCCESS,
			expectedSupported:   true,
			expectError:         false,
		},
		{
			name: "not supported",
			gpmDeviceSupport: nvml.GpmSupport{
				IsSupportedDevice: 0,
			},
			gpmDeviceSupportRet: nvml.SUCCESS,
			expectedSupported:   false,
			expectError:         false,
		},
		{
			name:                "not supported - API error",
			gpmDeviceSupport:    nvml.GpmSupport{},
			gpmDeviceSupportRet: nvml.ERROR_NOT_SUPPORTED,
			expectedSupported:   false,
			expectError:         false,
		},
		{
			name:                  "not supported - version mismatch",
			gpmDeviceSupport:      nvml.GpmSupport{},
			gpmDeviceSupportRet:   nvml.ERROR_INVALID_ARGUMENT,
			expectedSupported:     false,
			expectError:           true,
			expectedErrorContains: "could not query GPM support: ERROR_INVALID_ARGUMENT",
		},
		{
			name:                  "error case",
			gpmDeviceSupport:      nvml.GpmSupport{},
			gpmDeviceSupportRet:   nvml.ERROR_UNKNOWN,
			expectError:           true,
			expectedErrorContains: "could not query GPM support",
		},
		{
			name:                  "GPU lost error",
			gpmDeviceSupport:      nvml.GpmSupport{},
			gpmDeviceSupportRet:   nvml.ERROR_GPU_IS_LOST,
			expectError:           true,
			expectedErrorContains: "GPU lost",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockDevice := testutil.CreateGPMSupportedDevice(
				"test-uuid",
				tc.gpmDeviceSupport,
				tc.gpmDeviceSupportRet,
			)

			supported, err := SupportedByDevice(mockDevice)

			if tc.expectError {
				assert.Error(t, err)
				if tc.expectedErrorContains != "" {
					assert.Contains(t, err.Error(), tc.expectedErrorContains)
				}
				if tc.gpmDeviceSupportRet == nvml.ERROR_GPU_IS_LOST {
					assert.True(t, errors.Is(err, nvmlerrors.ErrGPULost), "Expected GPU lost error")
				}
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expectedSupported, supported)
			}
		})
	}
}
