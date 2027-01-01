// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/bytedance/mockey"
	gopsutilmem "github.com/shirou/gopsutil/v4/mem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	nvml_lib "github.com/leptonai/gpud/pkg/nvidia/nvml/lib"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/testutil"
	nvidiaproduct "github.com/leptonai/gpud/pkg/nvidia/product"
)

// mockNvmlInstance implements the nvidianvml.Instance interface for testing
type mockNvmlInstance struct {
	DevicesFunc func() map[string]device.Device
	nvmlExists  bool
}

func (m *mockNvmlInstance) Devices() map[string]device.Device {
	if m.DevicesFunc != nil {
		return m.DevicesFunc()
	}
	return nil
}

func (m *mockNvmlInstance) FabricManagerSupported() bool {
	return true
}

func (m *mockNvmlInstance) FabricStateSupported() bool {
	return false
}

func (m *mockNvmlInstance) Capabilities() nvidiaproduct.Capabilities {
	// This fixture does not model capability-gated behavior.
	return nvidiaproduct.Capabilities{}
}

func (m *mockNvmlInstance) GetMemoryErrorManagementCapabilities() nvidiaproduct.MemoryErrorManagementCapabilities {
	return nvidiaproduct.MemoryErrorManagementCapabilities{}
}

func (m *mockNvmlInstance) ProductName() string {
	return "NVIDIA Test GPU"
}

func (m *mockNvmlInstance) Architecture() string {
	return ""
}

func (m *mockNvmlInstance) Brand() string {
	return ""
}

func (m *mockNvmlInstance) DriverVersion() string {
	return ""
}

func (m *mockNvmlInstance) DriverMajor() int {
	return 0
}

func (m *mockNvmlInstance) CUDAVersion() string {
	return ""
}

func (m *mockNvmlInstance) NVMLExists() bool {
	return m.nvmlExists
}

func (m *mockNvmlInstance) Library() nvml_lib.Library {
	return nil
}

func (m *mockNvmlInstance) Shutdown() error {
	return nil
}

func (m *mockNvmlInstance) InitError() error {
	return nil
}

type dispatchNvmlInstance struct {
	*mockNvmlInstance
	initErr     error
	productName string
}

func (m *dispatchNvmlInstance) InitError() error { return m.initErr }

func (m *dispatchNvmlInstance) ProductName() string { return m.productName }

// MockMemoryComponent creates a component with mocked functions for testing
func MockMemoryComponent(
	ctx context.Context,
	nvmlInstance nvidianvml.Instance,
	getMemoryFunc func(uuid string, dev device.Device, productName string, getVirtualMemoryFunc GetVirtualMemoryFunc) (Memory, error),
) components.Component {
	cctx, cancel := context.WithCancel(ctx)
	return &component{
		ctx:    cctx,
		cancel: cancel,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
		nvmlInstance:         nvmlInstance,
		getMemoryFunc:        getMemoryFunc,
		getVirtualMemoryFunc: gopsutilmem.VirtualMemoryWithContext,
	}
}

func mustComponent(t *testing.T, c components.Component) *component {
	t.Helper()

	component, ok := c.(*component)
	require.True(t, ok)
	return component
}

func TestNew(t *testing.T) {
	ctx := context.Background()
	mockNVMLInstance := &mockNvmlInstance{}

	// Create a GPUdInstance
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockNVMLInstance,
	}

	c, err := New(gpudInstance)
	assert.NoError(t, err)
	assert.NotNil(t, c, "New should return a non-nil component")
	assert.Equal(t, Name, c.Name(), "Component name should match")

	// Type assertion to access internal fields
	tc, ok := c.(*component)
	require.True(t, ok, "Component should be of type *component")

	assert.NotNil(t, tc.ctx, "Context should be set")
	assert.NotNil(t, tc.cancel, "Cancel function should be set")
	assert.NotNil(t, tc.nvmlInstance, "nvmlInstance should be set")
	assert.NotNil(t, tc.getMemoryFunc, "getMemoryFunc should be set")
	assert.NotNil(t, tc.getVirtualMemoryFunc, "getVirtualMemoryFunc should be set")
}

func TestIsSupported_NilNVML(t *testing.T) {
	c, err := New(&components.GPUdInstance{RootCtx: context.Background(), NVMLInstance: nil})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, c.Close()) })

	assert.False(t, c.IsSupported())
}

func TestCheck_NVMLDispatch(t *testing.T) {
	initErr := errors.New("device handle unavailable")
	tests := []struct {
		name        string
		initErr     error
		productName string
		wantHealth  apiv1.HealthStateType
		wantReason  string
		wantActions *apiv1.SuggestedActions
	}{
		{
			name:       "initialization error takes precedence over missing product",
			initErr:    initErr,
			wantHealth: apiv1.HealthStateTypeUnhealthy,
			wantReason: "NVML initialization error: device handle unavailable",
			wantActions: &apiv1.SuggestedActions{
				RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem},
			},
		},
		{
			name:       "missing product",
			wantHealth: apiv1.HealthStateTypeHealthy,
			wantReason: "NVIDIA NVML is loaded but GPU is not detected (missing product name)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := &dispatchNvmlInstance{
				mockNvmlInstance: &mockNvmlInstance{nvmlExists: true},
				initErr:          tt.initErr,
				productName:      tt.productName,
			}
			c, err := New(&components.GPUdInstance{RootCtx: context.Background(), NVMLInstance: instance})
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, c.Close()) })

			assert.False(t, c.IsSupported())
			result, ok := c.Check().(*checkResult)
			require.True(t, ok)
			assert.Equal(t, Name, result.ComponentName())
			assert.False(t, result.ts.IsZero())
			assert.Equal(t, tt.wantHealth, result.health)
			assert.Equal(t, tt.wantReason, result.reason)
			assert.Equal(t, tt.wantActions, result.suggestedActions)

			states := c.LastHealthStates()
			require.Len(t, states, 1)
			assert.Equal(t, tt.wantHealth, states[0].Health)
			assert.Equal(t, tt.wantReason, states[0].Reason)
			assert.Equal(t, tt.wantActions, states[0].SuggestedActions)
		})
	}
}

func TestName(t *testing.T) {
	ctx := context.Background()
	c := MockMemoryComponent(ctx, nil, nil)
	assert.Equal(t, Name, c.Name(), "Component name should match")
}

func TestTags(t *testing.T) {
	ctx := context.Background()
	c := MockMemoryComponent(ctx, nil, nil)

	expectedTags := []string{
		"accelerator",
		"gpu",
		"nvidia",
		Name,
	}

	tags := c.Tags()
	assert.Equal(t, expectedTags, tags, "Component tags should match expected values")
	assert.Len(t, tags, 4, "Component should return exactly 4 tags")
}

func TestCheckOnce_Success(t *testing.T) {
	ctx := context.Background()

	uuid := "gpu-uuid-123"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{
		uuid: mockDev,
	}

	mockNVMLInstance := &mockNvmlInstance{
		DevicesFunc: func() map[string]device.Device {
			return devs
		},
		nvmlExists: true,
	}

	memory := Memory{
		UUID:          uuid,
		TotalBytes:    16 * 1024 * 1024 * 1024, // 16 GB
		ReservedBytes: 1 * 1024 * 1024 * 1024,  // 1 GB
		UsedBytes:     8 * 1024 * 1024 * 1024,  // 8 GB
		FreeBytes:     7 * 1024 * 1024 * 1024,  // 7 GB

		// These humanized values are required
		TotalHumanized:    "16 GB",
		ReservedHumanized: "1 GB",
		UsedHumanized:     "8 GB",
		FreeHumanized:     "7 GB",

		// Important: This is required for GetUsedPercent to work
		UsedPercent: "50.00",

		Supported: true,
	}

	getMemoryFunc := func(_ string, _ device.Device, _ string, _ GetVirtualMemoryFunc) (Memory, error) {
		return memory, nil
	}

	component := mustComponent(t, MockMemoryComponent(ctx, mockNVMLInstance, getMemoryFunc))
	result := component.Check()

	// Verify the data was collected
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health, "data should be marked healthy")
	assert.Equal(t, "all 1 GPU(s) were checked, no memory issue found", data.reason)
	assert.Len(t, data.Memories, 1)
	assert.Equal(t, memory, data.Memories[0])
}

func TestCheckOnce_MemoryError(t *testing.T) {
	ctx := context.Background()

	uuid := "gpu-uuid-123"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{
		uuid: mockDev,
	}

	mockNVMLInstance := &mockNvmlInstance{
		DevicesFunc: func() map[string]device.Device {
			return devs
		},
		nvmlExists: true,
	}

	errExpected := errors.New("memory error")
	getMemoryFunc := func(_ string, _ device.Device, _ string, _ GetVirtualMemoryFunc) (Memory, error) {
		return Memory{}, errExpected
	}

	component := mustComponent(t, MockMemoryComponent(ctx, mockNVMLInstance, getMemoryFunc))
	result := component.Check()

	// Verify error handling
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health, "data should be marked unhealthy")
	assert.Equal(t, errExpected, data.err)
	assert.Equal(t, "error getting memory", data.reason)
}

func TestCheckOnce_NoDevices(t *testing.T) {
	ctx := context.Background()

	mockNVMLInstance := &mockNvmlInstance{
		DevicesFunc: func() map[string]device.Device {
			return map[string]device.Device{} // Empty map
		},
		nvmlExists: true,
	}

	component := mustComponent(t, MockMemoryComponent(ctx, mockNVMLInstance, nil))
	result := component.Check()

	// Verify handling of no devices
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health, "data should be marked healthy")
	assert.Equal(t, "no memory data found", data.reason)
	assert.Empty(t, data.Memories)
}

func TestCheckOnce_GetUsedPercentError(t *testing.T) {
	ctx := context.Background()

	uuid := "gpu-uuid-123"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{
		uuid: mockDev,
	}

	mockNVMLInstance := &mockNvmlInstance{
		DevicesFunc: func() map[string]device.Device {
			return devs
		},
		nvmlExists: true,
	}

	// Create malformed memory data that will cause GetUsedPercent to fail
	invalidMemory := Memory{
		UUID:           uuid,
		TotalBytes:     16 * 1024 * 1024 * 1024,
		UsedBytes:      8 * 1024 * 1024 * 1024,
		FreeBytes:      7 * 1024 * 1024 * 1024,
		TotalHumanized: "16 GB",
		UsedHumanized:  "8 GB",
		FreeHumanized:  "7 GB",
		UsedPercent:    "invalid", // Invalid format will cause ParseFloat to fail
		Supported:      true,      // Mark as supported so it doesn't get skipped
	}

	getMemoryFunc := func(_ string, _ device.Device, _ string, _ GetVirtualMemoryFunc) (Memory, error) {
		return invalidMemory, nil
	}

	component := mustComponent(t, MockMemoryComponent(ctx, mockNVMLInstance, getMemoryFunc))
	result := component.Check()

	// Verify error handling for GetUsedPercent failure
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health, "data should be marked unhealthy")
	assert.NotNil(t, data.err)
	assert.Equal(t, "error getting used percent", data.reason)
}

func TestStates_WithData(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, MockMemoryComponent(ctx, nil, nil))

	// Set test data
	component.lastMu.Lock()
	component.lastCheckResult = &checkResult{
		Memories: []Memory{
			{
				UUID:              "gpu-uuid-123",
				TotalBytes:        16 * 1024 * 1024 * 1024,
				ReservedBytes:     1 * 1024 * 1024 * 1024,
				UsedBytes:         8 * 1024 * 1024 * 1024,
				FreeBytes:         7 * 1024 * 1024 * 1024,
				TotalHumanized:    "16 GB",
				ReservedHumanized: "1 GB",
				UsedHumanized:     "8 GB",
				FreeHumanized:     "7 GB",
				UsedPercent:       "50.00",
			},
		},
		health: apiv1.HealthStateTypeHealthy,
		reason: "all 1 GPU(s) were checked, no memory issue found",
	}
	component.lastMu.Unlock()

	// Get states
	states := component.LastHealthStates()
	assert.Len(t, states, 1)

	state := states[0]
	assert.Equal(t, Name, state.Name)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, state.Health)
	assert.Equal(t, "all 1 GPU(s) were checked, no memory issue found", state.Reason)
	assert.Contains(t, state.ExtraInfo["data"], "gpu-uuid-123")
}

func TestStates_WithError(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, MockMemoryComponent(ctx, nil, nil))

	// Set test data with error
	component.lastMu.Lock()
	component.lastCheckResult = &checkResult{
		err:    errors.New("test memory error"),
		health: apiv1.HealthStateTypeUnhealthy,
		reason: "error getting memory",
	}
	component.lastMu.Unlock()

	// Get states
	states := component.LastHealthStates()
	assert.Len(t, states, 1)

	state := states[0]
	assert.Equal(t, Name, state.Name)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	assert.Equal(t, "error getting memory", state.Reason)
	assert.Equal(t, "test memory error", state.Error)
}

func TestStates_NoData(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, MockMemoryComponent(ctx, nil, nil))

	// Don't set any data

	// Get states
	states := component.LastHealthStates()
	assert.Len(t, states, 1)

	state := states[0]
	assert.Equal(t, Name, state.Name)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, state.Health)
	assert.Equal(t, "no data yet", state.Reason)
}

func TestEvents(t *testing.T) {
	ctx := context.Background()
	component := MockMemoryComponent(ctx, nil, nil)

	events, err := component.Events(ctx, time.Now())
	assert.NoError(t, err)
	assert.Empty(t, events)
}

func TestStart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Create mock functions that count calls
	callCount := &atomic.Int32{}
	mockNVMLInstance := &mockNvmlInstance{
		DevicesFunc: func() map[string]device.Device {
			callCount.Add(1)
			return map[string]device.Device{}
		},
		nvmlExists: true,
	}

	component := MockMemoryComponent(ctx, mockNVMLInstance, nil)

	// Start should be non-blocking
	err := component.Start()
	assert.NoError(t, err)

	// Give the goroutine time to execute Check at least once
	time.Sleep(100 * time.Millisecond)

	// Verify Check was called
	assert.GreaterOrEqual(t, callCount.Load(), int32(1), "Check should have been called at least once")
}

func TestStart_TickerRechecks(t *testing.T) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	durations := make(chan time.Duration, 1)
	patch := mockey.Mock(time.NewTicker).To(func(d time.Duration) *time.Ticker {
		durations <- d
		return ticker
	}).Build()
	defer patch.UnPatch()

	checks := make(chan struct{}, 2)
	instance := &mockNvmlInstance{
		nvmlExists: true,
		DevicesFunc: func() map[string]device.Device {
			select {
			case checks <- struct{}{}:
			default:
			}
			return map[string]device.Device{}
		},
	}
	component := MockMemoryComponent(context.Background(), instance, nil)
	defer func() { assert.NoError(t, component.Close()) }()
	require.NoError(t, component.Start())

	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	select {
	case duration := <-durations:
		assert.Equal(t, time.Minute, duration)
	case <-timeout.C:
		t.Fatal("timed out waiting for ticker creation")
	}
	for i := 0; i < 2; i++ {
		select {
		case <-checks:
		case <-timeout.C:
			t.Fatalf("timed out waiting for memory check %d", i+1)
		}
	}
}

func TestClose(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, MockMemoryComponent(ctx, nil, nil))

	err := component.Close()
	assert.NoError(t, err)

	// Check that context is canceled
	select {
	case <-component.ctx.Done():
		// Context is properly canceled
	default:
		t.Fatal("component context was not canceled on Close")
	}
}

func TestData_GetError(t *testing.T) {
	tests := []struct {
		name     string
		data     *checkResult
		expected string
	}{
		{
			name:     "nil data",
			data:     nil,
			expected: "",
		},
		{
			name: "with error",
			data: &checkResult{
				err: errors.New("test error"),
			},
			expected: "test error",
		},
		{
			name: "no error",
			data: &checkResult{
				health: apiv1.HealthStateTypeHealthy,
				reason: "all good",
			},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.data.getError()
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestData_String(t *testing.T) {
	tests := []struct {
		name     string
		data     *checkResult
		expected string
		contains []string // For partial matching of table output
	}{
		{
			name:     "nil data",
			data:     nil,
			expected: "",
		},
		{
			name: "empty memories",
			data: &checkResult{
				Memories: []Memory{},
			},
			expected: "no data",
		},
		{
			name: "with memory data",
			data: &checkResult{
				Memories: []Memory{
					{
						UUID:              "gpu-uuid-123",
						TotalBytes:        16 * 1024 * 1024 * 1024,
						ReservedBytes:     1 * 1024 * 1024 * 1024,
						UsedBytes:         8 * 1024 * 1024 * 1024,
						FreeBytes:         7 * 1024 * 1024 * 1024,
						TotalHumanized:    "16 GB",
						ReservedHumanized: "1 GB",
						UsedHumanized:     "8 GB",
						FreeHumanized:     "7 GB",
						UsedPercent:       "50.00",
					},
				},
			},
			contains: []string{
				"GPU UUID",
				"TOTAL",
				"RESERVED",
				"USED",
				"FREE",
				"USED %",
				"UNIFIED",
				"gpu-uuid-123",
				"16 GB",
				"1 GB",
				"8 GB",
				"7 GB",
				"50.00",
				"false",
			},
		},
		{
			name: "multiple memory entries",
			data: &checkResult{
				Memories: []Memory{
					{
						UUID:              "gpu-uuid-123",
						TotalBytes:        16 * 1024 * 1024 * 1024,
						ReservedBytes:     1 * 1024 * 1024 * 1024,
						UsedBytes:         8 * 1024 * 1024 * 1024,
						FreeBytes:         7 * 1024 * 1024 * 1024,
						TotalHumanized:    "16 GB",
						ReservedHumanized: "1 GB",
						UsedHumanized:     "8 GB",
						FreeHumanized:     "7 GB",
						UsedPercent:       "50.00",
					},
					{
						UUID:              "gpu-uuid-456",
						TotalBytes:        32 * 1024 * 1024 * 1024,
						ReservedBytes:     2 * 1024 * 1024 * 1024,
						UsedBytes:         20 * 1024 * 1024 * 1024,
						FreeBytes:         10 * 1024 * 1024 * 1024,
						TotalHumanized:    "32 GB",
						ReservedHumanized: "2 GB",
						UsedHumanized:     "20 GB",
						FreeHumanized:     "10 GB",
						UsedPercent:       "62.50",
					},
				},
			},
			contains: []string{
				"gpu-uuid-123",
				"16 GB",
				"gpu-uuid-456",
				"32 GB",
				"20 GB",
				"62.50",
				"false",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.data.String()

			if tt.expected != "" {
				assert.Equal(t, tt.expected, got)
			}

			for _, s := range tt.contains {
				assert.Contains(t, got, s)
			}
		})
	}
}

func TestData_Summary(t *testing.T) {
	tests := []struct {
		name     string
		data     *checkResult
		expected string
	}{
		{
			name:     "nil data",
			data:     nil,
			expected: "",
		},
		{
			name: "with reason",
			data: &checkResult{
				reason: "test reason",
			},
			expected: "test reason",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.data.Summary()
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestData_HealthState(t *testing.T) {
	tests := []struct {
		name     string
		data     *checkResult
		expected apiv1.HealthStateType
	}{
		{
			name:     "nil data",
			data:     nil,
			expected: "",
		},
		{
			name: "healthy",
			data: &checkResult{
				health: apiv1.HealthStateTypeHealthy,
			},
			expected: apiv1.HealthStateTypeHealthy,
		},
		{
			name: "unhealthy",
			data: &checkResult{
				health: apiv1.HealthStateTypeUnhealthy,
			},
			expected: apiv1.HealthStateTypeUnhealthy,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.data.HealthStateType()
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestCheckOnce_NilNvmlInstance(t *testing.T) {
	ctx := context.Background()

	// Create a component with nil nvmlInstance
	component := mustComponent(t, MockMemoryComponent(ctx, nil, nil))
	result := component.Check()

	// Verify data when nvmlInstance is nil
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health, "data should be marked healthy")
	assert.Equal(t, "NVIDIA NVML instance is nil", data.reason)
}

func TestCheckOnce_NvmlNotExists(t *testing.T) {
	ctx := context.Background()

	// Create a mock NVML instance where NVMLExists returns false
	mockNVMLInstance := &mockNvmlInstance{
		DevicesFunc: func() map[string]device.Device {
			return map[string]device.Device{}
		},
		nvmlExists: false,
	}

	component := mustComponent(t, MockMemoryComponent(ctx, mockNVMLInstance, nil))
	result := component.Check()

	// Verify data when NVML doesn't exist
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health, "data should be marked healthy")
	assert.Equal(t, "NVIDIA NVML library is not loaded", data.reason)
}

func TestCheck_GPULostError(t *testing.T) {
	ctx := context.Background()

	uuid := "gpu-uuid-123"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{
		uuid: mockDev,
	}

	mockNVMLInstance := &mockNvmlInstance{
		DevicesFunc: func() map[string]device.Device {
			return devs
		},
		nvmlExists: true,
	}

	// Use nvmlerrors.ErrGPULost for the error
	getMemoryFunc := func(_ string, _ device.Device, _ string, _ GetVirtualMemoryFunc) (Memory, error) {
		return Memory{}, nvmlerrors.ErrGPULost
	}

	component := mustComponent(t, MockMemoryComponent(ctx, mockNVMLInstance, getMemoryFunc))
	result := component.Check()

	// Verify error handling for GPU lost case
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health, "data should be marked unhealthy")
	assert.True(t, errors.Is(data.err, nvmlerrors.ErrGPULost), "error should be nvmlerrors.ErrGPULost")
	assert.Equal(t, nvmlerrors.ErrGPULost.Error(), data.reason)

	// Verify suggested actions for GPU lost case
	if assert.NotNil(t, data.suggestedActions) {
		assert.Equal(t, nvmlerrors.ErrGPULost.Error(), data.suggestedActions.Description)
		assert.Contains(t, data.suggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
	}

	// Verify suggested actions propagates to health state output
	states := component.LastHealthStates()
	require.Len(t, states, 1)
	assert.NotNil(t, states[0].SuggestedActions)
	assert.Contains(t, states[0].SuggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
}

func TestCheck_UnsupportedMemory(t *testing.T) {
	ctx := context.Background()

	uuid := "gpu-uuid-123"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{
		uuid: mockDev,
	}

	mockNVMLInstance := &mockNvmlInstance{
		DevicesFunc: func() map[string]device.Device {
			return devs
		},
		nvmlExists: true,
	}

	// Return unsupported memory
	unsupportedMemory := Memory{
		UUID:      uuid,
		Supported: false,
	}

	getMemoryFunc := func(_ string, _ device.Device, _ string, _ GetVirtualMemoryFunc) (Memory, error) {
		return unsupportedMemory, nil
	}

	component := mustComponent(t, MockMemoryComponent(ctx, mockNVMLInstance, getMemoryFunc))
	result := component.Check()

	// Verify handling of unsupported memory
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health, "data should be marked healthy")
	assert.Equal(t, "no memory data found", data.reason, "reason should indicate no memory data")
	assert.Empty(t, data.Memories, "should have no memory data since device is unsupported")
}

func TestCheck_MixedSupportedUnsupportedDevices(t *testing.T) {
	ctx := context.Background()

	uuid1 := "gpu-uuid-supported"
	uuid2 := "gpu-uuid-unsupported"

	mockDeviceObj1 := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid1, nvml.SUCCESS
		},
	}
	mockDev1 := testutil.NewMockDevice(mockDeviceObj1, "test-arch", "test-brand", "test-cuda", "test-pci")

	mockDeviceObj2 := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid2, nvml.SUCCESS
		},
	}
	mockDev2 := testutil.NewMockDevice(mockDeviceObj2, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{
		uuid1: mockDev1,
		uuid2: mockDev2,
	}

	mockNVMLInstance := &mockNvmlInstance{
		DevicesFunc: func() map[string]device.Device {
			return devs
		},
		nvmlExists: true,
	}

	getMemoryFunc := func(uuid string, _ device.Device, _ string, _ GetVirtualMemoryFunc) (Memory, error) {
		if uuid == uuid1 {
			// Return supported memory
			return Memory{
				UUID:              uuid,
				TotalBytes:        16 * 1024 * 1024 * 1024,
				ReservedBytes:     1 * 1024 * 1024 * 1024,
				UsedBytes:         8 * 1024 * 1024 * 1024,
				FreeBytes:         7 * 1024 * 1024 * 1024,
				TotalHumanized:    "16 GB",
				ReservedHumanized: "1 GB",
				UsedHumanized:     "8 GB",
				FreeHumanized:     "7 GB",
				UsedPercent:       "50.00",
				Supported:         true,
			}, nil
		}
		// Return unsupported memory
		return Memory{
			UUID:      uuid,
			Supported: false,
		}, nil
	}

	component := mustComponent(t, MockMemoryComponent(ctx, mockNVMLInstance, getMemoryFunc))
	result := component.Check()

	// Verify handling of mixed supported/unsupported devices
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health, "data should be marked healthy")
	assert.Equal(t, "all 2 GPU(s) were checked, no memory issue found", data.reason, "reason should indicate successful check of all devices")
	assert.Len(t, data.Memories, 1, "should have memory data only for supported device")
	assert.Equal(t, uuid1, data.Memories[0].UUID, "should contain only the supported device")
}

func TestCheck_GPURequiresResetSuggestedActions(t *testing.T) {
	ctx := context.Background()

	uuid := "gpu-uuid-123"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) { return uuid, nvml.SUCCESS },
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	mockDevices := map[string]device.Device{
		uuid: mockDev,
	}

	mockNVMLInstance := &mockNvmlInstance{
		DevicesFunc: func() map[string]device.Device {
			return mockDevices
		},
		nvmlExists: true,
	}

	getMemoryFunc := func(_ string, _ device.Device, _ string, _ GetVirtualMemoryFunc) (Memory, error) {
		return Memory{}, nvmlerrors.ErrGPURequiresReset
	}

	component := mustComponent(t, MockMemoryComponent(ctx, mockNVMLInstance, getMemoryFunc))
	result := component.Check()

	// Verify check result carries suggested actions
	data, ok := result.(*checkResult)
	require.True(t, ok)
	require.NotNil(t, data)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health)
	assert.True(t, errors.Is(data.err, nvmlerrors.ErrGPURequiresReset))
	assert.Equal(t, "GPU requires reset", data.reason)
	if assert.NotNil(t, data.suggestedActions) {
		assert.Equal(t, "GPU requires reset", data.suggestedActions.Description)
		assert.Contains(t, data.suggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
	}

	// Verify suggested actions propagates to health state output
	states := component.LastHealthStates()
	require.Len(t, states, 1)
	assert.NotNil(t, states[0].SuggestedActions)
	assert.Contains(t, states[0].SuggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
}
