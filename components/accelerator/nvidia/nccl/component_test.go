// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nccl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	nvmllib "github.com/leptonai/gpud/pkg/nvidia/nvml/lib"
	nvidiaproduct "github.com/leptonai/gpud/pkg/nvidia/product"
)

// mockEventBucket implements a mock for eventstore.Bucket
type mockEventBucket struct {
	mock.Mock
}

func (m *mockEventBucket) Name() string {
	args := m.Called()
	return args.String(0)
}

func (m *mockEventBucket) Insert(ctx context.Context, event eventstore.Event) error {
	args := m.Called(ctx, event)
	return args.Error(0)
}

func (m *mockEventBucket) Find(ctx context.Context, event eventstore.Event) (*eventstore.Event, error) {
	args := m.Called(ctx, event)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	result, ok := args.Get(0).(*eventstore.Event)
	if !ok {
		return nil, fmt.Errorf("unexpected event type %T", args.Get(0))
	}
	return result, args.Error(1)
}

func (m *mockEventBucket) Get(ctx context.Context, since time.Time) (eventstore.Events, error) {
	args := m.Called(ctx, since)
	result, ok := args.Get(0).(eventstore.Events)
	if !ok {
		return nil, fmt.Errorf("unexpected events type %T", args.Get(0))
	}
	return result, args.Error(1)
}

func (m *mockEventBucket) Latest(ctx context.Context) (*eventstore.Event, error) {
	args := m.Called(ctx)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	result, ok := args.Get(0).(*eventstore.Event)
	if !ok {
		return nil, fmt.Errorf("unexpected latest event type %T", args.Get(0))
	}
	return result, args.Error(1)
}

func (m *mockEventBucket) Purge(ctx context.Context, beforeTimestamp int64) (int, error) {
	args := m.Called(ctx, beforeTimestamp)
	return args.Int(0), args.Error(1)
}

func (m *mockEventBucket) Close() {
	m.Called()
}

// MockEventStore implements a mock for eventstore.Store
type MockEventStore struct {
	mock.Mock
}

func (m *MockEventStore) Bucket(name string, _ ...eventstore.OpOption) (eventstore.Bucket, error) {
	args := m.Called(name)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	result, ok := args.Get(0).(eventstore.Bucket)
	if !ok {
		return nil, fmt.Errorf("unexpected bucket type %T", args.Get(0))
	}
	return result, args.Error(1)
}

// Complete implementation of nvidianvml.Instance for testing
type mockNVMLInstance struct {
	mock.Mock
}

func (m *mockNVMLInstance) NVMLExists() bool {
	args := m.Called()
	return args.Bool(0)
}

func (m *mockNVMLInstance) Library() nvmllib.Library {
	args := m.Called()
	if args.Get(0) == nil {
		return nil
	}
	result, ok := args.Get(0).(nvmllib.Library)
	if !ok {
		return nil
	}
	return result
}

func (m *mockNVMLInstance) Devices() map[string]device.Device {
	args := m.Called()
	result, ok := args.Get(0).(map[string]device.Device)
	if !ok {
		return nil
	}
	return result
}

func (m *mockNVMLInstance) ProductName() string {
	args := m.Called()
	return args.String(0)
}

func (m *mockNVMLInstance) Architecture() string {
	args := m.Called()
	return args.String(0)
}

func (m *mockNVMLInstance) Brand() string {
	args := m.Called()
	return args.String(0)
}

func (m *mockNVMLInstance) DriverVersion() string {
	args := m.Called()
	return args.String(0)
}

func (m *mockNVMLInstance) DriverMajor() int {
	args := m.Called()
	return args.Int(0)
}

func (m *mockNVMLInstance) CUDAVersion() string {
	args := m.Called()
	return args.String(0)
}

func (m *mockNVMLInstance) FabricManagerSupported() bool {
	args := m.Called()
	return args.Bool(0)
}

func (m *mockNVMLInstance) FabricStateSupported() bool {
	args := m.Called()
	return args.Bool(0)
}

func (m *mockNVMLInstance) Capabilities() nvidiaproduct.Capabilities {
	// This fixture does not model capability-gated behavior.
	return nvidiaproduct.Capabilities{}
}

func (m *mockNVMLInstance) GetMemoryErrorManagementCapabilities() nvidiaproduct.MemoryErrorManagementCapabilities {
	args := m.Called()
	result, ok := args.Get(0).(nvidiaproduct.MemoryErrorManagementCapabilities)
	if !ok {
		return nvidiaproduct.MemoryErrorManagementCapabilities{}
	}
	return result
}

func (m *mockNVMLInstance) Shutdown() error {
	args := m.Called()
	return args.Error(0)
}

func (m *mockNVMLInstance) InitError() error {
	args := m.Called()
	return args.Error(0)
}

// TestCheck tests the Check method in various scenarios
func TestCheck(t *testing.T) {
	t.Parallel()

	t.Run("nvml initialization error", func(t *testing.T) {
		initErr := fmt.Errorf("device handle unavailable")
		mockNvml := new(mockNVMLInstance)
		mockNvml.On("NVMLExists").Return(true)
		mockNvml.On("InitError").Return(initErr)

		comp := &component{
			nvmlInstance: mockNvml,
			readAllKmsg: func(context.Context) ([]kmsg.Message, error) {
				t.Fatal("kmsg reader called after NVML initialization error")
				return nil, nil
			},
		}
		result, ok := comp.Check().(*checkResult)
		require.True(t, ok)
		assert.Equal(t, Name, result.ComponentName())
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.HealthStateType())
		assert.Contains(t, result.Summary(), initErr.Error())
		require.NotNil(t, result.suggestedActions)
		assert.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, result.suggestedActions.RepairActions)
		require.Equal(t, result.suggestedActions, result.HealthStates()[0].SuggestedActions)
		mockNvml.AssertExpectations(t)
	})

	t.Run("nil nvmlInstance", func(t *testing.T) {
		comp := &component{
			nvmlInstance: nil,
		}
		result := comp.Check()
		assert.NotNil(t, result)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
		assert.Contains(t, result.Summary(), "NVIDIA NVML instance is nil")
	})

	t.Run("nvml exists but no product name", func(t *testing.T) {
		mockNvml := new(mockNVMLInstance)
		mockNvml.On("NVMLExists").Return(true)
		mockNvml.On("InitError").Return(nil)
		mockNvml.On("ProductName").Return("")

		comp := &component{
			nvmlInstance: mockNvml,
		}
		result := comp.Check()
		assert.NotNil(t, result)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
		assert.Contains(t, result.Summary(), "NVIDIA NVML is loaded but GPU is not detected")
	})

	t.Run("nvml does not exist", func(t *testing.T) {
		mockNvml := new(mockNVMLInstance)
		mockNvml.On("NVMLExists").Return(false)

		comp := &component{
			nvmlInstance: mockNvml,
		}
		result := comp.Check()
		assert.NotNil(t, result)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
		assert.Contains(t, result.Summary(), "NVIDIA NVML library is not loaded")
	})

	t.Run("nil readAllKmsg", func(t *testing.T) {
		mockNvml := new(mockNVMLInstance)
		mockNvml.On("NVMLExists").Return(true)
		mockNvml.On("InitError").Return(nil)
		mockNvml.On("ProductName").Return("Test GPU")
		mockNvml.On("Devices").Return(map[string]device.Device{})
		mockNvml.On("GetMemoryErrorManagementCapabilities").Return(nvidiaproduct.MemoryErrorManagementCapabilities{})

		comp := &component{
			nvmlInstance: mockNvml,
			readAllKmsg:  nil,
		}
		result := comp.Check()
		assert.NotNil(t, result)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
		assert.Contains(t, result.Summary(), "kmsg reader is not set")
	})

	t.Run("readAllKmsg returns error", func(t *testing.T) {
		mockNvml := new(mockNVMLInstance)
		mockNvml.On("NVMLExists").Return(true)
		mockNvml.On("InitError").Return(nil)
		mockNvml.On("ProductName").Return("Test GPU")
		mockNvml.On("Devices").Return(map[string]device.Device{})
		mockNvml.On("GetMemoryErrorManagementCapabilities").Return(nvidiaproduct.MemoryErrorManagementCapabilities{})

		mockReadAllKmsg := func(_ context.Context) ([]kmsg.Message, error) {
			return []kmsg.Message{{Message: "segfault at 123 in libnccl.so.2"}}, assert.AnError
		}

		comp := &component{
			ctx:          context.Background(),
			nvmlInstance: mockNvml,
			readAllKmsg:  mockReadAllKmsg,
		}
		result := comp.Check()
		assert.Len(t, result.(*checkResult).MatchedKmsgs, 1)
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.HealthStateType())
		assert.Contains(t, result.Summary(), "failed to read kmsg")
	})

	t.Run("no matching messages", func(t *testing.T) {
		mockNvml := new(mockNVMLInstance)
		mockNvml.On("NVMLExists").Return(true)
		mockNvml.On("InitError").Return(nil)
		mockNvml.On("ProductName").Return("Test GPU")
		mockNvml.On("Devices").Return(map[string]device.Device{})
		mockNvml.On("GetMemoryErrorManagementCapabilities").Return(nvidiaproduct.MemoryErrorManagementCapabilities{})

		mockReadAllKmsg := func(_ context.Context) ([]kmsg.Message, error) {
			return []kmsg.Message{
				{
					Message: "non-matching message",
				},
			}, nil
		}

		comp := &component{
			ctx:          context.Background(),
			nvmlInstance: mockNvml,
			readAllKmsg:  mockReadAllKmsg,
		}
		result := comp.Check()
		assert.NotNil(t, result)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
		assert.Contains(t, result.Summary(), "scanned kmsg(s)")
	})

	t.Run("with matching messages", func(t *testing.T) {
		mockNvml := new(mockNVMLInstance)
		mockNvml.On("NVMLExists").Return(true)
		mockNvml.On("InitError").Return(nil)
		mockNvml.On("ProductName").Return("Test GPU")
		mockNvml.On("Devices").Return(map[string]device.Device{})
		mockNvml.On("GetMemoryErrorManagementCapabilities").Return(nvidiaproduct.MemoryErrorManagementCapabilities{})

		mockReadAllKmsg := func(_ context.Context) ([]kmsg.Message, error) {
			return []kmsg.Message{
				{
					Message: "non-matching message",
				},
				{
					Message: "segfault at 123 in libnccl.so.2",
				},
			}, nil
		}

		comp := &component{
			ctx:          context.Background(),
			nvmlInstance: mockNvml,
			readAllKmsg:  mockReadAllKmsg,
		}
		result := comp.Check()
		assert.NotNil(t, result)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
		assert.Contains(t, result.Summary(), "scanned kmsg(s)")

		data, ok := result.(*checkResult)
		assert.True(t, ok)
		assert.Len(t, data.MatchedKmsgs, 1)
		assert.Equal(t, "segfault at 123 in libnccl.so.2", data.MatchedKmsgs[0].Message)
	})
}

// TestDataMethods tests the methods of the Data struct
func TestDataMethods(t *testing.T) {
	t.Parallel()

	t.Run("nil data", func(t *testing.T) {
		var cr *checkResult
		assert.Equal(t, "", cr.String())
		assert.Equal(t, "", cr.Summary())
		assert.Equal(t, apiv1.HealthStateType(""), cr.HealthStateType())
		assert.Equal(t, "", cr.getError())

		states := cr.HealthStates()
		require.Len(t, states, 1)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
		assert.Equal(t, "no data yet", states[0].Reason)
	})

	t.Run("empty data", func(t *testing.T) {
		cr := &checkResult{
			health: apiv1.HealthStateTypeHealthy,
			reason: "test reason",
		}
		assert.Equal(t, "matched 0 kmsg(s)", cr.String())
		assert.Equal(t, "test reason", cr.Summary())
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
		assert.Equal(t, "", cr.getError())

		states := cr.HealthStates()
		require.Len(t, states, 1)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
		assert.Equal(t, "test reason", states[0].Reason)
	})

	t.Run("data with matched kmsg(s)", func(t *testing.T) {
		cr := &checkResult{
			MatchedKmsgs: []kmsg.Message{
				{Message: "test message 1"},
				{Message: "test message 2"},
			},
			health: apiv1.HealthStateTypeUnhealthy,
			reason: "matched kmsg(s)",
			err:    assert.AnError,
		}
		assert.Equal(t, "matched 2 kmsg(s)", cr.String())
		assert.Equal(t, "matched kmsg(s)", cr.Summary())
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
		assert.Equal(t, assert.AnError.Error(), cr.getError())

		states := cr.HealthStates()
		require.Len(t, states, 1)
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, states[0].Health)
		assert.Equal(t, "matched kmsg(s)", states[0].Reason)
		assert.Equal(t, assert.AnError.Error(), states[0].Error)
	})
}

func TestComponentName(t *testing.T) {
	t.Parallel()

	comp := &component{}
	assert.Equal(t, Name, comp.Name())
}

func TestComponentStart(t *testing.T) {
	t.Parallel()

	comp := &component{}
	err := comp.Start()
	assert.NoError(t, err)
}

func TestComponentStates(t *testing.T) {
	t.Parallel()

	comp := &component{}

	states := comp.LastHealthStates()
	assert.Len(t, states, 1)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
	assert.Equal(t, "no issue", states[0].Reason)
}

func TestComponentEvents(t *testing.T) {
	t.Parallel()

	// Create mock event bucket
	mockEventBucket := new(mockEventBucket)
	testTime := time.Now()
	testEvents := eventstore.Events{
		{
			Time:    testTime,
			Name:    "test-nccl-error",
			Type:    "Warning",
			Message: "This is a test NCCL error",
		},
	}

	mockEventBucket.On("Get", mock.Anything, mock.Anything).Return(testEvents, nil)
	mockEventBucket.On("Close").Return()

	comp := &component{
		eventBucket: mockEventBucket,
	}

	// Call Events
	ctx := context.Background()
	since := time.Now().Add(-1 * time.Hour)
	events, err := comp.Events(ctx, since)

	// Verify results
	assert.NoError(t, err)
	require.NotNil(t, events)
	assert.Len(t, events, 1)
	assert.Equal(t, "test-nccl-error", events[0].Name)
	assert.Equal(t, "This is a test NCCL error", events[0].Message)

	mockEventBucket.AssertCalled(t, "Get", mock.Anything, since)
}

func TestComponentEventsBucketError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	since := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	wantErr := fmt.Errorf("bucket read failed")
	bucket := new(mockEventBucket)
	bucket.On("Get", ctx, since).Return(eventstore.Events(nil), wantErr).Once()
	comp := &component{eventBucket: bucket}

	events, err := comp.Events(ctx, since)

	assert.Nil(t, events)
	assert.Same(t, wantErr, err)
	bucket.AssertExpectations(t)
}

func TestComponentClose(t *testing.T) {
	t.Parallel()

	// Create mock event bucket
	mockEventBucket := new(mockEventBucket)
	mockEventBucket.On("Close").Return()

	cancelCalled := false
	comp := &component{
		cancel: func() {
			cancelCalled = true
		},
		eventBucket: mockEventBucket,
	}

	err := comp.Close()
	assert.NoError(t, err)

	mockEventBucket.AssertCalled(t, "Close")
	assert.True(t, cancelCalled)
}

func TestEventsWithNilBucket(t *testing.T) {
	t.Parallel()

	comp := &component{
		eventBucket: nil,
	}

	ctx := context.Background()
	events, err := comp.Events(ctx, time.Now().Add(-1*time.Hour))

	assert.NoError(t, err)
	assert.Nil(t, events)
}

// TestMatchFunctionality tests the Match function in the component
func TestMatchFunctionality(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		input       string
		wantEvent   string
		wantMessage string
	}{
		{
			name:        "no match",
			input:       "some random log line",
			wantEvent:   "",
			wantMessage: "",
		},
		{
			name:        "segfault in libnccl",
			input:       "kernel: process[12345]: segfault at 0x00 ip 0x00 sp 0x00 error 4 in libnccl.so.2",
			wantEvent:   "nvidia_nccl_segfault_in_libnccl",
			wantMessage: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotEvent, gotMessage := Match(tc.input)
			assert.Equal(t, tc.wantEvent, gotEvent)
			if tc.wantEvent != "" {
				assert.NotEmpty(t, gotMessage)
			}
		})
	}
}

func TestLastHealthStates(t *testing.T) {
	t.Parallel()

	// Create a minimal component instance for testing
	c := &component{}

	// Call the LastHealthStates method
	healthStates := c.LastHealthStates()

	// Assert that exactly one health state is returned
	assert.Len(t, healthStates, 1)

	// Assert that the health state has the expected values
	assert.Equal(t, Name, healthStates[0].Component)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, healthStates[0].Health)
	assert.Equal(t, "no issue", healthStates[0].Reason)
	require.NotNil(t, healthStates[0].Evaluated)
	assert.False(t, *healthStates[0].Evaluated)
	c.kmsgSyncer = &kmsg.Syncer{}
	assert.True(t, *c.LastHealthStates()[0].Evaluated)
}

func TestCheckResult_HealthStates(t *testing.T) {
	t.Parallel()

	t.Run("nil check result", func(t *testing.T) {
		var cr *checkResult
		states := cr.HealthStates()
		assert.Len(t, states, 1)
		assert.Equal(t, Name, states[0].Component)
		assert.Equal(t, Name, states[0].Name)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
		assert.Equal(t, "no data yet", states[0].Reason)
	})

	t.Run("check result with no error", func(t *testing.T) {
		timestamp := time.Now().UTC()
		cr := &checkResult{
			ts:     timestamp,
			health: apiv1.HealthStateTypeHealthy,
			reason: "all good",
		}
		states := cr.HealthStates()
		assert.Len(t, states, 1)
		assert.Equal(t, Name, states[0].Component)
		assert.Equal(t, Name, states[0].Name)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
		assert.Equal(t, "all good", states[0].Reason)
		assert.Empty(t, states[0].Error)
		assert.Equal(t, metav1.NewTime(timestamp), states[0].Time)
	})

	t.Run("check result with error", func(t *testing.T) {
		timestamp := time.Now().UTC()
		cr := &checkResult{
			ts:     timestamp,
			health: apiv1.HealthStateTypeUnhealthy,
			reason: "something went wrong",
			err:    assert.AnError,
		}
		states := cr.HealthStates()
		assert.Len(t, states, 1)
		assert.Equal(t, Name, states[0].Component)
		assert.Equal(t, Name, states[0].Name)
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, states[0].Health)
		assert.Equal(t, "something went wrong", states[0].Reason)
		assert.Equal(t, assert.AnError.Error(), states[0].Error)
		assert.Equal(t, metav1.NewTime(timestamp), states[0].Time)
	})
}

func TestCheck_NVML_NotExists(t *testing.T) {
	t.Parallel()

	mockNvml := new(mockNVMLInstance)
	mockNvml.On("NVMLExists").Return(false)

	comp := &component{
		nvmlInstance: mockNvml,
	}
	result := comp.Check()
	assert.NotNil(t, result)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Contains(t, result.Summary(), "NVIDIA NVML library is not loaded")
}

func TestCheck_NVML_NoProductName(t *testing.T) {
	t.Parallel()

	mockNvml := new(mockNVMLInstance)
	mockNvml.On("NVMLExists").Return(true)
	mockNvml.On("InitError").Return(nil)
	mockNvml.On("ProductName").Return("")

	comp := &component{
		nvmlInstance: mockNvml,
	}
	result := comp.Check()
	assert.NotNil(t, result)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Contains(t, result.Summary(), "NVIDIA NVML is loaded but GPU is not detected")
}

func TestNew(t *testing.T) {
	t.Parallel()

	t.Run("nil event store", func(t *testing.T) {
		instance := &components.GPUdInstance{
			RootCtx:      context.Background(),
			NVMLInstance: nil,
			EventStore:   nil,
		}
		comp, err := New(instance)
		assert.NoError(t, err)
		assert.NotNil(t, comp)
		assert.Equal(t, Name, comp.Name())

		// Clean up
		err = comp.Close()
		assert.NoError(t, err)
	})

	t.Run("event store bucket error", func(t *testing.T) {
		// Skip this test on non-Linux platforms as the code has Linux-specific paths
		if runtime.GOOS != "linux" {
			t.Skip("Skipping on non-Linux platform")
			return
		}

		// Create a mock store that returns an error when Bucket is called
		mockStore := new(MockEventStore)
		mockStore.On("Bucket", Name).Return(nil, fmt.Errorf("test bucket error"))

		instance := &components.GPUdInstance{
			RootCtx:      context.Background(),
			NVMLInstance: nil,
			EventStore:   mockStore,
		}

		// Call New - should return an error
		comp, err := New(instance)
		assert.Error(t, err)
		assert.Nil(t, comp)
		assert.Contains(t, err.Error(), "test bucket error")

		mockStore.AssertExpectations(t)
	})

	t.Run("with event store", func(t *testing.T) {
		// Skip this test on non-Linux platforms as the code has Linux-specific paths
		if runtime.GOOS != "linux" {
			t.Skip("Skipping on non-Linux platform")
		}

		// Create a real instance but with mock event store
		mockStore := new(MockEventStore)
		mockBucket := new(mockEventBucket)
		mockStore.On("Bucket", Name).Return(mockBucket, nil)

		// We won't verify calls to avoid timing issues in tests
		mockBucket.On("Close").Maybe().Return()

		instance := &components.GPUdInstance{
			RootCtx:      context.Background(),
			NVMLInstance: nil,
			EventStore:   mockStore,
		}

		// This may create a kmsg.Syncer depending on runtime conditions
		// so we'll just test that New succeeds and not worry about mocks
		comp, err := New(instance)
		if !assert.NoError(t, err) {
			return
		}
		assert.NotNil(t, comp)

		// Validate the component has expected properties
		c, ok := comp.(*component)
		assert.True(t, ok)

		// Based on OS and euid, eventBucket might be set
		if runtime.GOOS == "linux" {
			assert.NotNil(t, c.eventBucket)
		}

		// We won't verify the mock calls as they depend on the runtime environment
		// Just ensure Close doesn't return an error
		err = comp.Close()
		assert.NoError(t, err)
	})
}

func TestNew_RootSyncerLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{name: "syncer created"},
		{name: "syncer creation fails", wantErr: errors.New("syncer creation failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockey.PatchConvey(tc.name, t, func() {
				mockey.Mock(os.Geteuid).Return(0).Build()
				store := new(MockEventStore)
				bucket := new(mockEventBucket)
				store.On("Bucket", Name).Return(bucket, nil).Once()
				syncer := &kmsg.Syncer{}
				var syncerCtx context.Context
				var match kmsg.MatchFunc
				var passedBucket eventstore.Bucket
				mockey.Mock(kmsg.NewSyncer).To(func(ctx context.Context, matcher kmsg.MatchFunc, b eventstore.Bucket, _ ...kmsg.OpOption) (*kmsg.Syncer, error) {
					syncerCtx, match, passedBucket = ctx, matcher, b
					if tc.wantErr != nil {
						return nil, tc.wantErr
					}
					return syncer, nil
				}).Build()

				var closedSyncer *kmsg.Syncer
				mockey.Mock((*kmsg.Syncer).Close).To(func(s *kmsg.Syncer) {
					closedSyncer = s
				}).Build()
				bucket.On("Close").Return().Once()

				created, err := New(&components.GPUdInstance{RootCtx: context.Background(), EventStore: store})
				require.NotNil(t, syncerCtx)
				require.NotNil(t, match)
				assert.Same(t, bucket, passedBucket)
				name, message := match("segfault at 7f797fe00000 ip 00007f7c7ac69996 sp 00007f7c12fd7c30 error 4 in libnccl.so")
				assert.Equal(t, eventNCCLSegfaultInLibnccl, name)
				assert.Equal(t, messageNCCLSegfaultInLibnccl, message)
				store.AssertExpectations(t)

				if tc.wantErr != nil {
					assert.Nil(t, created)
					assert.Same(t, tc.wantErr, err)
					assert.ErrorIs(t, syncerCtx.Err(), context.Canceled)
					bucket.AssertExpectations(t)
					return
				}

				require.NoError(t, err)
				c, ok := created.(*component)
				require.True(t, ok)
				assert.Same(t, syncer, c.kmsgSyncer)
				if runtime.GOOS == "linux" {
					assert.NotNil(t, c.readAllKmsg)
				} else {
					assert.Nil(t, c.readAllKmsg)
				}
				require.NoError(t, c.Close())
				assert.Same(t, syncer, closedSyncer)
				assert.ErrorIs(t, syncerCtx.Err(), context.Canceled)
				bucket.AssertExpectations(t)
			})
		})
	}
}

func TestCheckResult_GetError(t *testing.T) {
	t.Parallel()

	t.Run("nil check result", func(t *testing.T) {
		var cr *checkResult
		errStr := cr.getError()
		assert.Empty(t, errStr)
	})

	t.Run("check result with nil error", func(t *testing.T) {
		cr := &checkResult{
			err: nil,
		}
		errStr := cr.getError()
		assert.Empty(t, errStr)
	})

	t.Run("check result with error", func(t *testing.T) {
		testErr := fmt.Errorf("test error")
		cr := &checkResult{
			err: testErr,
		}
		errStr := cr.getError()
		assert.Equal(t, "test error", errStr)
	})
}

// TestTags tests the component's Tags() method
func TestTags(t *testing.T) {
	t.Parallel()

	comp := &component{}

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

// TestIsSupported tests the component's IsSupported() method
func TestIsSupported(t *testing.T) {
	t.Parallel()

	// Test when nvmlInstance is nil
	comp := &component{
		nvmlInstance: nil,
	}
	assert.False(t, comp.IsSupported())

	// Test when NVMLExists returns false
	mockNvml := new(mockNVMLInstance)
	mockNvml.On("NVMLExists").Return(false)

	comp = &component{
		nvmlInstance: mockNvml,
	}
	assert.False(t, comp.IsSupported())

	// Test when ProductName returns empty string
	mockNvml = new(mockNVMLInstance)
	mockNvml.On("NVMLExists").Return(true)
	mockNvml.On("ProductName").Return("")

	comp = &component{
		nvmlInstance: mockNvml,
	}
	assert.False(t, comp.IsSupported())

	// Test when all conditions are met
	mockNvml = new(mockNVMLInstance)
	mockNvml.On("NVMLExists").Return(true)
	mockNvml.On("ProductName").Return("Tesla V100")

	comp = &component{
		nvmlInstance: mockNvml,
	}
	assert.True(t, comp.IsSupported())
}
