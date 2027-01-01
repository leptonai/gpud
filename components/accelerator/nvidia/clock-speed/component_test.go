// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package clockspeed

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	nvmllib "github.com/leptonai/gpud/pkg/nvidia/nvml/lib"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/testutil"
	nvidiaproduct "github.com/leptonai/gpud/pkg/nvidia/product"
)

// mockNVMLInstance implements the nvidianvml.Instance interface for testing
type mockNVMLInstance struct {
	devices    map[string]device.Device
	nvmlExists bool
}

func (m *mockNVMLInstance) NVMLExists() bool {
	return m.nvmlExists
}

func (m *mockNVMLInstance) Library() nvmllib.Library {
	return nil
}

func (m *mockNVMLInstance) Devices() map[string]device.Device {
	return m.devices
}

func (m *mockNVMLInstance) ProductName() string {
	return "test-product"
}

func (m *mockNVMLInstance) Architecture() string {
	return "test-architecture"
}

func (m *mockNVMLInstance) Brand() string {
	return "test-brand"
}

func (m *mockNVMLInstance) DriverVersion() string {
	return "test-driver-version"
}

func (m *mockNVMLInstance) DriverMajor() int {
	return 1
}

func (m *mockNVMLInstance) CUDAVersion() string {
	return "test-cuda-version"
}

func (m *mockNVMLInstance) FabricManagerSupported() bool {
	return true
}

func (m *mockNVMLInstance) FabricStateSupported() bool {
	return false
}

func (m *mockNVMLInstance) Capabilities() nvidiaproduct.Capabilities {
	// This fixture does not model capability-gated behavior.
	return nvidiaproduct.Capabilities{}
}

func (m *mockNVMLInstance) GetMemoryErrorManagementCapabilities() nvidiaproduct.MemoryErrorManagementCapabilities {
	return nvidiaproduct.MemoryErrorManagementCapabilities{}
}

func (m *mockNVMLInstance) Shutdown() error {
	return nil
}

func (m *mockNVMLInstance) InitError() error {
	return nil
}

// TestData_GetError tests the getError method of Data
func TestData_GetError(t *testing.T) {
	// Test nil data
	var nilData *checkResult
	errStr := nilData.getError()
	assert.Empty(t, errStr)

	// Test data with error
	testError := errors.New("test error")
	errData := &checkResult{
		err: testError,
	}

	errStr = errData.getError()
	assert.Equal(t, testError.Error(), errStr)

	// Test successful data
	successData := &checkResult{
		ClockSpeeds: []ClockSpeed{
			{UUID: "test-uuid", GraphicsMHz: 1000, MemoryMHz: 2000},
		},
	}

	errStr = successData.getError()
	assert.Empty(t, errStr)
}

// TestData_GetStates tests the getStates method of Data
func TestData_GetStates(t *testing.T) {
	// Test successful data
	successData := &checkResult{
		ClockSpeeds: []ClockSpeed{
			{UUID: "test-uuid", GraphicsMHz: 1000, MemoryMHz: 2000},
		},
	}

	states := successData.HealthStates()
	assert.Len(t, states, 1)
	assert.Equal(t, Name, states[0].Name)

	// Verify ExtraInfo contains JSON data
	dataJSON, ok := states[0].ExtraInfo["data"]
	assert.True(t, ok)

	var parsedData checkResult
	err := json.Unmarshal([]byte(dataJSON), &parsedData)
	assert.NoError(t, err)
	assert.Equal(t, successData.ClockSpeeds, parsedData.ClockSpeeds)
}

// TestData_String tests the String method of Data
func TestData_String(t *testing.T) {
	// Test nil data
	var nilData *checkResult
	str := nilData.String()
	assert.Empty(t, str)

	// Test empty data
	emptyData := &checkResult{}
	str = emptyData.String()
	assert.Equal(t, "no data", str)

	// Test with clock speeds data
	dataWithClockSpeeds := &checkResult{
		ClockSpeeds: []ClockSpeed{
			{
				UUID:                   "test-uuid-1",
				BusID:                  "0000:01:00.0",
				GraphicsMHz:            1000,
				MemoryMHz:              2000,
				ClockGraphicsSupported: true,
				ClockMemorySupported:   true,
			},
			{
				UUID:                   "test-uuid-2",
				BusID:                  "0000:02:00.0",
				GraphicsMHz:            1500,
				MemoryMHz:              3000,
				ClockGraphicsSupported: false,
				ClockMemorySupported:   false,
			},
		},
	}

	str = dataWithClockSpeeds.String()
	assert.Contains(t, str, "test-uuid-1")
	assert.Contains(t, str, "0000:01:00.0")
	assert.Contains(t, str, "1000 MHz")
	assert.Contains(t, str, "2000 MHz")
	assert.Contains(t, str, "test-uuid-2")
	assert.Contains(t, str, "0000:02:00.0")
	assert.Contains(t, str, "1500 MHz")
	assert.Contains(t, str, "3000 MHz")
}

// TestData_Summary tests the Summary method of Data
func TestData_Summary(t *testing.T) {
	// Test nil data
	var nilData *checkResult
	summary := nilData.Summary()
	assert.Empty(t, summary)

	// Test with reason
	dataWithReason := &checkResult{
		reason: "test reason",
	}
	summary = dataWithReason.Summary()
	assert.Equal(t, "test reason", summary)
}

// TestData_HealthState tests the HealthState method of Data
func TestData_HealthState(t *testing.T) {
	// Test nil data
	var nilData *checkResult
	health := nilData.HealthStateType()
	assert.Empty(t, health)

	// Test with health state
	dataWithHealth := &checkResult{
		health: apiv1.HealthStateTypeHealthy,
	}
	health = dataWithHealth.HealthStateType()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, health)
}

// TestComponent_Events tests the Events method
func TestComponent_Events(t *testing.T) {
	ctx := context.Background()
	c := &component{
		ctx: ctx,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	events, err := c.Events(ctx, time.Now().Add(-time.Hour))
	assert.NoError(t, err)
	assert.Nil(t, events)
}

// TestComponent_Close tests the Close method
func TestComponent_Close(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &component{
		ctx:    ctx,
		cancel: cancel,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	err := c.Close()
	assert.NoError(t, err)
}

// TestComponent_Name tests the Name method
func TestComponent_Name(t *testing.T) {
	c := &component{}
	assert.Equal(t, Name, c.Name())
}

// TestTags tests the Tags method
func TestTags(t *testing.T) {
	c := &component{}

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

// TestNew tests the New function
func TestNew(t *testing.T) {
	ctx := context.Background()
	mockDevices := map[string]device.Device{
		"test-uuid": testutil.NewMockDevice(&mock.Device{}, "test-arch", "test-brand", "1.0", "0000:00:00.0"),
	}
	mockInstance := &mockNVMLInstance{
		devices:    mockDevices,
		nvmlExists: true,
	}

	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}
	comp, err := New(gpudInstance)
	require.NoError(t, err)

	c, ok := comp.(*component)
	require.True(t, ok)
	assert.Equal(t, mockInstance, c.nvmlInstance)
	assert.NotNil(t, c.getClockSpeedFunc)
	assert.NotNil(t, c.ctx)
	assert.NotNil(t, c.cancel)
}

func TestComponent_ConstructorClockCheck(t *testing.T) {
	comp, err := New(&components.GPUdInstance{RootCtx: context.Background()})
	require.NoError(t, err)
	defer func() { assert.NoError(t, comp.Close()) }()

	before := time.Now()
	result := comp.Check()
	after := time.Now()

	cr, ok := result.(*checkResult)
	require.True(t, ok)
	assert.Equal(t, time.UTC, cr.ts.Location())
	assert.False(t, cr.ts.Before(before))
	assert.False(t, cr.ts.After(after))
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)
	assert.Equal(t, "NVIDIA NVML instance is nil", cr.reason)

	states := comp.LastHealthStates()
	require.Len(t, states, 1)
	assert.Equal(t, cr.ts, states[0].Time.Time)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
	assert.Equal(t, cr.reason, states[0].Reason)
}

// TestComponent_Start tests the Start method
func TestComponent_Start(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mockDevices := map[string]device.Device{
		"test-uuid": testutil.NewMockDevice(&mock.Device{}, "test-arch", "test-brand", "1.0", "0000:00:00.0"),
	}
	mockInstance := &mockNVMLInstance{
		devices:    mockDevices,
		nvmlExists: true,
	}

	c := &component{
		ctx:          ctx,
		cancel:       cancel,
		nvmlInstance: mockInstance,
		getClockSpeedFunc: func(_ string, _ device.Device) (ClockSpeed, error) {
			return ClockSpeed{}, nil
		},
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	err := c.Start()
	assert.NoError(t, err)

	// Allow the goroutine time to initialize
	time.Sleep(100 * time.Millisecond)
}

// TestComponent_States tests the States method
func TestComponent_States(t *testing.T) {
	ctx := context.Background()

	// Test when lastCheckResult is nil
	c := &component{
		ctx: ctx,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	states := c.LastHealthStates()
	assert.Len(t, states, 1)

	// Test with valid data
	clockSpeeds := []ClockSpeed{
		{UUID: "test-uuid", GraphicsMHz: 1000, MemoryMHz: 2000},
	}

	c.lastCheckResult = &checkResult{
		ClockSpeeds: clockSpeeds,
	}

	states = c.LastHealthStates()
	assert.Len(t, states, 1)

	dataJSON, ok := states[0].ExtraInfo["data"]
	assert.True(t, ok)

	var parsedData checkResult
	err := json.Unmarshal([]byte(dataJSON), &parsedData)
	assert.NoError(t, err)
	assert.Equal(t, clockSpeeds, parsedData.ClockSpeeds)
}

// TestComponent_CheckOnce tests the CheckOnce method
func TestComponent_CheckOnce(t *testing.T) {
	ctx := context.Background()

	// Create mock device
	mockNvmlDevice := &mock.Device{}
	mockDevice := testutil.NewMockDevice(mockNvmlDevice, "test-arch", "test-brand", "1.0", "0000:00:00.0")

	mockDevices := map[string]device.Device{
		"test-uuid": mockDevice,
	}

	// Test successful case
	c := &component{
		ctx: ctx,
		nvmlInstance: &mockNVMLInstance{
			devices:    mockDevices,
			nvmlExists: true,
		},
		getClockSpeedFunc: func(uuid string, _ device.Device) (ClockSpeed, error) {
			return ClockSpeed{
				UUID:        uuid,
				GraphicsMHz: 1000,
				MemoryMHz:   2000,
			}, nil
		},
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	result := c.Check()
	data, ok := result.(*checkResult)
	require.True(t, ok)

	// Verify that lastCheckResult was updated
	require.NotNil(t, c.lastCheckResult)
	assert.Len(t, c.lastCheckResult.ClockSpeeds, 1)
	assert.Equal(t, "test-uuid", c.lastCheckResult.ClockSpeeds[0].UUID)
	assert.Equal(t, uint32(1000), c.lastCheckResult.ClockSpeeds[0].GraphicsMHz)
	assert.Equal(t, uint32(2000), c.lastCheckResult.ClockSpeeds[0].MemoryMHz)
	assert.Nil(t, c.lastCheckResult.err)
	assert.Equal(t, data, c.lastCheckResult)

	// Test error case
	testErr := errors.New("test error")
	c = &component{
		ctx: ctx,
		nvmlInstance: &mockNVMLInstance{
			devices:    mockDevices,
			nvmlExists: true,
		},
		getClockSpeedFunc: func(_ string, _ device.Device) (ClockSpeed, error) {
			return ClockSpeed{}, testErr
		},
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	result = c.Check()
	data, ok = result.(*checkResult)
	require.True(t, ok)

	// Verify that lastCheckResult contains the error
	require.NotNil(t, c.lastCheckResult)
	assert.Len(t, c.lastCheckResult.ClockSpeeds, 0)
	assert.Equal(t, testErr, c.lastCheckResult.err)
	assert.Equal(t, data, c.lastCheckResult)
}

// TestComponent_Check_NilNVML tests the Check method with nil NVML instance
func TestComponent_Check_NilNVML(t *testing.T) {
	ctx := context.Background()
	c := &component{
		ctx:          ctx,
		nvmlInstance: nil,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	result := c.Check()
	data, ok := result.(*checkResult)
	require.True(t, ok)

	// Verify health state when NVML is nil
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(t, "NVIDIA NVML instance is nil", data.reason)
	assert.Nil(t, data.err)
}

// TestComponent_Check_NVMLNotLoaded tests the Check method when NVML is not loaded
func TestComponent_Check_NVMLNotLoaded(t *testing.T) {
	ctx := context.Background()
	c := &component{
		ctx: ctx,
		nvmlInstance: &mockNVMLInstance{
			nvmlExists: false,
		},
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	result := c.Check()
	data, ok := result.(*checkResult)
	require.True(t, ok)

	// Verify health state when NVML is not loaded
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(t, "NVIDIA NVML library is not loaded", data.reason)
	assert.Nil(t, data.err)
}

// TestComponent_Check_MultipleDevices tests the Check method with multiple devices
func TestComponent_Check_MultipleDevices(t *testing.T) {
	ctx := context.Background()

	// Create mock devices
	mockNvmlDevice1 := &mock.Device{}
	mockDevice1 := testutil.NewMockDevice(mockNvmlDevice1, "test-arch-1", "test-brand-1", "1.0", "0000:00:00.0")

	mockNvmlDevice2 := &mock.Device{}
	mockDevice2 := testutil.NewMockDevice(mockNvmlDevice2, "test-arch-2", "test-brand-2", "1.0", "0000:00:01.0")

	mockDevices := map[string]device.Device{
		"test-uuid-1": mockDevice1,
		"test-uuid-2": mockDevice2,
	}

	c := &component{
		ctx: ctx,
		nvmlInstance: &mockNVMLInstance{
			devices:    mockDevices,
			nvmlExists: true,
		},
		getClockSpeedFunc: func(uuid string, _ device.Device) (ClockSpeed, error) {
			return ClockSpeed{
				UUID:                   uuid,
				GraphicsMHz:            1000,
				MemoryMHz:              2000,
				ClockGraphicsSupported: true,
				ClockMemorySupported:   true,
			}, nil
		},
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	result := c.Check()
	data, ok := result.(*checkResult)
	require.True(t, ok)

	// Verify that lastCheckResult was updated with both devices
	require.NotNil(t, c.lastCheckResult)
	assert.Len(t, c.lastCheckResult.ClockSpeeds, 2)
	assert.Contains(t, c.lastCheckResult.reason, "2 GPU(s) were checked")
	assert.Nil(t, c.lastCheckResult.err)
	assert.Equal(t, data, c.lastCheckResult)
}

// TestComponent_Check_GPU_Lost tests the Check method when the GPU is lost
func TestComponent_Check_GPU_Lost(t *testing.T) {
	ctx := context.Background()

	mockNvmlDevice := &mock.Device{}
	mockDevice := testutil.NewMockDevice(mockNvmlDevice, "test-arch", "test-brand", "1.0", "0000:00:00.0")

	mockDevices := map[string]device.Device{
		"test-uuid": mockDevice,
	}

	// Test GPU lost error
	c := &component{
		ctx: ctx,
		nvmlInstance: &mockNVMLInstance{
			devices:    mockDevices,
			nvmlExists: true,
		},
		getClockSpeedFunc: func(_ string, _ device.Device) (ClockSpeed, error) {
			return ClockSpeed{}, nvmlerrors.ErrGPULost
		},
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	result := c.Check()
	data, ok := result.(*checkResult)
	require.True(t, ok)

	// Verify that lastCheckResult contains the error
	require.NotNil(t, c.lastCheckResult)
	assert.True(t, errors.Is(c.lastCheckResult.err, nvmlerrors.ErrGPULost))
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, c.lastCheckResult.health)
	assert.Equal(t, nvmlerrors.ErrGPULost.Error(), c.lastCheckResult.reason)
	assert.Equal(t, data, c.lastCheckResult)

	// Verify suggested actions for GPU lost case
	if assert.NotNil(t, data.suggestedActions) {
		assert.Equal(t, nvmlerrors.ErrGPULost.Error(), data.suggestedActions.Description)
		assert.Contains(t, data.suggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
	}

	// Verify suggested actions propagates to health state output
	states := c.LastHealthStates()
	require.Len(t, states, 1)
	assert.NotNil(t, states[0].SuggestedActions)
	assert.Contains(t, states[0].SuggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
}

// TestComponent_Check_GPURequiresResetSuggestedActions tests the Check method when GPU requires reset
func TestComponent_Check_GPURequiresResetSuggestedActions(t *testing.T) {
	ctx := context.Background()

	mockNvmlDevice := &mock.Device{}
	mockDevice := testutil.NewMockDevice(mockNvmlDevice, "test-arch", "test-brand", "1.0", "0000:00:00.0")

	mockDevices := map[string]device.Device{
		"test-uuid": mockDevice,
	}

	c := &component{
		ctx: ctx,
		nvmlInstance: &mockNVMLInstance{
			devices:    mockDevices,
			nvmlExists: true,
		},
		getClockSpeedFunc: func(_ string, _ device.Device) (ClockSpeed, error) {
			return ClockSpeed{}, nvmlerrors.ErrGPURequiresReset
		},
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	result := c.Check()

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
	states := c.LastHealthStates()
	require.Len(t, states, 1)
	assert.NotNil(t, states[0].SuggestedActions)
	assert.Contains(t, states[0].SuggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
}
