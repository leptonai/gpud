// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package persistencemode

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/eventstore"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/lib"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/testutil"
	nvidiaproduct "github.com/leptonai/gpud/pkg/nvidia/product"
	"github.com/leptonai/gpud/pkg/sqlite"
)

// mockNVMLInstance implements the nvml.InstanceV2 interface for testing
type mockNVMLInstance struct {
	devicesFunc      func() map[string]device.Device
	nvmlExists       bool
	emptyProductName bool
}

func (m *mockNVMLInstance) Devices() map[string]device.Device {
	if m.devicesFunc != nil {
		return m.devicesFunc()
	}
	return nil
}

func (m *mockNVMLInstance) Capabilities() nvidiaproduct.Capabilities {
	// This fixture does not model capability-gated behavior.
	return nvidiaproduct.Capabilities{}
}

func (m *mockNVMLInstance) GetMemoryErrorManagementCapabilities() nvidiaproduct.MemoryErrorManagementCapabilities {
	return nvidiaproduct.MemoryErrorManagementCapabilities{
		ErrorContainment:     true,
		DynamicPageOfflining: true,
		RowRemapping:         true,
	}
}

func (m *mockNVMLInstance) ProductName() string {
	if m.emptyProductName {
		return ""
	}
	return "NVIDIA Test GPU"
}

func (m *mockNVMLInstance) Architecture() string {
	return ""
}

func (m *mockNVMLInstance) Brand() string {
	return ""
}

func (m *mockNVMLInstance) DriverVersion() string {
	return ""
}

func (m *mockNVMLInstance) DriverMajor() int {
	return 0
}

func (m *mockNVMLInstance) CUDAVersion() string {
	return ""
}

func (m *mockNVMLInstance) FabricManagerSupported() bool {
	return true
}

func (m *mockNVMLInstance) FabricStateSupported() bool {
	return false
}

func (m *mockNVMLInstance) NVMLExists() bool {
	return m.nvmlExists
}

func (m *mockNVMLInstance) Library() lib.Library {
	return nil
}

func (m *mockNVMLInstance) Shutdown() error {
	return nil
}

func (m *mockNVMLInstance) InitError() error {
	return nil
}

// mockComponent creates a component with mocked functions for testing
func mockComponent(
	ctx context.Context,
	devicesFunc func() map[string]device.Device,
	getPersistenceModeFunc func(uuid string, dev device.Device) (PersistenceMode, error),
) components.Component {
	return mockComponentWithBucket(ctx, devicesFunc, getPersistenceModeFunc, nil)
}

// mockComponentWithBucket creates a component with mocked functions and an optional event bucket.
func mockComponentWithBucket(
	ctx context.Context,
	devicesFunc func() map[string]device.Device,
	getPersistenceModeFunc func(uuid string, dev device.Device) (PersistenceMode, error),
	bucket eventstore.Bucket,
) components.Component {
	cctx, cancel := context.WithCancel(ctx)

	mockInstance := &mockNVMLInstance{
		devicesFunc: devicesFunc,
		nvmlExists:  true,
	}

	return &component{
		ctx:                    cctx,
		cancel:                 cancel,
		nvmlInstance:           mockInstance,
		getPersistenceModeFunc: getPersistenceModeFunc,
		getBootElapsedFunc:     bootElapsed,
		eventBucket:            bucket,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}
}

func mustComponent(t *testing.T, c components.Component) *component {
	t.Helper()

	component, ok := c.(*component)
	require.True(t, ok)
	return component
}

// MockPersistenceModeComponentWithNVMLExists creates a component with control over NVMLExists
func MockPersistenceModeComponentWithNVMLExists(
	ctx context.Context,
	devicesFunc func() map[string]device.Device,
	getPersistenceModeFunc func(uuid string, dev device.Device) (PersistenceMode, error),
	nvmlExists bool,
) components.Component {
	cctx, cancel := context.WithCancel(ctx)

	mockInstance := &mockNVMLInstance{
		devicesFunc: devicesFunc,
		nvmlExists:  nvmlExists,
	}

	return &component{
		ctx:                    cctx,
		cancel:                 cancel,
		nvmlInstance:           mockInstance,
		getPersistenceModeFunc: getPersistenceModeFunc,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}
}

func TestNew(t *testing.T) {
	ctx := context.Background()
	mockInstance := &mockNVMLInstance{
		devicesFunc: func() map[string]device.Device { return nil },
	}

	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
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
	assert.NotNil(t, tc.getPersistenceModeFunc, "getPersistenceModeFunc should be set")
}

func TestName(t *testing.T) {
	ctx := context.Background()
	c := mockComponent(ctx, nil, nil)
	assert.Equal(t, Name, c.Name(), "Component name should match")
}

func TestTags(t *testing.T) {
	ctx := context.Background()
	c := mockComponent(ctx, nil, nil)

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

func TestCheck_Success(t *testing.T) {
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

	getDevicesFunc := func() map[string]device.Device {
		return devs
	}

	persistenceMode := PersistenceMode{
		UUID:    uuid,
		Enabled: true,
	}

	getPersistenceModeFunc := func(_ string, _ device.Device) (PersistenceMode, error) {
		return persistenceMode, nil
	}

	component := mustComponent(t, mockComponent(ctx, getDevicesFunc, getPersistenceModeFunc))
	result := component.Check()

	// Verify the data was collected
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health, "data should be marked healthy")
	assert.Equal(t, "all 1 GPU(s) were checked, no persistence mode issue found", data.reason)
	assert.Len(t, data.PersistenceModes, 1)
	assert.Equal(t, persistenceMode, data.PersistenceModes[0])
}

func TestCheck_PersistenceDaemonHoldsDeviceOpen(t *testing.T) {
	ctx := context.Background()
	uuid := "gpu-uuid-daemon-managed"
	mockDev := testutil.NewMockDevice(&mock.Device{}, "test-arch", "test-brand", "test-cuda", "0000:01:00.0")

	c := mustComponent(t, mockComponent(ctx,
		func() map[string]device.Device { return map[string]device.Device{uuid: mockDev} },
		func(_ string, _ device.Device) (PersistenceMode, error) {
			return PersistenceMode{UUID: uuid, BusID: "0000:01:00.0", Supported: true, Enabled: false}, nil
		},
	))
	c.getPersistenceModeFunc = func(_ string, _ device.Device) (PersistenceMode, error) {
		return PersistenceMode{UUID: uuid, BusID: "0000:01:00.0", Supported: true, Enabled: false, minorNumber: 3}, nil
	}
	c.daemonPersistenceModesFunc = func(string) (map[int]bool, error) {
		return map[int]bool{3: true}, nil
	}

	result := c.Check().(*checkResult)
	require.Len(t, result.PersistenceModes, 1)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.health)
	assert.Contains(t, result.reason, "1 GPU(s) verified via nvidia-persistenced")
	assert.True(t, result.PersistenceModes[0].Enabled)
	assert.Equal(t, "nvidia-persistenced", result.PersistenceModes[0].EffectiveStateSource)
	require.NotNil(t, result.PersistenceModes[0].NVMLReportedEnabled)
	assert.False(t, *result.PersistenceModes[0].NVMLReportedEnabled)
	states := result.HealthStates()
	assert.Contains(t, states[0].ExtraInfo["data"], `"nvml_reported_enabled":false`)
	assert.Contains(t, states[0].ExtraInfo["data"], `"effective_state_source":"nvidia-persistenced"`)
}

func TestCheck_PersistenceDaemonDoesNotHoldDeviceOpen(t *testing.T) {
	ctx := context.Background()
	uuid := "gpu-uuid-daemon-disabled"
	mockDev := testutil.NewMockDevice(&mock.Device{}, "test-arch", "test-brand", "test-cuda", "0000:01:00.0")

	c := mustComponent(t, mockComponent(ctx,
		func() map[string]device.Device { return map[string]device.Device{uuid: mockDev} },
		func(_ string, _ device.Device) (PersistenceMode, error) {
			return PersistenceMode{UUID: uuid, BusID: "0000:01:00.0", Supported: true, Enabled: false}, nil
		},
	))
	c.getPersistenceModeFunc = func(_ string, _ device.Device) (PersistenceMode, error) {
		return PersistenceMode{UUID: uuid, BusID: "0000:01:00.0", Supported: true, Enabled: false, minorNumber: 3}, nil
	}
	c.daemonPersistenceModesFunc = func(string) (map[int]bool, error) {
		return map[int]bool{}, nil
	}

	result := c.Check().(*checkResult)
	require.Len(t, result.PersistenceModes, 1)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.health)
	assert.False(t, result.PersistenceModes[0].Enabled)
	assert.Empty(t, result.PersistenceModes[0].EffectiveStateSource)
}

func TestCheck_PersistenceDaemonInspectionFailureRetainsNVMLResult(t *testing.T) {
	ctx := context.Background()
	uuid := "gpu-uuid-zombie-daemon"
	mockDev := testutil.NewMockDevice(&mock.Device{}, "test-arch", "test-brand", "test-cuda", "0000:01:00.0")

	c := mustComponent(t, mockComponent(ctx,
		func() map[string]device.Device { return map[string]device.Device{uuid: mockDev} },
		func(_ string, _ device.Device) (PersistenceMode, error) {
			return PersistenceMode{UUID: uuid, BusID: "0000:01:00.0", Supported: true, Enabled: false}, nil
		},
	))
	c.getPersistenceModeFunc = func(_ string, _ device.Device) (PersistenceMode, error) {
		return PersistenceMode{UUID: uuid, BusID: "0000:01:00.0", Supported: true, Enabled: false, minorNumber: 3}, nil
	}
	c.daemonPersistenceModesFunc = func(string) (map[int]bool, error) {
		return nil, errors.New("proc inspection failed")
	}

	result := c.Check().(*checkResult)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.health)
	assert.False(t, result.PersistenceModes[0].Enabled)
	assert.Empty(t, result.PersistenceModes[0].EffectiveStateSource)
	assert.Nil(t, result.PersistenceModes[0].NVMLReportedEnabled)
}

func TestCheck_UnknownMinorNumberRetainsNVMLResult(t *testing.T) {
	const uuid = "gpu-uuid-unknown-minor"
	c := mustComponent(t, mockComponent(t.Context(),
		func() map[string]device.Device { return map[string]device.Device{uuid: nil} },
		func(_ string, _ device.Device) (PersistenceMode, error) {
			return PersistenceMode{UUID: uuid, Supported: true, minorNumber: -1}, nil
		},
	))
	held := map[int]bool{3: true}
	c.daemonPersistenceModesFunc = func(string) (map[int]bool, error) { return held, nil }
	uptime := time.Minute
	c.getBootElapsedFunc = func() (time.Duration, error) { return uptime, nil }

	result := c.Check().(*checkResult)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.health)
	assert.False(t, result.PersistenceModes[0].Enabled)
	assert.Empty(t, result.PersistenceModes[0].EffectiveStateSource)

	for elapsed := time.Duration(0); elapsed < inspectionDelay; elapsed += checkInterval {
		uptime += checkInterval
		require.Nil(t, c.Check().HealthStates()[0].SuggestedActions)
	}
	// With no GPU handles left open, the missing minor is no longer ambiguous.
	delete(held, 3)
	for elapsed := time.Duration(0); elapsed < inspectionDelay; elapsed += checkInterval {
		require.Nil(t, c.Check().HealthStates()[0].SuggestedActions)
		uptime += checkInterval
	}
	actions := c.Check().HealthStates()[0].SuggestedActions
	require.NotNil(t, actions)
	require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeHardwareInspection}, actions.RepairActions)
}

func TestCheck_PersistenceModeError(t *testing.T) {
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

	getDevicesFunc := func() map[string]device.Device {
		return devs
	}

	errExpected := errors.New("persistence mode error")
	getPersistenceModeFunc := func(_ string, _ device.Device) (PersistenceMode, error) {
		return PersistenceMode{}, errExpected
	}

	component := mustComponent(t, mockComponent(ctx, getDevicesFunc, getPersistenceModeFunc))
	result := component.Check()

	// Verify error handling
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health, "data should be marked unhealthy")
	assert.ErrorIs(t, data.err, errExpected)
	assert.Equal(t, "error getting persistence mode", data.reason)
}

func TestCheck_NoDevices(t *testing.T) {
	ctx := context.Background()

	getDevicesFunc := func() map[string]device.Device {
		return map[string]device.Device{} // Empty map
	}

	component := mustComponent(t, mockComponent(ctx, getDevicesFunc, nil))
	result := component.Check()

	// Verify handling of no devices
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health, "data should be marked healthy")
	assert.Equal(t, "all 0 GPU(s) were checked, no persistence mode issue found", data.reason)
	assert.Empty(t, data.PersistenceModes)
}

func TestCheck_MultipleDevices(t *testing.T) {
	ctx := context.Background()

	uuid1 := "gpu-uuid-123"
	uuid2 := "gpu-uuid-456"

	mockDevice1 := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid1, nvml.SUCCESS
		},
	}
	mockDev1 := testutil.NewMockDevice(mockDevice1, "test-arch", "test-brand", "test-cuda", "test-pci")

	mockDevice2 := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid2, nvml.SUCCESS
		},
	}
	mockDev2 := testutil.NewMockDevice(mockDevice2, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{
		uuid1: mockDev1,
		uuid2: mockDev2,
	}

	getDevicesFunc := func() map[string]device.Device {
		return devs
	}

	getPersistenceModeFunc := func(uuid string, _ device.Device) (PersistenceMode, error) {
		return PersistenceMode{
			UUID:      uuid,
			Enabled:   uuid == uuid1, // First device has persistence mode enabled
			Supported: true,
		}, nil
	}

	component := mustComponent(t, mockComponent(ctx, getDevicesFunc, getPersistenceModeFunc))
	result := component.Check()

	// Verify the data was collected for both devices
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	// This should be unhealthy since one device has persistence mode supported but not enabled
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health, "data should be marked unhealthy")
	assert.Equal(t, "gpu-uuid-456 persistence mode supported but not enabled", data.reason)
	assert.Len(t, data.PersistenceModes, 2)

	// Verify each device's persistence mode status
	var device1Mode, device2Mode PersistenceMode
	for _, mode := range data.PersistenceModes {
		switch mode.UUID {
		case uuid1:
			device1Mode = mode
		case uuid2:
			device2Mode = mode
		}
	}

	assert.Equal(t, uuid1, device1Mode.UUID)
	assert.True(t, device1Mode.Enabled)
	assert.True(t, device1Mode.Supported)

	assert.Equal(t, uuid2, device2Mode.UUID)
	assert.False(t, device2Mode.Enabled)
	assert.True(t, device2Mode.Supported)
}

func TestCheck_NilNVMLInstance(t *testing.T) {
	ctx := context.Background()
	cctx, cancel := context.WithCancel(ctx)

	component := &component{
		ctx:          cctx,
		cancel:       cancel,
		nvmlInstance: nil, // Explicitly set to nil
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	result := component.Check()

	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(t, "NVIDIA NVML instance is nil", data.reason)
}

func TestCheck_NVMLNotExists(t *testing.T) {
	ctx := context.Background()

	component := MockPersistenceModeComponentWithNVMLExists(
		ctx,
		nil,
		nil,
		false, // NVML doesn't exist
	)
	c := mustComponent(t, component)

	result := c.Check()

	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(t, "NVIDIA NVML library is not loaded", data.reason)
}

func TestCheck_NVMLInitializationError(t *testing.T) {
	c, err := New(&components.GPUdInstance{
		RootCtx:      context.Background(),
		NVMLInstance: nvidianvml.NewErrored(errors.New("device handle unavailable")),
	})
	require.NoError(t, err)
	defer func() { assert.NoError(t, c.Close()) }()

	require.True(t, c.IsSupported(), "the scan and health API must include a failed NVML instance")
	result, ok := c.Check().(*checkResult)
	require.True(t, ok)
	wantReason := "NVML initialization error: device handle unavailable"
	wantActions := []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.health)
	assert.Equal(t, wantReason, result.reason)
	require.NotNil(t, result.suggestedActions)
	assert.Equal(t, wantActions, result.suggestedActions.RepairActions)

	states := c.LastHealthStates()
	require.Len(t, states, 1)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, states[0].Health)
	assert.Equal(t, wantReason, states[0].Reason)
	require.NotNil(t, states[0].SuggestedActions)
	assert.Equal(t, wantActions, states[0].SuggestedActions.RepairActions)
}

func TestLastHealthStates_WithData(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, mockComponent(ctx, nil, nil))

	// Set test data
	component.lastMu.Lock()
	component.lastCheckResult = &checkResult{
		PersistenceModes: []PersistenceMode{
			{
				UUID:    "gpu-uuid-123",
				Enabled: true,
			},
		},
		health: apiv1.HealthStateTypeHealthy,
		reason: "all 1 GPU(s) were checked, no persistence mode issue found",
	}
	component.lastMu.Unlock()

	// Get states
	states := component.LastHealthStates()
	assert.Len(t, states, 1)

	state := states[0]
	assert.Equal(t, Name, state.Name)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, state.Health)
	assert.Equal(t, "all 1 GPU(s) were checked, no persistence mode issue found", state.Reason)
	assert.Contains(t, state.ExtraInfo["data"], "gpu-uuid-123")
}

func TestLastHealthStates_WithError(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, mockComponent(ctx, nil, nil))

	// Set test data with error
	component.lastMu.Lock()
	component.lastCheckResult = &checkResult{
		err:    errors.New("test persistence mode error"),
		health: apiv1.HealthStateTypeUnhealthy,
		reason: "error getting persistence mode",
	}
	component.lastMu.Unlock()

	// Get states
	states := component.LastHealthStates()
	assert.Len(t, states, 1)

	state := states[0]
	assert.Equal(t, Name, state.Name)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	assert.Equal(t, "error getting persistence mode", state.Reason)
	assert.Equal(t, "test persistence mode error", state.Error)
}

func TestLastHealthStates_NoData(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, mockComponent(ctx, nil, nil))

	// Don't set any data

	// Get states
	states := component.LastHealthStates()
	assert.Len(t, states, 1)

	state := states[0]
	assert.Equal(t, Name, state.Name)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, state.Health)
	assert.Equal(t, "no data yet", state.Reason)
}

func TestEvents_NoBucket(t *testing.T) {
	ctx := context.Background()
	component := mockComponent(ctx, nil, nil)

	events, err := component.Events(ctx, time.Now())
	assert.NoError(t, err)
	assert.Empty(t, events)
}

func TestEvents_WithBucket(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	bucket, err := store.Bucket(Name)
	require.NoError(t, err)
	defer bucket.Close()

	ctx := context.Background()

	uuid := "gpu-uuid-123"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{uuid: mockDev}

	comp := mustComponent(t, mockComponentWithBucket(
		ctx,
		func() map[string]device.Device { return devs },
		func(_ string, _ device.Device) (PersistenceMode, error) {
			return PersistenceMode{UUID: uuid, BusID: "0000:01:00.0", Supported: true, Enabled: false}, nil
		},
		bucket,
	))

	// Run a check to trigger event insertion
	comp.Check()

	// Query events via the component's Events() method
	events, err := comp.Events(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, EventNamePersistenceModeDisabled, events[0].Name)
	assert.Equal(t, apiv1.EventTypeWarning, events[0].Type)
}

func TestCheck_EventRecordedOnPersistenceModeDisabled(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	bucket, err := store.Bucket(Name)
	require.NoError(t, err)
	defer bucket.Close()

	ctx := context.Background()

	uuid := "gpu-uuid-abc"
	busID := "0000:3b:00.0"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", busID)

	devs := map[string]device.Device{uuid: mockDev}

	comp := mustComponent(t, mockComponentWithBucket(
		ctx,
		func() map[string]device.Device { return devs },
		func(u string, _ device.Device) (PersistenceMode, error) {
			return PersistenceMode{UUID: u, BusID: busID, Supported: true, Enabled: false}, nil
		},
		bucket,
	))

	// First check should insert an event
	result := comp.Check()
	cr, ok := result.(*checkResult)
	require.True(t, ok)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.health)

	events, err := bucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, EventNamePersistenceModeDisabled, events[0].Name)
	assert.Equal(t, uuid, events[0].ExtraInfo[EventKeyDeviceUUID])
	assert.Equal(t, busID, events[0].ExtraInfo[EventKeyDeviceBusID])
	assert.Contains(t, events[0].Message, uuid)
	assert.Contains(t, events[0].Message, busID)
}

type failingEventBucket struct {
	findErr      error
	insertErr    error
	foundEvents  []eventstore.Event
	insertEvents []eventstore.Event
}

func (b *failingEventBucket) Name() string { return Name }
func (b *failingEventBucket) Find(_ context.Context, ev eventstore.Event) (*eventstore.Event, error) {
	b.foundEvents = append(b.foundEvents, ev)
	return nil, b.findErr
}
func (b *failingEventBucket) Insert(_ context.Context, ev eventstore.Event) error {
	b.insertEvents = append(b.insertEvents, ev)
	return b.insertErr
}
func (b *failingEventBucket) Get(context.Context, time.Time) (eventstore.Events, error) {
	return nil, nil
}
func (b *failingEventBucket) Latest(context.Context) (*eventstore.Event, error) {
	return nil, nil
}
func (b *failingEventBucket) Purge(context.Context, int64) (int, error) { return 0, nil }
func (b *failingEventBucket) Close()                                    {}

type bucketErrorStore struct {
	name string
	err  error
}

func (s *bucketErrorStore) Bucket(name string, _ ...eventstore.OpOption) (eventstore.Bucket, error) {
	s.name = name
	return nil, s.err
}

type getErrorBucket struct {
	failingEventBucket
	ctx   context.Context
	since time.Time
	err   error
}

func (b *getErrorBucket) Get(ctx context.Context, since time.Time) (eventstore.Events, error) {
	b.ctx = ctx
	b.since = since
	return nil, b.err
}

func TestNew_EventStoreBucketError(t *testing.T) {
	storeErr := errors.New("bucket creation failed")
	store := &bucketErrorStore{err: storeErr}

	c, err := New(&components.GPUdInstance{RootCtx: context.Background(), EventStore: store})

	assert.Equal(t, Name, store.name)
	assert.Nil(t, c)
	assert.Equal(t, storeErr, err)
}

func TestEvents_BucketGetError(t *testing.T) {
	storeErr := errors.New("event retrieval failed")
	bucket := &getErrorBucket{err: storeErr}
	comp := mockComponentWithBucket(context.Background(), nil, nil, bucket)
	defer func() { assert.NoError(t, comp.Close()) }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	since := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	events, err := comp.Events(ctx, since)

	assert.Same(t, ctx, bucket.ctx)
	assert.Equal(t, since, bucket.since)
	assert.Nil(t, events)
	assert.Equal(t, storeErr, err)
}

func TestCheck_EventStoreErrors(t *testing.T) {
	storeErr := errors.New("event store failure")
	for _, tt := range []struct {
		name       string
		findErr    error
		insertErr  error
		wantInsert bool
	}{
		{name: "find error", findErr: storeErr},
		{name: "insert error", insertErr: storeErr, wantInsert: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const uuid = "gpu-uuid-abc"
			const busID = "0000:3b:00.0"
			now := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
			bucket := &failingEventBucket{findErr: tt.findErr, insertErr: tt.insertErr}
			dev := testutil.NewMockDevice(&mock.Device{}, "test-arch", "test-brand", "test-cuda", busID)
			mode := PersistenceMode{UUID: uuid, BusID: busID, Supported: true, Enabled: false}
			comp := mustComponent(t, mockComponentWithBucket(
				context.Background(),
				func() map[string]device.Device { return map[string]device.Device{uuid: dev} },
				func(string, device.Device) (PersistenceMode, error) { return mode, nil },
				bucket,
			))
			comp.getTimeNowFunc = func() time.Time { return now }
			defer func() { assert.NoError(t, comp.Close()) }()

			result := comp.Check()
			cr, ok := result.(*checkResult)
			require.True(t, ok)
			assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.health)
			assert.Equal(t, "all 1 GPU(s) disabled persistence mode", cr.reason)
			assert.Equal(t, []PersistenceMode{mode}, cr.PersistenceModes)
			assert.NoError(t, cr.err)

			wantEvent := eventstore.Event{
				Component: Name,
				Time:      now,
				Name:      EventNamePersistenceModeDisabled,
				Type:      string(apiv1.EventTypeWarning),
				Message:   "GPU gpu-uuid-abc (0000:3b:00.0) persistence mode is supported but not enabled",
				ExtraInfo: map[string]string{EventKeyDeviceUUID: uuid, EventKeyDeviceBusID: busID},
			}
			assert.Equal(t, []eventstore.Event{wantEvent}, bucket.foundEvents)
			if tt.wantInsert {
				assert.Equal(t, []eventstore.Event{wantEvent}, bucket.insertEvents)
			} else {
				assert.Empty(t, bucket.insertEvents)
			}
		})
	}
}

func TestCheck_EventDeduplication(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	bucket, err := store.Bucket(Name)
	require.NoError(t, err)
	defer bucket.Close()

	ctx := context.Background()

	uuid := "gpu-uuid-dedup"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{uuid: mockDev}

	comp := mustComponent(t, mockComponentWithBucket(
		ctx,
		func() map[string]device.Device { return devs },
		func(u string, _ device.Device) (PersistenceMode, error) {
			return PersistenceMode{UUID: u, BusID: "test-pci", Supported: true, Enabled: false}, nil
		},
		bucket,
	))

	// Run Check multiple times
	comp.Check()
	comp.Check()
	comp.Check()

	// Should still have only 1 event due to dedup
	events, err := bucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Len(t, events, 1, "duplicate events should not be inserted")
}

func TestCheck_NoEventWhenPersistenceModeEnabled(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	bucket, err := store.Bucket(Name)
	require.NoError(t, err)
	defer bucket.Close()

	ctx := context.Background()

	uuid := "gpu-uuid-ok"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{uuid: mockDev}

	comp := mustComponent(t, mockComponentWithBucket(
		ctx,
		func() map[string]device.Device { return devs },
		func(u string, _ device.Device) (PersistenceMode, error) {
			return PersistenceMode{UUID: u, BusID: "test-pci", Supported: true, Enabled: true}, nil
		},
		bucket,
	))

	result := comp.Check()
	cr, ok := result.(*checkResult)
	require.True(t, ok)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)

	// No events should be recorded
	events, err := bucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Empty(t, events, "no events should be recorded when persistence mode is enabled")
}

func TestCheck_MultipleGPUsPartialEvents(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	bucket, err := store.Bucket(Name)
	require.NoError(t, err)
	defer bucket.Close()

	ctx := context.Background()

	uuid1 := "gpu-uuid-enabled"
	uuid2 := "gpu-uuid-disabled"

	mockDevice1 := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid1, nvml.SUCCESS
		},
	}
	mockDev1 := testutil.NewMockDevice(mockDevice1, "test-arch", "test-brand", "test-cuda", "0000:01:00.0")

	mockDevice2 := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid2, nvml.SUCCESS
		},
	}
	mockDev2 := testutil.NewMockDevice(mockDevice2, "test-arch", "test-brand", "test-cuda", "0000:02:00.0")

	devs := map[string]device.Device{uuid1: mockDev1, uuid2: mockDev2}

	comp := mustComponent(t, mockComponentWithBucket(
		ctx,
		func() map[string]device.Device { return devs },
		func(u string, _ device.Device) (PersistenceMode, error) {
			if u == uuid1 {
				return PersistenceMode{UUID: u, BusID: "0000:01:00.0", Supported: true, Enabled: true}, nil
			}
			return PersistenceMode{UUID: u, BusID: "0000:02:00.0", Supported: true, Enabled: false}, nil
		},
		bucket,
	))

	comp.Check()

	// Only the disabled GPU should have an event
	events, err := bucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, events, 1, "only the disabled GPU should generate an event")
	assert.Equal(t, uuid2, events[0].ExtraInfo[EventKeyDeviceUUID])
}

func TestNew_WithEventStore(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	ctx := context.Background()
	mockInstance := &mockNVMLInstance{
		devicesFunc: func() map[string]device.Device { return nil },
	}

	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
		EventStore:   store,
	}

	c, err := New(gpudInstance)
	require.NoError(t, err)
	require.NotNil(t, c)

	tc, ok := c.(*component)
	require.True(t, ok)
	assert.NotNil(t, tc.eventBucket, "eventBucket should be set when EventStore is provided")
}

func TestCheck_NoEventWhenNotSupported(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	bucket, err := store.Bucket(Name)
	require.NoError(t, err)
	defer bucket.Close()

	ctx := context.Background()

	uuid := "gpu-uuid-unsupported"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{uuid: mockDev}

	comp := mustComponent(t, mockComponentWithBucket(
		ctx,
		func() map[string]device.Device { return devs },
		func(u string, _ device.Device) (PersistenceMode, error) {
			// Persistence mode not supported — disabled but not flagged
			return PersistenceMode{UUID: u, BusID: "test-pci", Supported: false, Enabled: false}, nil
		},
		bucket,
	))

	result := comp.Check()
	cr, ok := result.(*checkResult)
	require.True(t, ok)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)

	events, err := bucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Empty(t, events, "no events for unsupported persistence mode")
}

func TestStart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Create mock functions that count calls
	callCount := &atomic.Int32{}
	getDevicesFunc := func() map[string]device.Device {
		callCount.Add(1)
		return map[string]device.Device{}
	}

	component := mockComponent(ctx, getDevicesFunc, nil)

	// Start should be non-blocking
	err := component.Start()
	assert.NoError(t, err)

	// Give the goroutine time to execute Check at least once
	time.Sleep(100 * time.Millisecond)

	// Verify Check was called
	assert.GreaterOrEqual(t, callCount.Load(), int32(1), "Check should have been called at least once")
}

func TestStart_PeriodicCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	checks := make(chan struct{}, 2)
	component := mockComponent(ctx, func() map[string]device.Device {
		select {
		case checks <- struct{}{}:
		default:
		}
		return map[string]device.Device{}
	}, nil)

	require.NoError(t, component.Start())
	timer := time.NewTimer(40 * time.Second)
	defer timer.Stop()
	for i := 1; i <= 2; i++ {
		select {
		case <-checks:
		case <-timer.C:
			t.Fatalf("timed out waiting for check %d", i)
		}
	}
}

func TestCloseBeforeFirstCheck(t *testing.T) {
	c := mustComponent(t, mockComponent(t.Context(), nil, nil))
	require.NoError(t, c.Close())
	result := c.Check()
	require.Equal(t, Name, result.ComponentName())
	require.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	state := result.HealthStates()[0]
	require.Equal(t, result.HealthStateType(), state.Health)
	require.Equal(t, apiv1.NotEvaluated(apiv1.NotEvaluatedNoData), state.Evaluation)
	require.Equal(t, "no data yet", state.Reason)
}

func TestClose(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, mockComponent(ctx, nil, nil))
	last := component.Check()

	require.NoError(t, component.Close())
	require.Same(t, last, component.Check())
	require.NoError(t, component.Close())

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
		contains []string
	}{
		{
			name:     "nil data",
			data:     nil,
			contains: []string{""},
		},
		{
			name:     "empty data",
			data:     &checkResult{},
			contains: []string{"no data"},
		},
		{
			name: "with persistence modes",
			data: &checkResult{
				PersistenceModes: []PersistenceMode{
					{
						UUID:      "gpu-uuid-123",
						BusID:     "0000:01:00.0",
						Enabled:   true,
						Supported: true,
					},
					{
						UUID:      "gpu-uuid-456",
						BusID:     "0000:02:00.0",
						Enabled:   false,
						Supported: true,
					},
				},
			},
			contains: []string{
				"GPU UUID", "GPU BUS ID", "PERSISTENCE MODE ENABLED", "PERSISTENCE MODE SUPPORTED",
				"gpu-uuid-123", "0000:01:00.0", "true", "true",
				"gpu-uuid-456", "0000:02:00.0", "false", "true",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.data.String()
			for _, substr := range tt.contains {
				assert.Contains(t, result, substr)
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
				reason: "test summary reason",
			},
			expected: "test summary reason",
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
			name: "healthy state",
			data: &checkResult{
				health: apiv1.HealthStateTypeHealthy,
			},
			expected: apiv1.HealthStateTypeHealthy,
		},
		{
			name: "unhealthy state",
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

func TestIsSupported(t *testing.T) {
	ctx := context.Background()
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Test with nil NVML instance
	comp := &component{
		ctx:          cctx,
		cancel:       cancel,
		nvmlInstance: nil, // Explicitly nil
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}
	assert.False(t, comp.IsSupported())

	// Test with NVML instance that doesn't exist
	mockNVML := &mockNVMLInstance{
		nvmlExists: false,
	}
	comp.nvmlInstance = mockNVML
	assert.False(t, comp.IsSupported())

	// Test with NVML that exists but has empty product name
	mockNVML = &mockNVMLInstance{
		nvmlExists:       true,
		emptyProductName: true,
	}
	comp.nvmlInstance = mockNVML
	assert.False(t, comp.IsSupported())

	// Test with NVML that exists and has a product name
	mockNVML = &mockNVMLInstance{
		nvmlExists:       true,
		emptyProductName: false,
	}
	comp.nvmlInstance = mockNVML
	assert.True(t, comp.IsSupported())
}

func TestPersistenceModeCheck(t *testing.T) {
	tests := []struct {
		name              string
		persistenceModes  []PersistenceMode
		expectedHealth    apiv1.HealthStateType
		expectedReasonCmp string
	}{
		{
			name: "all GPUs have persistence mode supported and enabled",
			persistenceModes: []PersistenceMode{
				{UUID: "GPU-1", Supported: true, Enabled: true},
				{UUID: "GPU-2", Supported: true, Enabled: true},
			},
			expectedHealth:    apiv1.HealthStateTypeHealthy,
			expectedReasonCmp: "all 2 GPU(s) were checked, no persistence mode issue found",
		},
		{
			name: "some GPUs have persistence mode supported but not enabled",
			persistenceModes: []PersistenceMode{
				{UUID: "GPU-1", Supported: true, Enabled: true},
				{UUID: "GPU-2", Supported: true, Enabled: false},
			},
			expectedHealth:    apiv1.HealthStateTypeUnhealthy,
			expectedReasonCmp: "GPU-2 persistence mode supported but not enabled",
		},
		{
			name: "all GPUs have persistence mode supported but not enabled",
			persistenceModes: []PersistenceMode{
				{UUID: "GPU-1", Supported: true, Enabled: false},
				{UUID: "GPU-2", Supported: true, Enabled: false},
			},
			expectedHealth:    apiv1.HealthStateTypeUnhealthy,
			expectedReasonCmp: "all 2 GPU(s) disabled persistence mode",
		},
		{
			name: "GPU has persistence mode not supported",
			persistenceModes: []PersistenceMode{
				{UUID: "GPU-1", Supported: false, Enabled: false},
			},
			expectedHealth:    apiv1.HealthStateTypeHealthy,
			expectedReasonCmp: "all 1 GPU(s) were checked, no persistence mode issue found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create device map for test
			devs := make(map[string]device.Device)
			for _, pm := range tt.persistenceModes {
				mockDeviceObj := &mock.Device{
					GetUUIDFunc: func() (string, nvml.Return) {
						return pm.UUID, nvml.SUCCESS
					},
				}
				devs[pm.UUID] = testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")
			}

			// Mock NVML instance
			mockNVML := &mockNVMLInstance{
				devicesFunc: func() map[string]device.Device {
					return devs
				},
				nvmlExists: true, // Set this to true to pass the NVML existence check
			}

			// Create component with mocked functions
			c := &component{
				nvmlInstance: mockNVML,
				getPersistenceModeFunc: func(uuid string, _ device.Device) (PersistenceMode, error) {
					for _, pm := range tt.persistenceModes {
						if pm.UUID == uuid {
							return pm, nil
						}
					}
					return PersistenceMode{}, nil
				},
				getTimeNowFunc: func() time.Time {
					return time.Now().UTC()
				},
			}

			resultAny := c.Check()
			result, ok := resultAny.(*checkResult)
			require.True(t, ok)

			// Verify the result
			assert.Equal(t, tt.expectedHealth, result.health)
			assert.Equal(t, tt.expectedReasonCmp, result.reason)
		})
	}
}

func TestComponentName(t *testing.T) {
	result := &checkResult{}
	assert.Equal(t, Name, result.ComponentName())
}

func TestCheck_EmptyProductName(t *testing.T) {
	ctx := context.Background()
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()

	mockNVML := &mockNVMLInstance{
		nvmlExists:       true,
		emptyProductName: true,
	}

	component := &component{
		ctx:          cctx,
		cancel:       cancel,
		nvmlInstance: mockNVML,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	result := component.Check()

	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(t, "NVIDIA NVML is loaded but GPU is not detected (missing product name)", data.reason)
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

	getDevicesFunc := func() map[string]device.Device {
		return devs
	}

	// Use nvmlerrors.ErrGPULost for the error
	getPersistenceModeFunc := func(_ string, _ device.Device) (PersistenceMode, error) {
		return PersistenceMode{}, nvmlerrors.ErrGPULost
	}

	component := mustComponent(t, mockComponent(ctx, getDevicesFunc, getPersistenceModeFunc))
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

func TestCheck_GPURequiresResetSuggestedActions(t *testing.T) {
	ctx := context.Background()

	uuid := "gpu-uuid-123"
	mockDeviceObj := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) { return uuid, nvml.SUCCESS },
	}
	mockDev := testutil.NewMockDevice(mockDeviceObj, "test-arch", "test-brand", "test-cuda", "test-pci")

	devs := map[string]device.Device{
		uuid: mockDev,
	}

	getDevicesFunc := func() map[string]device.Device { return devs }

	// Simulate NVML returning a code whose string is "GPU requires reset"
	originalErrorString := nvml.ErrorString
	nvml.ErrorString = func(ret nvml.Return) string {
		if ret == nvml.Return(5555) {
			return "GPU requires reset"
		}
		return originalErrorString(ret)
	}
	defer func() { nvml.ErrorString = originalErrorString }()

	// Return a Reset-like error via nvml.Return and mapping in GetPersistenceMode
	getPersistenceModeFunc := func(_ string, _ device.Device) (PersistenceMode, error) {
		// Use any API that would surface this return in underlying helper; directly return the mapped error here
		// because the persistence mode component only checks errors.Is on ErrGPURequiresReset
		return PersistenceMode{}, nvmlerrors.ErrGPURequiresReset
	}

	component := mustComponent(t, mockComponent(ctx, getDevicesFunc, getPersistenceModeFunc))
	result := component.Check()

	// Verify check result carries suggested actions
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")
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
