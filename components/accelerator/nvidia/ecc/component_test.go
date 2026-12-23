package ecc

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/lib"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/testutil"
	nvidiaproduct "github.com/leptonai/gpud/pkg/nvidia/product"
)

// mockNVMLInstance implements the nvml.InstanceV2 interface for testing
type mockNVMLInstance struct {
	devicesFunc func() map[string]device.Device
}

func (m *mockNVMLInstance) Devices() map[string]device.Device {
	if m.devicesFunc != nil {
		return m.devicesFunc()
	}
	return nil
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
	return nvidiaproduct.MemoryErrorManagementCapabilities{
		ErrorContainment:     true,
		DynamicPageOfflining: true,
		RowRemapping:         true,
	}
}

func (m *mockNVMLInstance) ProductName() string {
	return "NVIDIA Test GPU"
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

func (m *mockNVMLInstance) NVMLExists() bool {
	return true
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

// mockNvmlInstanceNVMLNotLoaded is a special mock implementation that always returns false for NVMLExists
type mockNvmlInstanceNVMLNotLoaded struct {
	*mockNVMLInstance
}

func (m *mockNvmlInstanceNVMLNotLoaded) NVMLExists() bool {
	return false
}

// MockECCComponent creates a component with mocked functions for testing
func MockECCComponent(
	ctx context.Context,
	devicesFunc func() map[string]device.Device,
	getECCModeEnabledFunc func(uuid string, dev device.Device) (ECCMode, error),
	getECCErrorsFunc func(uuid string, dev device.Device, eccModeEnabledCurrent bool) (ECCErrors, error),
) components.Component {
	cctx, cancel := context.WithCancel(ctx)

	mockInstance := &mockNVMLInstance{
		devicesFunc: devicesFunc,
	}

	return &component{
		ctx:    cctx,
		cancel: cancel,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
		nvmlInstance:          mockInstance,
		getECCModeEnabledFunc: getECCModeEnabledFunc,
		getECCErrorsFunc:      getECCErrorsFunc,
	}
}

func mustComponent(t *testing.T, c components.Component) *component {
	t.Helper()

	tc, ok := c.(*component)
	require.True(t, ok)

	return tc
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
	assert.NotNil(t, tc.getECCModeEnabledFunc, "getECCModeEnabledFunc should be set")
	assert.NotNil(t, tc.getECCErrorsFunc, "getECCErrorsFunc should be set")
}

func TestName(t *testing.T) {
	ctx := context.Background()
	c := MockECCComponent(ctx, nil, nil, nil)
	assert.Equal(t, Name, c.Name(), "Component name should match")
}

func TestTags(t *testing.T) {
	ctx := context.Background()
	c := MockECCComponent(ctx, nil, nil, nil)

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

	eccMode := ECCMode{
		UUID:           uuid,
		EnabledCurrent: true,
		EnabledPending: true,
		Supported:      true,
	}

	getECCModeEnabledFunc := func(_ string, _ device.Device) (ECCMode, error) {
		return eccMode, nil
	}

	eccErrors := ECCErrors{
		UUID: uuid,
		Aggregate: AllECCErrorCounts{
			Total: ECCErrorCounts{
				Corrected:   5,
				Uncorrected: 2,
			},
		},
		Volatile: AllECCErrorCounts{
			Total: ECCErrorCounts{
				Corrected:   3,
				Uncorrected: 1,
			},
		},
		Supported: true,
	}

	getECCErrorsFunc := func(_ string, _ device.Device, _ bool) (ECCErrors, error) {
		return eccErrors, nil
	}

	componentAny := MockECCComponent(ctx, getDevicesFunc, getECCModeEnabledFunc, getECCErrorsFunc)
	component, ok := componentAny.(*component)
	require.True(t, ok)
	result := component.Check()

	// Verify the data was collected
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health, "data should be marked healthy")
	assert.Equal(t, "all 1 GPU(s) were checked, no ECC issue found", data.reason)
	assert.Len(t, data.ECCModes, 1)
	assert.Len(t, data.ECCErrors, 1)
	assert.Equal(t, eccMode, data.ECCModes[0])
	assert.Equal(t, eccErrors, data.ECCErrors[0])
}

func TestCheck_ECCModeError(t *testing.T) {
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

	errExpected := errors.New("ECC mode error")
	getECCModeEnabledFunc := func(_ string, _ device.Device) (ECCMode, error) {
		return ECCMode{}, errExpected
	}

	getECCErrorsFunc := func(_ string, _ device.Device, _ bool) (ECCErrors, error) {
		return ECCErrors{}, nil
	}

	componentAny := MockECCComponent(ctx, getDevicesFunc, getECCModeEnabledFunc, getECCErrorsFunc)
	component, ok := componentAny.(*component)
	require.True(t, ok)
	result := component.Check()

	// Verify error handling
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health, "data should be marked unhealthy")
	assert.Equal(t, errExpected, data.err)
	assert.Equal(t, "error getting ECC mode", data.reason)
}

func TestCheck_ECCErrorsError(t *testing.T) {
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

	eccMode := ECCMode{
		UUID:           uuid,
		EnabledCurrent: true,
		EnabledPending: true,
		Supported:      true,
	}

	getECCModeEnabledFunc := func(_ string, _ device.Device) (ECCMode, error) {
		return eccMode, nil
	}

	errExpected := errors.New("ECC errors error")
	getECCErrorsFunc := func(_ string, _ device.Device, _ bool) (ECCErrors, error) {
		return ECCErrors{}, errExpected
	}

	componentAny := MockECCComponent(ctx, getDevicesFunc, getECCModeEnabledFunc, getECCErrorsFunc)
	component, ok := componentAny.(*component)
	require.True(t, ok)
	result := component.Check()

	// Verify error handling
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health, "data should be marked unhealthy")
	assert.Equal(t, errExpected, data.err)
	assert.Equal(t, "error getting ECC errors", data.reason)
}

func TestCheck_NoDevices(t *testing.T) {
	ctx := context.Background()

	getDevicesFunc := func() map[string]device.Device {
		return map[string]device.Device{} // Empty map
	}

	component := mustComponent(t, MockECCComponent(ctx, getDevicesFunc, nil, nil))
	result := component.Check()

	// Verify handling of no devices
	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	require.NotNil(t, data, "data should not be nil")
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health, "data should be marked healthy")
	assert.Equal(t, "all 0 GPU(s) were checked, no ECC issue found", data.reason)
	assert.Empty(t, data.ECCModes)
	assert.Empty(t, data.ECCErrors)
}

func TestLastHealthStates_WithData(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, MockECCComponent(ctx, nil, nil, nil))

	// Set test data
	component.lastMu.Lock()
	component.lastCheckResult = &checkResult{
		ECCModes: []ECCMode{
			{
				UUID:           "gpu-uuid-123",
				EnabledCurrent: true,
				EnabledPending: true,
				Supported:      true,
			},
		},
		ECCErrors: []ECCErrors{
			{
				UUID: "gpu-uuid-123",
				Aggregate: AllECCErrorCounts{
					Total: ECCErrorCounts{
						Corrected:   5,
						Uncorrected: 2,
					},
				},
				Supported: true,
			},
		},
		health: apiv1.HealthStateTypeHealthy,
		reason: "all 1 GPU(s) were checked, no ECC issue found",
	}
	component.lastMu.Unlock()

	// Get states
	states := component.LastHealthStates()
	assert.Len(t, states, 1)

	state := states[0]
	assert.Equal(t, Name, state.Name)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, state.Health)
	assert.Equal(t, "all 1 GPU(s) were checked, no ECC issue found", state.Reason)
	assert.Contains(t, state.ExtraInfo["data"], "gpu-uuid-123")
}

func TestLastHealthStates_WithError(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, MockECCComponent(ctx, nil, nil, nil))

	// Set test data with error
	component.lastMu.Lock()
	component.lastCheckResult = &checkResult{
		err:    errors.New("test ECC error"),
		health: apiv1.HealthStateTypeUnhealthy,
		reason: "error getting ECC mode",
	}
	component.lastMu.Unlock()

	// Get states
	states := component.LastHealthStates()
	assert.Len(t, states, 1)

	state := states[0]
	assert.Equal(t, Name, state.Name)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	assert.Equal(t, "error getting ECC mode", state.Reason)
	assert.Equal(t, "test ECC error", state.Error)
}

func TestLastHealthStates_NoData(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, MockECCComponent(ctx, nil, nil, nil))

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
	component := MockECCComponent(ctx, nil, nil, nil)

	events, err := component.Events(ctx, time.Now())
	assert.NoError(t, err)
	assert.Empty(t, events)
}

func TestStart(t *testing.T) {
	ctx := t.Context()

	// Create mock functions that count calls
	callCount := &atomic.Int32{}
	getDevicesFunc := func() map[string]device.Device {
		callCount.Add(1)
		return map[string]device.Device{}
	}

	component := MockECCComponent(ctx, getDevicesFunc, nil, nil)

	// Start should be non-blocking
	err := component.Start()
	assert.NoError(t, err)

	// Give the goroutine time to execute Check at least once
	time.Sleep(100 * time.Millisecond)

	// Verify Check was called
	assert.GreaterOrEqual(t, callCount.Load(), int32(1), "Check should have been called at least once")
}

func TestECCStartPeriodicCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks atomic.Int32
		getDevices := func() map[string]device.Device {
			checks.Add(1)
			return nil
		}
		component := MockECCComponent(t.Context(), getDevices, nil, nil)
		t.Cleanup(func() { assert.NoError(t, component.Close()) })
		require.NoError(t, component.Start())

		synctest.Wait()
		require.Equal(t, int32(1), checks.Load(), "Start should check immediately")
		states := component.LastHealthStates()
		require.Len(t, states, 1)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)

		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		require.Equal(t, int32(1), checks.Load(), "no repeat check before one minute")

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Equal(t, int32(2), checks.Load(), "repeat check at one minute")
	})
}

func TestClose(t *testing.T) {
	ctx := context.Background()
	component := mustComponent(t, MockECCComponent(ctx, nil, nil, nil))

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
		contains []string
	}{
		{
			name:     "nil data",
			data:     nil,
			expected: "",
		},
		{
			name:     "empty data",
			data:     &checkResult{},
			expected: "no data",
		},
		{
			name: "with data",
			data: &checkResult{
				ECCModes: []ECCMode{
					{
						UUID:           "gpu-uuid-123",
						EnabledCurrent: true,
						EnabledPending: false,
						Supported:      true,
					},
				},
				ECCErrors: []ECCErrors{
					{
						UUID: "gpu-uuid-123",
						Aggregate: AllECCErrorCounts{
							Total: ECCErrorCounts{
								Corrected:   10,
								Uncorrected: 5,
							},
						},
						Volatile: AllECCErrorCounts{
							Total: ECCErrorCounts{
								Corrected:   3,
								Uncorrected: 1,
							},
						},
					},
				},
			},
			contains: []string{
				"GPU UUID",
				"ENABLED CURRENT",
				"ENABLED PENDING",
				"SUPPORTED",
				"gpu-uuid-123",
				"AGGREGATE TOTAL CORRECTED",
				"AGGREGATE TOTAL UNCORRECTED",
				"VOLATILE TOTAL CORRECTED",
				"VOLATILE TOTAL UNCORRECTED",
				"10", "5", "3", "1",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.data.String()
			if tt.expected != "" {
				assert.Equal(t, tt.expected, got)
			}
			for _, str := range tt.contains {
				assert.Contains(t, got, str)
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

func TestCheck_NilNvmlInstance(t *testing.T) {
	ctx := context.Background()

	// Create component with nil NVML instance
	cctx, cancel := context.WithCancel(ctx)
	component := &component{
		ctx:    cctx,
		cancel: cancel,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
		nvmlInstance:          nil,
		getECCModeEnabledFunc: nil,
		getECCErrorsFunc:      nil,
	}

	result := component.Check()

	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(t, "NVIDIA NVML instance is nil", data.reason)
}

func TestCheck_NvmlNotLoaded(t *testing.T) {
	ctx := context.Background()

	// Create base mock instance
	baseMock := &mockNVMLInstance{
		devicesFunc: func() map[string]device.Device { return nil },
	}

	// Wrap it with our special mock that overrides NVMLExists
	mockInstance := &mockNvmlInstanceNVMLNotLoaded{
		mockNVMLInstance: baseMock,
	}

	cctx, cancel := context.WithCancel(ctx)
	component := &component{
		ctx:    cctx,
		cancel: cancel,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
		nvmlInstance:          mockInstance,
		getECCModeEnabledFunc: nil,
		getECCErrorsFunc:      nil,
	}

	result := component.Check()

	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(t, "NVIDIA NVML library is not loaded", data.reason)
}

func TestCheck_MultipleDevices(t *testing.T) {
	ctx := context.Background()

	uuid1 := "gpu-uuid-123"
	uuid2 := "gpu-uuid-456"

	mockDeviceObj1 := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid1, nvml.SUCCESS
		},
	}
	mockDev1 := testutil.NewMockDevice(mockDeviceObj1, "test-arch1", "test-brand1", "test-cuda1", "test-pci1")

	mockDeviceObj2 := &mock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid2, nvml.SUCCESS
		},
	}
	mockDev2 := testutil.NewMockDevice(mockDeviceObj2, "test-arch2", "test-brand2", "test-cuda2", "test-pci2")

	devs := map[string]device.Device{
		uuid1: mockDev1,
		uuid2: mockDev2,
	}

	getDevicesFunc := func() map[string]device.Device {
		return devs
	}

	getECCModeEnabledFunc := func(uuid string, _ device.Device) (ECCMode, error) {
		return ECCMode{
			UUID:           uuid,
			EnabledCurrent: true,
			EnabledPending: true,
			Supported:      true,
		}, nil
	}

	getECCErrorsFunc := func(uuid string, _ device.Device, _ bool) (ECCErrors, error) {
		return ECCErrors{
			UUID: uuid,
			Aggregate: AllECCErrorCounts{
				Total: ECCErrorCounts{
					Corrected:   5,
					Uncorrected: 2,
				},
			},
			Volatile: AllECCErrorCounts{
				Total: ECCErrorCounts{
					Corrected:   3,
					Uncorrected: 1,
				},
			},
			Supported: true,
		}, nil
	}

	component := mustComponent(t, MockECCComponent(ctx, getDevicesFunc, getECCModeEnabledFunc, getECCErrorsFunc))
	result := component.Check()

	data, ok := result.(*checkResult)
	require.True(t, ok, "result should be of type *checkResult")

	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(t, "all 2 GPU(s) were checked, no ECC issue found", data.reason)
	assert.Len(t, data.ECCModes, 2)
	assert.Len(t, data.ECCErrors, 2)

	// Check that data for both GPUs was collected
	uuids := []string{data.ECCModes[0].UUID, data.ECCModes[1].UUID}
	assert.Contains(t, uuids, uuid1)
	assert.Contains(t, uuids, uuid2)
}

// TestCheck_GPULostError tests the error handling when GPU is lost during check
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

	// Test ECC mode function returning GPU lost error
	t.Run("GPU lost in ECC mode check", func(t *testing.T) {
		getDevicesFunc := func() map[string]device.Device {
			return devs
		}

		getECCModeEnabledFunc := func(_ string, _ device.Device) (ECCMode, error) {
			return ECCMode{}, nvmlerrors.ErrGPULost
		}

		getECCErrorsFunc := func(_ string, _ device.Device, _ bool) (ECCErrors, error) {
			return ECCErrors{}, nil
		}

		component := mustComponent(t, MockECCComponent(ctx, getDevicesFunc, getECCModeEnabledFunc, getECCErrorsFunc))
		result := component.Check()

		data, ok := result.(*checkResult)
		require.True(t, ok, "result should be of type *checkResult")

		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health, "data should be marked unhealthy")
		assert.True(t, errors.Is(data.err, nvmlerrors.ErrGPULost), "error should be ErrGPULost")
		assert.Equal(t, nvmlerrors.ErrGPULost.Error(), data.reason)

		// Verify suggested actions for GPU lost case
		if assert.NotNil(t, data.suggestedActions) {
			assert.Equal(t, nvmlerrors.ErrGPULost.Error(), data.suggestedActions.Description)
			assert.Contains(t, data.suggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
		}
	})

	// Test ECC errors function returning GPU lost error
	t.Run("GPU lost in ECC errors check", func(t *testing.T) {
		getDevicesFunc := func() map[string]device.Device {
			return devs
		}

		getECCModeEnabledFunc := func(uuid string, _ device.Device) (ECCMode, error) {
			return ECCMode{
				UUID:           uuid,
				EnabledCurrent: true,
				EnabledPending: true,
				Supported:      true,
			}, nil
		}

		getECCErrorsFunc := func(_ string, _ device.Device, _ bool) (ECCErrors, error) {
			return ECCErrors{}, nvmlerrors.ErrGPULost
		}

		component := mustComponent(t, MockECCComponent(ctx, getDevicesFunc, getECCModeEnabledFunc, getECCErrorsFunc))
		result := component.Check()

		data, ok := result.(*checkResult)
		require.True(t, ok, "result should be of type *checkResult")

		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health, "data should be marked unhealthy")
		assert.True(t, errors.Is(data.err, nvmlerrors.ErrGPULost), "error should be ErrGPULost")
		assert.Equal(t, nvmlerrors.ErrGPULost.Error(), data.reason)

		// Verify suggested actions for GPU lost case
		if assert.NotNil(t, data.suggestedActions) {
			assert.Equal(t, nvmlerrors.ErrGPULost.Error(), data.suggestedActions.Description)
			assert.Contains(t, data.suggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
		}
	})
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

	t.Run("GPU requires reset in ECC mode check", func(t *testing.T) {
		getDevicesFunc := func() map[string]device.Device {
			return devs
		}

		getECCModeEnabledFunc := func(_ string, _ device.Device) (ECCMode, error) {
			return ECCMode{}, nvmlerrors.ErrGPURequiresReset
		}

		getECCErrorsFunc := func(_ string, _ device.Device, _ bool) (ECCErrors, error) {
			return ECCErrors{}, nil
		}

		component := mustComponent(t, MockECCComponent(ctx, getDevicesFunc, getECCModeEnabledFunc, getECCErrorsFunc))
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
	})

	t.Run("GPU requires reset in ECC errors check", func(t *testing.T) {
		getDevicesFunc := func() map[string]device.Device {
			return devs
		}

		getECCModeEnabledFunc := func(uuid string, _ device.Device) (ECCMode, error) {
			return ECCMode{
				UUID:           uuid,
				EnabledCurrent: true,
				EnabledPending: true,
				Supported:      true,
			}, nil
		}

		getECCErrorsFunc := func(_ string, _ device.Device, _ bool) (ECCErrors, error) {
			return ECCErrors{}, nvmlerrors.ErrGPURequiresReset
		}

		component := mustComponent(t, MockECCComponent(ctx, getDevicesFunc, getECCModeEnabledFunc, getECCErrorsFunc))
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
	})
}

func TestCheck_UnsupportedReadings(t *testing.T) {
	for _, tt := range []struct {
		name            string
		modeSupported   bool
		errorsSupported bool
	}{
		{name: "mode", modeSupported: false, errorsSupported: true},
		{name: "errors", modeSupported: true, errorsSupported: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			uuid := "gpu-unsupported-" + tt.name
			dev := testutil.NewMockDevice(&mock.Device{}, "test-arch", "test-brand", "test-cuda", "test-pci")
			modeCalls, errorCalls := 0, 0
			c := MockECCComponent(t.Context(),
				func() map[string]device.Device { return map[string]device.Device{uuid: dev} },
				func(gotUUID string, gotDev device.Device) (ECCMode, error) {
					modeCalls++
					assert.Equal(t, uuid, gotUUID)
					assert.Equal(t, dev, gotDev)
					return ECCMode{UUID: uuid, EnabledCurrent: true, Supported: tt.modeSupported}, nil
				},
				func(gotUUID string, gotDev device.Device, enabled bool) (ECCErrors, error) {
					errorCalls++
					assert.Equal(t, uuid, gotUUID)
					assert.Equal(t, dev, gotDev)
					assert.True(t, enabled)
					return ECCErrors{UUID: uuid, Supported: tt.errorsSupported}, nil
				},
			)
			t.Cleanup(func() { assert.NoError(t, c.Close()) })
			result, ok := c.Check().(*checkResult)
			require.True(t, ok)
			require.NotNil(t, result.Evaluated)
			assert.False(t, *result.Evaluated)
			assert.Equal(t, apiv1.NotEvaluatedUnsupported, result.NotEvaluatedReason)
			assert.NoError(t, result.err)
			assert.Equal(t, 1, modeCalls)
			assert.Equal(t, 1, errorCalls)
		})
	}
}
