// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tailscale

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
)

// mockComponent creates a component with mock functions for testing
func mockComponent(
	ctx context.Context,
	isInstalled bool,
	isActive bool,
	activeError error,
) *component {
	return mockComponentWithStatus(ctx, isInstalled, isActive, activeError, "Running", nil)
}

// mockComponentWithStatus creates a component with mock functions including tailscale status check
func mockComponentWithStatus(
	ctx context.Context,
	isInstalled bool,
	isActive bool,
	activeError error,
	backendState string,
	statusError error,
) *component {
	cctx, cancel := context.WithCancel(ctx)
	c := &component{
		ctx:    cctx,
		cancel: cancel,
		checkTailscaledInstalled: func() bool {
			return isInstalled
		},
		checkServiceActiveFunc: func() (bool, error) {
			return isActive, activeError
		},
		checkTailscaleStatusFunc: func() (string, error) {
			return backendState, statusError
		},
	}
	// Initialize lastCheckResult for tests that don't call CheckOnce
	switch {
	case isInstalled && (!isActive || activeError != nil):
		c.lastCheckResult = &checkResult{
			TailscaledServiceActive: isActive,
			health:                  apiv1.HealthStateTypeUnhealthy,
			err:                     activeError,
			reason:                  "tailscaled installed but tailscaled service is not active or failed to check",
		}
	case isInstalled && isActive && backendState == "Running" && statusError == nil:
		c.lastCheckResult = &checkResult{
			TailscaledServiceActive: true,
			BackendState:            "Running",
			health:                  apiv1.HealthStateTypeHealthy,
			reason:                  "tailscaled service is active/running",
		}
	case isInstalled && isActive:
		c.lastCheckResult = &checkResult{
			TailscaledServiceActive: true,
			BackendState:            backendState,
			health:                  apiv1.HealthStateTypeUnhealthy,
			err:                     statusError,
			reason:                  "tailscaled service is active but tailscale is not running",
		}
	default:
		c.lastCheckResult = &checkResult{
			TailscaledServiceActive: false,
			health:                  apiv1.HealthStateTypeHealthy,
			reason:                  "tailscaled is not installed",
		}
	}
	return c
}

func TestNew(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{
		RootCtx: ctx,
	}
	c, err := New(gpudInstance)

	assert.NoError(t, err, "New should not return an error")
	assert.NotNil(t, c, "New should return a non-nil component")
	assert.Equal(t, Name, c.Name(), "Component name should match")

	// Type assertion to access internal fields
	tc, ok := c.(*component)
	require.True(t, ok, "Component should be of type *component")

	assert.NotNil(t, tc.ctx, "Context should be set")
	assert.NotNil(t, tc.cancel, "Cancel function should be set")
	assert.NotNil(t, tc.checkTailscaledInstalled, "checkTailscaledInstalledFunc should be set")
	assert.NotNil(t, tc.checkServiceActiveFunc, "checkServiceActive function should be set")
}

func TestName(t *testing.T) {
	ctx := context.Background()
	c := mockComponent(ctx, true, true, nil)

	assert.Equal(t, Name, c.Name(), "Component name should be 'tailscale'")
}

func TestTags(t *testing.T) {
	ctx := context.Background()
	c := mockComponent(ctx, true, true, nil)

	expectedTags := []string{
		Name,
	}

	tags := c.Tags()
	assert.Equal(t, expectedTags, tags, "Component tags should match expected values")
	assert.Len(t, tags, 1, "Component should return exactly 1 tag")
}

func TestStart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	c := mockComponent(ctx, true, true, nil)

	err := c.Start()
	assert.NoError(t, err, "Start should not return an error")

	// Verify the background goroutine started by checking if CheckOnce updates lastCheckResult
	time.Sleep(100 * time.Millisecond) // Give some time for the goroutine to run

	c.lastMu.RLock()
	lastCheckResult := c.lastCheckResult
	c.lastMu.RUnlock()

	assert.NotNil(t, lastCheckResult, "lastCheckResult should be updated after Start")
}

func TestTailscalePeriodicRecheck(t *testing.T) {
	mockey.PatchConvey("ticker triggers a new health check", t, func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		ticks := make(chan time.Time, 1)
		ticker.C = ticks
		// Keep the polling assertion on its own real ticker.
		mockey.Mock(time.NewTicker).
			When(func(period time.Duration) bool { return period == time.Minute }).
			Return(ticker).
			Build()

		c := mockComponent(context.Background(), false, true, nil)
		defer func() { assert.NoError(t, c.Close()) }()
		calls := make(chan int, 2)
		callCount := 0 // Only the background check invokes this callback.
		c.checkTailscaledInstalled = func() bool {
			callCount++
			calls <- callCount
			return callCount > 1
		}

		waitCall := func(want int) {
			select {
			case got := <-calls:
				require.Equal(t, want, got)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for tailscale check")
			}
		}

		require.NoError(t, c.Start())
		waitCall(1)
		ticks <- time.Now()
		waitCall(2)
		require.Eventually(t, func() bool {
			c.lastMu.RLock()
			defer c.lastMu.RUnlock()
			result := c.lastCheckResult
			return result != nil && result.HealthStateType() == apiv1.HealthStateTypeHealthy &&
				result.Summary() == "tailscaled service is active/running"
		}, 5*time.Second, 10*time.Millisecond, "the second check should publish the running health state")
	})
}

func TestClose(t *testing.T) {
	ctx := context.Background()
	c := mockComponent(ctx, true, true, nil)

	err := c.Close()
	assert.NoError(t, err, "Close should not return an error")

	// Verify context is canceled
	select {
	case <-c.ctx.Done():
		// Context is canceled as expected
	default:
		t.Error("Context should be canceled after Close")
	}
}

func TestCheckOnce(t *testing.T) {
	testCases := []struct {
		name          string
		isInstalled   bool
		isActive      bool
		activeError   error
		backendState  string
		statusError   error
		expectActive  bool
		expectError   bool
		expectReason  string
		expectBackend string
	}{
		{
			name:          "tailscaled installed and active and running",
			isInstalled:   true,
			isActive:      true,
			activeError:   nil,
			backendState:  "Running",
			statusError:   nil,
			expectActive:  true,
			expectError:   false,
			expectReason:  "tailscaled service is active/running",
			expectBackend: "Running",
		},
		{
			name:         "tailscaled installed but not active",
			isInstalled:  true,
			isActive:     false,
			activeError:  nil,
			backendState: "Running",
			statusError:  nil,
			expectActive: false,
			expectError:  false,
			expectReason: "tailscaled installed but tailscaled service is not active or failed to check",
		},
		{
			name:         "tailscaled installed but error checking active status",
			isInstalled:  true,
			isActive:     false,
			activeError:  errors.New("test error"),
			backendState: "Running",
			statusError:  nil,
			expectActive: false,
			expectError:  true,
			expectReason: "tailscaled installed but tailscaled service is not active or failed to check",
		},
		{
			name:         "tailscaled not installed",
			isInstalled:  false,
			isActive:     false,
			activeError:  nil,
			backendState: "",
			statusError:  nil,
			expectActive: false,
			expectError:  false,
			expectReason: "tailscaled is not installed",
		},
		{
			name:          "tailscaled active but logged out (Stopped)",
			isInstalled:   true,
			isActive:      true,
			activeError:   nil,
			backendState:  "Stopped",
			statusError:   nil,
			expectActive:  true,
			expectError:   false,
			expectReason:  "tailscaled service is active but tailscale is not running (state: Stopped)",
			expectBackend: "Stopped",
		},
		{
			name:          "tailscaled active but needs login",
			isInstalled:   true,
			isActive:      true,
			activeError:   nil,
			backendState:  "NeedsLogin",
			statusError:   nil,
			expectActive:  true,
			expectError:   false,
			expectReason:  "tailscaled service is active but tailscale is not running (state: NeedsLogin)",
			expectBackend: "NeedsLogin",
		},
		{
			name:         "tailscaled active but status check failed",
			isInstalled:  true,
			isActive:     true,
			activeError:  nil,
			backendState: "",
			statusError:  errors.New("tailscale status failed"),
			expectActive: true,
			expectError:  true,
			expectReason: "tailscaled service is active but failed to check tailscale status",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := mockComponentWithStatus(ctx, tc.isInstalled, tc.isActive, tc.activeError, tc.backendState, tc.statusError)

			_ = c.Check()

			c.lastMu.RLock()
			lastCheckResult := c.lastCheckResult
			c.lastMu.RUnlock()

			assert.NotNil(t, lastCheckResult, "lastCheckResult should be set after CheckOnce")
			assert.Equal(t, tc.expectActive, lastCheckResult.TailscaledServiceActive,
				"TailscaledServiceActive should match expected value")
			assert.Equal(t, tc.expectReason, lastCheckResult.reason,
				"Reason should match expected value")
			if tc.expectBackend != "" {
				assert.Equal(t, tc.expectBackend, lastCheckResult.BackendState,
					"BackendState should match expected value")
			}

			if tc.expectError {
				assert.NotNil(t, lastCheckResult.err, "Error should be set when expected")
			} else {
				assert.Nil(t, lastCheckResult.err, "Error should not be set when not expected")
			}
		})
	}
}

func TestStates(t *testing.T) {
	testCases := []struct {
		name           string
		isInstalled    bool
		isActive       bool
		activeError    error
		backendState   string
		statusError    error
		expectedHealth apiv1.HealthStateType
	}{
		{
			name:           "tailscaled installed and active and running",
			isInstalled:    true,
			isActive:       true,
			activeError:    nil,
			backendState:   "Running",
			statusError:    nil,
			expectedHealth: apiv1.HealthStateTypeHealthy,
		},
		{
			name:           "tailscaled installed but not active",
			isInstalled:    true,
			isActive:       false,
			activeError:    nil,
			backendState:   "Running",
			statusError:    nil,
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
		{
			name:           "tailscaled installed but error checking status",
			isInstalled:    true,
			isActive:       false,
			activeError:    errors.New("test error"),
			backendState:   "Running",
			statusError:    nil,
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
		{
			name:           "tailscaled not installed",
			isInstalled:    false,
			isActive:       false,
			activeError:    nil,
			backendState:   "",
			statusError:    nil,
			expectedHealth: apiv1.HealthStateTypeHealthy,
		},
		{
			name:           "tailscaled active but logged out",
			isInstalled:    true,
			isActive:       true,
			activeError:    nil,
			backendState:   "Stopped",
			statusError:    nil,
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
		{
			name:           "tailscaled active but needs login",
			isInstalled:    true,
			isActive:       true,
			activeError:    nil,
			backendState:   "NeedsLogin",
			statusError:    nil,
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := mockComponentWithStatus(ctx, tc.isInstalled, tc.isActive, tc.activeError, tc.backendState, tc.statusError)

			// Run CheckOnce to populate lastCheckResult
			_ = c.Check()

			// Get the states
			states := c.LastHealthStates()
			assert.Len(t, states, 1, "States should return exactly one state")

			state := states[0]
			assert.Equal(t, Name, state.Name, "State name should match component name")
			assert.Equal(t, tc.expectedHealth, state.Health, "Health status should match expected")
		})
	}
}

func TestEvents(t *testing.T) {
	ctx := context.Background()
	c := mockComponent(ctx, true, true, nil)

	events, err := c.Events(ctx, time.Now().Add(-time.Hour))

	assert.NoError(t, err, "Events should not return an error")
	assert.Nil(t, events, "Events should return nil")
}

func TestDataGetStates(t *testing.T) {
	testCases := []struct {
		name            string
		data            *checkResult
		expectedReason  string
		expectedHealth  apiv1.HealthStateType
		expectedHealthy bool
	}{
		{
			name: "active service",
			data: &checkResult{
				TailscaledServiceActive: true,
				health:                  apiv1.HealthStateTypeHealthy,
				reason:                  "tailscaled service is active/running",
			},
			expectedReason:  "tailscaled service is active/running",
			expectedHealth:  apiv1.HealthStateTypeHealthy,
			expectedHealthy: true,
		},
		{
			name: "inactive service",
			data: &checkResult{
				TailscaledServiceActive: false,
				health:                  apiv1.HealthStateTypeUnhealthy,
				reason:                  "tailscaled installed but tailscaled service is not active or failed to check",
			},
			expectedReason:  "tailscaled installed but tailscaled service is not active or failed to check",
			expectedHealth:  apiv1.HealthStateTypeUnhealthy,
			expectedHealthy: false,
		},
		{
			name: "error state",
			data: &checkResult{
				err:    errors.New("test error"),
				health: apiv1.HealthStateTypeUnhealthy,
				reason: "tailscaled installed but tailscaled service is not active or failed to check",
			},
			expectedReason:  "tailscaled installed but tailscaled service is not active or failed to check",
			expectedHealth:  apiv1.HealthStateTypeUnhealthy,
			expectedHealthy: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			states := tc.data.HealthStates()

			assert.Len(t, states, 1, "getStates should return exactly one state")

			state := states[0]
			assert.Equal(t, Name, state.Name, "State name should match component name")
			assert.Equal(t, tc.expectedReason, state.Reason, "State reason should match expected")
			assert.Equal(t, tc.expectedHealth, state.Health, "State health should match expected")

			// Check that Error field is set correctly
			if tc.data != nil && tc.data.err != nil {
				assert.Equal(t, tc.data.err.Error(), state.Error, "State error should match Data.err")
			} else {
				assert.Empty(t, state.Error, "State error should be empty when there's no error")
			}
		})
	}
}

func TestIsSupported(t *testing.T) {
	c := mockComponent(context.Background(), true, true, nil)
	assert.True(t, c.IsSupported())
}

func TestCheckResultMethods(t *testing.T) {
	now := time.Now().UTC()
	cr := &checkResult{
		ts:                      now,
		TailscaledServiceActive: true,
		health:                  apiv1.HealthStateTypeHealthy,
		reason:                  "tailscaled service is active/running",
	}

	assert.Equal(t, Name, cr.ComponentName())
	assert.Equal(t, "tailscaled service is active/running", cr.String())
	assert.Equal(t, "tailscaled service is active/running", cr.Summary())
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())

	states := cr.HealthStates()
	require.Len(t, states, 1)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
	assert.Contains(t, states[0].ExtraInfo["data"], `"tailscaled_service_active":true`)
}

func TestCheckResultMethodsNilReceiver(t *testing.T) {
	var cr *checkResult
	assert.Equal(t, "", cr.String())
	assert.Equal(t, "", cr.Summary())
	assert.Equal(t, apiv1.HealthStateType(""), cr.HealthStateType())

	states := cr.HealthStates()
	require.Len(t, states, 1)
	assert.Equal(t, "no data yet", states[0].Reason)
}
