// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package providers

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// NOTE: The 'detector' struct and its methods (Name, Provider, PublicIPv4, VMEnvironment)
// as well as the 'New' constructor are defined in detect.go.

func TestDetector_Name(t *testing.T) {
	testProviderName := "test-provider"
	// Use the New function from the package, providing nil for functions not directly tested by Name()
	d := New(testProviderName, nil, nil, nil, nil, nil)
	assert.Equal(t, testProviderName, d.Name())
}

func TestDetector_Provider(t *testing.T) {
	const testProviderName = "test-provider" // Consistent name for tests
	tests := []struct {
		name           string
		fetchTokenFunc func(ctx context.Context) (string, error)
		expectedResult string
		expectedError  error
	}{
		{
			name: "successful detection",
			fetchTokenFunc: func(ctx context.Context) (string, error) {
				return "token-value", nil
			},
			expectedResult: testProviderName, // Should match the name used to create the detector
			expectedError:  nil,
		},
		{
			name: "empty token",
			fetchTokenFunc: func(ctx context.Context) (string, error) {
				return "", nil
			},
			expectedResult: "",
			expectedError:  nil,
		},
		{
			name: "token fetch error",
			fetchTokenFunc: func(ctx context.Context) (string, error) {
				return "", errors.New("token fetch failed")
			},
			expectedResult: "",
			expectedError:  errors.New("token fetch failed"),
		},
		{
			name:           "nil fetch function",
			fetchTokenFunc: nil,
			expectedResult: "", // Provider method should handle nil fetchTokenFunc gracefully
			expectedError:  nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Use the New function from the package
			// Provide nil for functions not relevant to Provider method testing
			d := New(testProviderName, tc.fetchTokenFunc, nil, nil, nil, nil)

			result, err := d.Provider(context.Background())

			if tc.expectedError != nil {
				assert.EqualError(t, err, tc.expectedError.Error())
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.expectedResult, result)
		})
	}
}

func TestDetector_PublicIPv4(t *testing.T) {
	const testProviderName = "test-provider-for-ip"
	tests := []struct {
		name              string
		fetchPublicIPFunc func(ctx context.Context) (string, error)
		expectedResult    string
		expectedError     error
	}{
		{
			name: "successful IP fetch",
			fetchPublicIPFunc: func(ctx context.Context) (string, error) {
				return "203.0.113.1", nil
			},
			expectedResult: "203.0.113.1",
			expectedError:  nil,
		},
		{
			name: "IP fetch error",
			fetchPublicIPFunc: func(ctx context.Context) (string, error) {
				return "", errors.New("IP fetch failed")
			},
			expectedResult: "",
			expectedError:  errors.New("IP fetch failed"),
		},
		{
			name:              "nil fetch function",
			fetchPublicIPFunc: nil,
			expectedResult:    "", // PublicIPv4 method should handle nil fetchPublicIPFunc gracefully
			expectedError:     nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Use the New function from the package
			d := New(testProviderName, nil, tc.fetchPublicIPFunc, nil, nil, nil)

			result, err := d.PublicIPv4(context.Background())

			if tc.expectedError != nil {
				assert.EqualError(t, err, tc.expectedError.Error())
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.expectedResult, result)
		})
	}
}

func TestDetector_Region(t *testing.T) {
	const testProviderName = "test-provider-for-region"
	tests := []struct {
		name            string
		fetchRegionFunc func(ctx context.Context) (string, error)
		expectedResult  string
		expectedError   error
	}{
		{
			name: "successful region fetch",
			fetchRegionFunc: func(ctx context.Context) (string, error) {
				return "us-east-1", nil
			},
			expectedResult: "us-east-1",
		},
		{
			name: "region fetch error",
			fetchRegionFunc: func(ctx context.Context) (string, error) {
				return "", errors.New("region fetch failed")
			},
			expectedError: errors.New("region fetch failed"),
		},
		{
			name:           "nil fetch function",
			expectedResult: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := NewWithRegion(testProviderName, nil, nil, nil, tc.fetchRegionFunc, nil, nil)
			regionDetector, ok := d.(RegionDetector)
			assert.True(t, ok)

			result, err := regionDetector.Region(context.Background())

			if tc.expectedError != nil {
				assert.EqualError(t, err, tc.expectedError.Error())
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.expectedResult, result)
		})
	}
}

func TestIMDSDetectorCapability(t *testing.T) {
	assert.False(t, SupportsIMDS(New("plain", nil, nil, nil, nil, nil)))

	d := NewIMDSWithRegion("imds-region", nil, nil, nil, func(context.Context) (string, error) {
		return "us-east-1", nil
	}, nil, nil)
	assert.True(t, SupportsIMDS(d))
	regionDetector, ok := d.(RegionDetector)
	assert.True(t, ok)
	region, err := regionDetector.Region(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, "us-east-1", region)
}

func TestSupportsPrivateIPv4Retry(t *testing.T) {
	// nil detector and detectors that did not opt in
	assert.False(t, SupportsPrivateIPv4Retry(nil))
	assert.False(t, SupportsPrivateIPv4Retry(New("plain", nil, nil, nil, nil, nil)))
	assert.False(t, SupportsPrivateIPv4Retry(NewIMDSWithRegion("imds-no-retry", nil, nil, func(context.Context) (string, error) {
		return "10.0.0.1", nil
	}, nil, nil, nil)))

	// detector that opted in via WithPrivateIPv4Retry
	d := NewIMDSWithRegion("imds-retry", nil, nil, func(context.Context) (string, error) {
		return "10.0.0.1", nil
	}, nil, nil, nil, WithPrivateIPv4Retry())
	assert.True(t, SupportsPrivateIPv4Retry(d))
}

func TestDetector_VMEnvironment(t *testing.T) {
	const testProviderName = "test-provider-for-vm-env"
	tests := []struct {
		name                   string
		fetchVMEnvironmentFunc func(ctx context.Context) (string, error)
		expectedResult         string
		expectedError          error
	}{
		{
			name: "successful vm environment fetch",
			fetchVMEnvironmentFunc: func(ctx context.Context) (string, error) {
				return "AZUREPUBLICCLOUD", nil
			},
			expectedResult: "AZUREPUBLICCLOUD",
			expectedError:  nil,
		},
		{
			name: "vm environment fetch error",
			fetchVMEnvironmentFunc: func(ctx context.Context) (string, error) {
				return "", errors.New("vm environment fetch failed")
			},
			expectedResult: "",
			expectedError:  errors.New("vm environment fetch failed"),
		},
		{
			name:                   "nil fetch function",
			fetchVMEnvironmentFunc: nil,
			expectedResult:         "", // VMEnvironment method should handle nil fetchVMEnvironmentFunc gracefully
			expectedError:          nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Use the New function from the package
			d := New(testProviderName, nil, nil, nil, tc.fetchVMEnvironmentFunc, nil)

			result, err := d.VMEnvironment(context.Background())

			if tc.expectedError != nil {
				assert.EqualError(t, err, tc.expectedError.Error())
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.expectedResult, result)
		})
	}
}

func TestNew(t *testing.T) {
	testName := "test-new-provider"
	mockTokenFunc := func(ctx context.Context) (string, error) { return "test-token", nil }
	mockIPFunc := func(ctx context.Context) (string, error) { return "test-ip", nil }
	mockVMEnvFunc := func(ctx context.Context) (string, error) { return "test-env", nil }

	d := New(testName, mockTokenFunc, mockIPFunc, nil, mockVMEnvFunc, nil)

	// Check that detector is properly initialized
	assert.NotNil(t, d)
	_, hasRegion := d.(RegionDetector)
	assert.False(t, hasRegion, "New() should not advertise optional region lookup")

	// Check behavior through the Detector interface.
	assert.Equal(t, testName, d.Name(), "Name() should return the name passed to New")

	// Verify that the functions are being used by calling the methods
	token, err := d.Provider(context.Background()) // Provider uses token func and name
	assert.NoError(t, err)
	assert.Equal(t, testName, token, "Provider() should use the provided name on successful token fetch")

	ip, err := d.PublicIPv4(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, "test-ip", ip, "PublicIPv4() should use the provided fetchPublicIPv4Func")

	vmEnv, err := d.VMEnvironment(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, "test-env", vmEnv, "VMEnvironment() should use the provided fetchVMEnvironmentFunc")

	// Test nil function cases for Provider, PublicIPv4, VMEnvironment
	dNilFuncs := New("niltest", nil, nil, nil, nil, nil)
	provNil, errNil := dNilFuncs.Provider(context.Background())
	assert.NoError(t, errNil)
	assert.Equal(t, "", provNil)

	ipNil, errNil := dNilFuncs.PublicIPv4(context.Background())
	assert.NoError(t, errNil)
	assert.Equal(t, "", ipNil)

	vmEnvNil, errNil := dNilFuncs.VMEnvironment(context.Background())
	assert.NoError(t, errNil)
	assert.Equal(t, "", vmEnvNil)
}
