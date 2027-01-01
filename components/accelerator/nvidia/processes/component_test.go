// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package processes

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/prometheus/client_golang/prometheus"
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

// Override the metricRunningProcesses for testing
var _ = prometheus.Register(metricRunningProcesses) // This will fail silently if metrics are already registered

// mockNVMLInstance is a mock implementation of nvidianvml.Instance
type mockNVMLInstance struct {
	devicesFunc func() map[string]device.Device
	nvmlExists  bool
}

func (m *mockNVMLInstance) Devices() map[string]device.Device {
	if m.devicesFunc != nil {
		return m.devicesFunc()
	}
	return nil
}

// Override other InstanceV2 methods to return empty values
func (m *mockNVMLInstance) NVMLExists() bool             { return m.nvmlExists }
func (m *mockNVMLInstance) Library() nvmllib.Library     { return nil }
func (m *mockNVMLInstance) ProductName() string          { return "Test GPU" }
func (m *mockNVMLInstance) Architecture() string         { return "" }
func (m *mockNVMLInstance) Brand() string                { return "" }
func (m *mockNVMLInstance) DriverVersion() string        { return "1.0" }
func (m *mockNVMLInstance) DriverMajor() int             { return 1 }
func (m *mockNVMLInstance) CUDAVersion() string          { return "1.0" }
func (m *mockNVMLInstance) FabricManagerSupported() bool { return true }
func (m *mockNVMLInstance) FabricStateSupported() bool   { return false }
func (m *mockNVMLInstance) Capabilities() nvidiaproduct.Capabilities {
	// This fixture does not model capability-gated behavior.
	return nvidiaproduct.Capabilities{}
}
func (m *mockNVMLInstance) GetMemoryErrorManagementCapabilities() nvidiaproduct.MemoryErrorManagementCapabilities {
	return nvidiaproduct.MemoryErrorManagementCapabilities{}
}
func (m *mockNVMLInstance) Shutdown() error { return nil }

func (m *mockNVMLInstance) InitError() error { return nil }

func createMockDevice(uuid string, runningProcs []nvml.ProcessInfo) device.Device {
	mockDevice := &mock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvml.ProcessInfo, nvml.Return) {
			return runningProcs, nvml.SUCCESS
		},
		GetUUIDFunc: func() (string, nvml.Return) {
			return uuid, nvml.SUCCESS
		},
		GetProcessUtilizationFunc: func(_ uint64) ([]nvml.ProcessUtilizationSample, nvml.Return) {
			var samples []nvml.ProcessUtilizationSample
			for _, proc := range runningProcs {
				samples = append(samples, nvml.ProcessUtilizationSample{Pid: proc.Pid, TimeStamp: 123456789, SmUtil: 50, MemUtil: 30})
			}
			return samples, nvml.SUCCESS
		},
	}

	return testutil.NewMockDevice(mockDevice, "test-arch", "test-brand", "test-cuda", "test-pci")
}

func mustComponent(t *testing.T, comp components.Component) *component {
	t.Helper()

	c, ok := comp.(*component)
	require.True(t, ok)
	return c
}

func TestNew(t *testing.T) {
	ctx := context.Background()
	mockInstance := &mockNVMLInstance{nvmlExists: true}

	// Create a mock GPUdInstance with the required fields
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)

	assert.NoError(t, err)
	assert.NotNil(t, comp)
	assert.Equal(t, Name, comp.Name())
}

func TestComponentName(t *testing.T) {
	ctx := context.Background()
	mockInstance := &mockNVMLInstance{nvmlExists: true}

	// Create a mock GPUdInstance with the required fields
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)

	assert.NoError(t, err)
	assert.Equal(t, Name, comp.Name())
}

func TestTags(t *testing.T) {
	ctx := context.Background()
	mockInstance := &mockNVMLInstance{nvmlExists: true}

	// Create a mock GPUdInstance with the required fields
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)
	assert.NoError(t, err)

	expectedTags := []string{
		"accelerator",
		"gpu",
		"nvidia",
		Name,
	}

	tags := comp.Tags()
	assert.Equal(t, expectedTags, tags, "Component tags should match expected values")
	assert.Len(t, tags, 4, "Component should return exactly 4 tags")
}

func TestStartAndClose(t *testing.T) {
	ctx := context.Background()
	mockInstance := &mockNVMLInstance{nvmlExists: true}

	// Create a mock GPUdInstance with the required fields
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)
	assert.NoError(t, err)

	// Test Start method
	err = comp.Start()
	assert.NoError(t, err)

	// Test Close method
	err = comp.Close()
	assert.NoError(t, err)
}

func TestStart_TickerRechecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks atomic.Int32
		instance := &mockNVMLInstance{nvmlExists: true, devicesFunc: func() map[string]device.Device {
			checks.Add(1)
			return nil
		}}
		comp, err := New(&components.GPUdInstance{RootCtx: t.Context(), NVMLInstance: instance})
		require.NoError(t, err)
		defer func() { assert.NoError(t, comp.Close()) }()
		require.NoError(t, comp.Start())
		synctest.Wait()
		require.Equal(t, int32(1), checks.Load())
		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		require.Equal(t, int32(1), checks.Load())
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Equal(t, int32(2), checks.Load())
	})
}

func TestEvents(t *testing.T) {
	ctx := context.Background()
	mockInstance := &mockNVMLInstance{nvmlExists: true}

	// Create a mock GPUdInstance with the required fields
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)
	assert.NoError(t, err)

	events, err := comp.Events(ctx, time.Now())
	assert.NoError(t, err)
	assert.Empty(t, events)
}

func TestCheck(t *testing.T) {
	ctx := context.Background()

	// Create mock devices with running processes
	mockDev1 := createMockDevice("gpu-uuid-1", []nvml.ProcessInfo{
		{Pid: 1234, UsedGpuMemory: 100000000},
	})

	mockDevices := map[string]device.Device{
		"gpu-uuid-1": mockDev1,
	}

	mockInstance := &mockNVMLInstance{
		nvmlExists: true,
		devicesFunc: func() map[string]device.Device {
			return mockDevices
		},
	}

	// Create a mock GPUdInstance with the required fields
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)
	assert.NoError(t, err)

	// Cast to component to access internal Check method
	c := mustComponent(t, comp)

	// Set the getProcessesFunc for testing
	c.getProcessesFunc = func(uuid string, _ device.Device) (Processes, error) {
		return Processes{
			UUID:                                uuid,
			GetComputeRunningProcessesSupported: true,
			RunningProcesses: []Process{
				{
					PID:                1234,
					GPUUsedMemoryBytes: 100000000,
				},
			},
		}, nil
	}

	// Run Check
	result := c.Check()

	// Verify result is correct
	data, ok := result.(*checkResult)
	require.True(t, ok)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(t, 1, len(data.Processes))
}

func TestCheckError(t *testing.T) {
	ctx := context.Background()

	// Create mock devices with no processes
	mockDev1 := createMockDevice("gpu-uuid-1", nil)

	mockDevices := map[string]device.Device{
		"gpu-uuid-1": mockDev1,
	}

	mockInstance := &mockNVMLInstance{
		nvmlExists: true,
		devicesFunc: func() map[string]device.Device {
			return mockDevices
		},
	}

	// Create a mock GPUdInstance with the required fields
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)
	assert.NoError(t, err)

	// Cast to component to access internal methods
	c := mustComponent(t, comp)

	// Create a getProcessesFunc that returns an error
	testErr := errors.New("test error")
	c.getProcessesFunc = func(_ string, _ device.Device) (Processes, error) {
		return Processes{}, testErr
	}

	for i := 1; i < getProcessesErrorConsecutiveThreshold; i++ {
		result := c.Check()

		data, ok := result.(*checkResult)
		require.True(t, ok)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
		assert.Equal(t, testErr, data.err)
		assert.Equal(
			t,
			fmt.Sprintf("error getting processes (detected %d/%d consecutive checks)", i, getProcessesErrorConsecutiveThreshold),
			data.reason,
		)
	}

	// Run Check enough times to cross the consecutive failure threshold.
	result := c.Check()

	// Verify result is correct
	data, ok := result.(*checkResult)
	require.True(t, ok)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health)
	assert.Equal(t, testErr, data.err)
	assert.Equal(
		t,
		fmt.Sprintf("error getting processes (failed continuously for %d checks)", getProcessesErrorConsecutiveThreshold),
		data.reason,
	)
}

func TestCheckErrorCounterResetsAfterSuccess(t *testing.T) {
	ctx := context.Background()

	mockDev1 := createMockDevice("gpu-uuid-1", nil)
	mockDevices := map[string]device.Device{
		"gpu-uuid-1": mockDev1,
	}
	mockInstance := &mockNVMLInstance{
		nvmlExists: true,
		devicesFunc: func() map[string]device.Device {
			return mockDevices
		},
	}

	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)
	assert.NoError(t, err)

	c := mustComponent(t, comp)

	testErr := errors.New("test error")
	shouldFail := true
	c.getProcessesFunc = func(uuid string, _ device.Device) (Processes, error) {
		if shouldFail {
			return Processes{}, testErr
		}
		return Processes{UUID: uuid, GetComputeRunningProcessesSupported: true}, nil
	}

	for i := 1; i <= 2; i++ {
		data := c.Check().(*checkResult)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
		assert.Equal(
			t,
			fmt.Sprintf("error getting processes (detected %d/%d consecutive checks)", i, getProcessesErrorConsecutiveThreshold),
			data.reason,
		)
	}

	shouldFail = false
	data := c.Check().(*checkResult)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(t, "all 1 GPU(s) were checked, no process issue found", data.reason)

	shouldFail = true
	data = c.Check().(*checkResult)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
	assert.Equal(
		t,
		fmt.Sprintf("error getting processes (detected 1/%d consecutive checks)", getProcessesErrorConsecutiveThreshold),
		data.reason,
	)
}

func TestCheckGenericProcessErrorDoesNotMaskLaterCriticalError(t *testing.T) {
	ctx := context.Background()

	mockDev1 := createMockDevice("gpu-uuid-1", nil)
	mockDev2 := createMockDevice("gpu-uuid-2", nil)
	mockDevices := map[string]device.Device{
		"gpu-uuid-1": mockDev1,
		"gpu-uuid-2": mockDev2,
	}
	mockInstance := &mockNVMLInstance{
		nvmlExists: true,
		devicesFunc: func() map[string]device.Device {
			return mockDevices
		},
	}

	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)
	require.NoError(t, err)

	c := mustComponent(t, comp)

	testErr := errors.New("transient process query error")
	var checkedUUIDs []string
	c.getProcessesFunc = func(uuid string, _ device.Device) (Processes, error) {
		checkedUUIDs = append(checkedUUIDs, uuid)
		switch uuid {
		case "gpu-uuid-1":
			return Processes{}, testErr
		case "gpu-uuid-2":
			return Processes{}, nvmlerrors.ErrGPULost
		default:
			require.Failf(t, "unexpected GPU UUID", "uuid=%s", uuid)
			return Processes{}, nil
		}
	}

	result := c.Check()

	data, ok := result.(*checkResult)
	require.True(t, ok)
	assert.Equal(t, []string{"gpu-uuid-1", "gpu-uuid-2"}, checkedUUIDs)
	assert.JSONEq(t, `["gpu-uuid-2"]`, data.HealthStates()[0].ExtraInfo["gpu_uuids"])
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health)
	assert.True(t, errors.Is(data.err, nvmlerrors.ErrGPULost), "error should be nvmlerrors.ErrGPULost")
	assert.Equal(t, nvmlerrors.ErrGPULost.Error(), data.reason)
}

func TestLastHealthStates(t *testing.T) {
	ctx := context.Background()
	mockInstance := &mockNVMLInstance{nvmlExists: true}

	// Create a mock GPUdInstance with the required fields
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)
	assert.NoError(t, err)

	// Cast to component to access internal lastCheckResult
	c := mustComponent(t, comp)

	// At this point, lastCheckResult should be nil
	states := c.LastHealthStates()
	assert.Equal(t, 1, len(states))

	// Default values for nil data
	assert.Equal(t, Name, states[0].Name)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
	assert.Equal(t, "no data yet", states[0].Reason)
}

func TestDataGetLastHealthStates(t *testing.T) {
	// Test healthy data
	healthyData := &checkResult{
		Processes: []Processes{
			{
				UUID: "gpu-uuid-1",
				RunningProcesses: []Process{
					{PID: 1234},
				},
			},
		},
		health: apiv1.HealthStateTypeHealthy,
		reason: "all GPUs healthy",
	}

	states := healthyData.HealthStates()
	assert.Equal(t, 1, len(states))
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)

	// Test unhealthy data
	testErr := errors.New("test error")
	unhealthyData := &checkResult{
		err:    testErr,
		health: apiv1.HealthStateTypeUnhealthy,
		reason: "GPU issue detected",
	}

	states = unhealthyData.HealthStates()
	assert.Equal(t, 1, len(states))
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, states[0].Health)
	assert.Equal(t, testErr.Error(), states[0].Error)
}

func TestDataGetError(t *testing.T) {
	// Test nil data
	var nilData *checkResult
	assert.Equal(t, "", nilData.getError())

	// Test nil error
	noErrorData := &checkResult{}
	assert.Equal(t, "", noErrorData.getError())

	// Test with error
	testErr := errors.New("test error")
	errorData := &checkResult{err: testErr}
	assert.Equal(t, testErr.Error(), errorData.getError())
}

// Test Data.String() method
func TestDataString(t *testing.T) {
	// Test nil data
	var nilData *checkResult
	assert.Equal(t, "", nilData.String())

	// Test empty data
	emptyData := &checkResult{}
	assert.Equal(t, "no data", emptyData.String())

	// Test data with processes
	dataWithProcesses := &checkResult{
		Processes: []Processes{
			{
				UUID: "gpu-uuid-1",
				RunningProcesses: []Process{
					{PID: 1234},
					{PID: 5678},
				},
			},
		},
	}

	result := dataWithProcesses.String()
	assert.Contains(t, result, "gpu-uuid-1")
	assert.Contains(t, result, "2") // Number of processes
}

// Test Data.Summary() method
func TestDataSummary(t *testing.T) {
	// Test nil data
	var nilData *checkResult
	assert.Equal(t, "", nilData.Summary())

	// Test data with reason
	dataWithReason := &checkResult{
		reason: "test reason",
	}
	assert.Equal(t, "test reason", dataWithReason.Summary())
}

// Test Data.HealthState() method
func TestDataHealthState(t *testing.T) {
	// Test nil data
	var nilData *checkResult
	assert.Equal(t, apiv1.HealthStateType(""), nilData.HealthStateType())

	// Test data with health state
	dataWithHealth := &checkResult{
		health: apiv1.HealthStateTypeHealthy,
	}
	assert.Equal(t, apiv1.HealthStateTypeHealthy, dataWithHealth.HealthStateType())

	// Test data with unhealthy state
	dataUnhealthy := &checkResult{
		health: apiv1.HealthStateTypeUnhealthy,
	}
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, dataUnhealthy.HealthStateType())
}

// Test Check edge cases
func TestCheckEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("nil NVML instance", func(t *testing.T) {
		gpudInstance := &components.GPUdInstance{
			RootCtx:      ctx,
			NVMLInstance: nil,
		}

		comp, err := New(gpudInstance)
		assert.NoError(t, err)

		c := mustComponent(t, comp)
		result := c.Check()

		data, ok := result.(*checkResult)
		require.True(t, ok)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
		assert.Equal(t, "NVIDIA NVML instance is nil", data.reason)
	})

	t.Run("NVML not loaded", func(t *testing.T) {
		mockInstance := &mockNVMLInstance{
			nvmlExists: false,
		}

		gpudInstance := &components.GPUdInstance{
			RootCtx:      ctx,
			NVMLInstance: mockInstance,
		}

		comp, err := New(gpudInstance)
		assert.NoError(t, err)

		c := mustComponent(t, comp)
		result := c.Check()

		data, ok := result.(*checkResult)
		require.True(t, ok)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
		assert.Equal(t, "NVIDIA NVML library is not loaded", data.reason)
	})

	t.Run("multiple devices", func(t *testing.T) {
		// Create mock devices with running processes
		mockDev1 := createMockDevice("gpu-uuid-1", []nvml.ProcessInfo{
			{Pid: 1234, UsedGpuMemory: 100000000},
		})
		mockDev2 := createMockDevice("gpu-uuid-2", []nvml.ProcessInfo{
			{Pid: 5678, UsedGpuMemory: 200000000},
			{Pid: 9012, UsedGpuMemory: 300000000},
		})

		mockDevices := map[string]device.Device{
			"gpu-uuid-1": mockDev1,
			"gpu-uuid-2": mockDev2,
		}

		mockInstance := &mockNVMLInstance{
			nvmlExists: true,
			devicesFunc: func() map[string]device.Device {
				return mockDevices
			},
		}

		gpudInstance := &components.GPUdInstance{
			RootCtx:      ctx,
			NVMLInstance: mockInstance,
		}

		comp, err := New(gpudInstance)
		assert.NoError(t, err)

		c := mustComponent(t, comp)

		// Set up the getProcessesFunc to match device UUID
		c.getProcessesFunc = func(uuid string, _ device.Device) (Processes, error) {
			if uuid == "gpu-uuid-1" {
				return Processes{
					UUID:                                uuid,
					GetComputeRunningProcessesSupported: true,
					RunningProcesses: []Process{
						{PID: 1234, GPUUsedMemoryBytes: 100000000},
					},
				}, nil
			}
			return Processes{
				UUID:                                uuid,
				GetComputeRunningProcessesSupported: true,
				RunningProcesses: []Process{
					{PID: 5678, GPUUsedMemoryBytes: 200000000},
					{PID: 9012, GPUUsedMemoryBytes: 300000000},
				},
			}, nil
		}

		result := c.Check()

		data, ok := result.(*checkResult)
		require.True(t, ok)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, data.health)
		assert.Equal(t, 2, len(data.Processes))
		assert.Equal(t, "all 2 GPU(s) were checked, no process issue found", data.reason)
	})
}

func TestCheck_GPULostError(t *testing.T) {
	ctx := context.Background()

	// Create mock devices with no processes
	mockDev1 := createMockDevice("gpu-uuid-1", nil)

	mockDevices := map[string]device.Device{
		"gpu-uuid-1": mockDev1,
	}

	mockInstance := &mockNVMLInstance{
		nvmlExists: true,
		devicesFunc: func() map[string]device.Device {
			return mockDevices
		},
	}

	// Create a mock GPUdInstance with the required fields
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)
	assert.NoError(t, err)

	// Cast to component to access internal methods
	c := mustComponent(t, comp)

	// Create a getProcessesFunc that returns GPU lost error
	c.getProcessesFunc = func(_ string, _ device.Device) (Processes, error) {
		return Processes{}, nvmlerrors.ErrGPULost
	}

	// Run Check
	result := c.Check()

	// Verify result is correct
	data, ok := result.(*checkResult)
	require.True(t, ok)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, data.health)
	assert.True(t, errors.Is(data.err, nvmlerrors.ErrGPULost), "error should be nvmlerrors.ErrGPULost")
	assert.Equal(t, nvmlerrors.ErrGPULost.Error(), data.reason)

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
	assert.JSONEq(t, `["gpu-uuid-1"]`, states[0].ExtraInfo["gpu_uuids"])
}

func TestCheck_GPURequiresResetSuggestedActions(t *testing.T) {
	ctx := context.Background()

	// Create mock devices with no processes
	mockDev1 := createMockDevice("gpu-uuid-1", nil)

	mockDevices := map[string]device.Device{
		"gpu-uuid-1": mockDev1,
	}

	mockInstance := &mockNVMLInstance{
		nvmlExists: true,
		devicesFunc: func() map[string]device.Device {
			return mockDevices
		},
	}

	// Create a mock GPUdInstance with the required fields
	gpudInstance := &components.GPUdInstance{
		RootCtx:      ctx,
		NVMLInstance: mockInstance,
	}

	comp, err := New(gpudInstance)
	assert.NoError(t, err)

	// Cast to component to access internal methods
	c := mustComponent(t, comp)

	// Create a getProcessesFunc that returns GPU requires reset error
	c.getProcessesFunc = func(_ string, _ device.Device) (Processes, error) {
		return Processes{}, nvmlerrors.ErrGPURequiresReset
	}

	// Run Check
	result := c.Check()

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
	states := c.LastHealthStates()
	require.Len(t, states, 1)
	assert.NotNil(t, states[0].SuggestedActions)
	assert.Contains(t, states[0].SuggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
	assert.JSONEq(t, `["gpu-uuid-1"]`, states[0].ExtraInfo["gpu_uuids"])
}
