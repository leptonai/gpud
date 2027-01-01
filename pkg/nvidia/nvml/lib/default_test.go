// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package lib

import (
	"os"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewInitErrors(t *testing.T) {
	t.Setenv(EnvMockAllSuccess, "")
	t.Setenv(EnvInjectRemapedRowsPending, "")
	t.Setenv(EnvInjectClockEventsHwSlowdown, "")

	tests := []struct {
		name        string
		initReturn  nvml.Return
		errorString string
		wantMissing bool
		wantError   string
	}{
		{name: "library not found", initReturn: nvml.ERROR_LIBRARY_NOT_FOUND, wantMissing: true},
		{name: "driver not loaded", initReturn: nvml.ERROR_DRIVER_NOT_LOADED, errorString: "ERROR_DRIVER_NOT_LOADED", wantMissing: true},
		{name: "permission denied retains its error code", initReturn: nvml.ERROR_NO_PERMISSION, errorString: "driver not loaded for this caller", wantError: "failed to initialize NVML: driver not loaded for this caller"},
		{name: "other error", initReturn: nvml.ERROR_NO_PERMISSION, errorString: "permission denied", wantError: "failed to initialize NVML: permission denied"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalErrorString := nvml.ErrorString
			t.Cleanup(func() { nvml.ErrorString = originalErrorString })
			nvml.ErrorString = func(nvml.Return) string { return tt.errorString }

			lib, err := New(WithNVML(&mock.Interface{}), WithInitReturn(tt.initReturn))
			assert.Nil(t, lib)
			if tt.wantMissing {
				assert.Equal(t, ErrNVMLNotFound, err)
			} else {
				assert.EqualError(t, err, tt.wantError)
			}
		})
	}
}

// TestNewDefaultNoEnvVars tests the NewDefault function when no environment variables are set
func TestNewDefaultNoEnvVars(t *testing.T) {
	// Make sure environment variables are not set
	require.NoError(t, os.Unsetenv(EnvMockAllSuccess))
	require.NoError(t, os.Unsetenv(EnvInjectRemapedRowsPending))
	require.NoError(t, os.Unsetenv(EnvInjectClockEventsHwSlowdown))
	require.NoError(t, os.Unsetenv(EnvNVMLLibraryPath))

	// Create a new library instance
	lib, err := New(WithInitReturn(nvml.SUCCESS))
	require.NoError(t, err)

	// Verify the library instance is created with default options
	assert.NotNil(t, lib)
	assert.NotNil(t, lib.NVML())
	assert.NotNil(t, lib.Device())
}

// TestNewDefaultMockAllSuccess tests the NewDefault function when EnvMockAllSuccess is set
func TestNewDefaultMockAllSuccess(t *testing.T) {
	// Clean up environment variables first
	cleanupEnvVars()
	defer cleanupEnvVars()

	// Set the environment variable
	require.NoError(t, os.Setenv(EnvMockAllSuccess, "true"))

	// Create a new library instance
	lib, err := New()
	require.NoError(t, err)

	// Verify the library instance is created with mock interface
	assert.NotNil(t, lib)

	// Test that NVML functions succeed
	ret := lib.NVML().Init()
	assert.Equal(t, nvml.SUCCESS, ret)

	// Test that device functions are available and succeed
	devices, err := lib.Device().GetDevices()
	require.NoError(t, err)
	require.NotEmpty(t, devices)
	arch, ret := devices[0].GetArchitecture()
	require.Equal(t, nvml.SUCCESS, ret)
	require.Equal(t, nvml.DeviceArchitecture(nvml.DEVICE_ARCH_AMPERE), arch)
}

// TestNewDefaultMultipleEnvVars tests the NewDefault function when multiple environment variables are set
func TestNewDefaultMultipleEnvVars(t *testing.T) {
	// Clean up environment variables first
	cleanupEnvVars()
	defer cleanupEnvVars()

	// Set multiple environment variables
	require.NoError(t, os.Setenv(EnvMockAllSuccess, "true"))
	require.NoError(t, os.Setenv(EnvInjectRemapedRowsPending, "true"))
	require.NoError(t, os.Setenv(EnvInjectClockEventsHwSlowdown, "true"))

	// Create a new library instance
	lib, err := New()
	require.NoError(t, err)

	// Verify the library instance is created correctly
	assert.NotNil(t, lib)

	// Test that NVML functions succeed
	ret := lib.NVML().Init()
	assert.Equal(t, nvml.SUCCESS, ret)

	// Get devices to test modified functions
	devices, err := lib.Device().GetDevices()
	require.NoError(t, err)
	require.NotEmpty(t, devices)

	// Test the injected function to get remapped rows
	corrRows, uncRows, isPending, failureOccurred, retRemapped := devices[0].GetRemappedRows()
	assert.Equal(t, 0, corrRows)
	assert.Equal(t, 10, uncRows)
	assert.True(t, isPending)
	assert.False(t, failureOccurred)
	assert.Equal(t, nvml.SUCCESS, retRemapped)

	// Test the injected function to get clock events
	reasons, retClock := devices[0].GetCurrentClocksEventReasons()
	expectedReasons := reasonHWSlowdown | reasonSwThermalSlowdown | reasonHWSlowdownThermal | reasonHWSlowdownPowerBrake
	assert.Equal(t, expectedReasons, reasons)
	assert.Equal(t, nvml.SUCCESS, retClock)
}

// Utility function to clean up environment variables
func cleanupEnvVars() {
	_ = os.Unsetenv(EnvMockAllSuccess)
	_ = os.Unsetenv(EnvInjectRemapedRowsPending)
	_ = os.Unsetenv(EnvInjectClockEventsHwSlowdown)
	_ = os.Unsetenv(EnvNVMLLibraryPath)
}
