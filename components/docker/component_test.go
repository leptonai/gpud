// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	pkgdocker "github.com/leptonai/gpud/pkg/docker"
)

func TestData_getStates(t *testing.T) {
	tests := []struct {
		name         string
		data         checkResult
		expectedText string
	}{
		{
			name: "No error with containers",
			data: checkResult{
				Containers: []pkgdocker.DockerContainer{{}, {}, {}},
				err:        nil,
				health:     apiv1.HealthStateTypeHealthy,
				reason:     "total 3 container(s)",
			},
			expectedText: "total 3 container",
		},
		{
			name: "Empty containers",
			data: checkResult{
				Containers: []pkgdocker.DockerContainer{},
				err:        nil,
				health:     apiv1.HealthStateTypeHealthy,
				reason:     "total 0 container(s)",
			},
			expectedText: "total 0 container",
		},
		{
			name: "Nil containers",
			data: checkResult{
				Containers: nil,
				err:        nil,
				health:     apiv1.HealthStateTypeHealthy,
				reason:     "total 0 container(s)",
			},
			expectedText: "total 0 container",
		},
		{
			name: "Docker client version newer than daemon",
			data: checkResult{
				Containers: []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:        errors.New("Error response from daemon: client version 1.44 is too new. Maximum supported API version is 1.43"),
				health:     apiv1.HealthStateTypeUnhealthy,
				reason:     "not supported; Error response from daemon: client version 1.44 is too new. Maximum supported API version is 1.43 (needs upgrading docker daemon in the host)",
			},
			expectedText: "not supported",
		},
		{
			name: "Connection error",
			data: checkResult{
				Containers: []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:        errors.New("Cannot connect to the Docker daemon"),
				health:     apiv1.HealthStateTypeUnhealthy,
				reason:     "connection error to docker daemon -- Cannot connect to the Docker daemon",
			},
			expectedText: "connection error to docker daemon",
		},
		{
			name: "General error",
			data: checkResult{
				Containers: []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:        errors.New("some general error"),
				health:     apiv1.HealthStateTypeUnhealthy,
				reason:     "error listing containers -- some general error",
			},
			expectedText: "error listing containers",
		},
		// Additional test cases for different error scenarios
		{
			name: "Connection refusal",
			data: checkResult{
				Containers: []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:        errors.New("connection refused"),
				health:     apiv1.HealthStateTypeUnhealthy,
				reason:     "error listing containers -- connection refused",
			},
			expectedText: "error listing containers",
		},
		{
			name: "Daemon not running",
			data: checkResult{
				Containers: []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:        errors.New("Is the docker daemon running?"),
				health:     apiv1.HealthStateTypeUnhealthy,
				reason:     "connection error to docker daemon -- Is the docker daemon running?",
			},
			expectedText: "connection error to docker daemon",
		},
		{
			name: "Permission denied error",
			data: checkResult{
				Containers: []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:        errors.New("permission denied"),
				health:     apiv1.HealthStateTypeUnhealthy,
				reason:     "error listing containers -- permission denied",
			},
			expectedText: "error listing containers",
		},
		{
			name: "Docker network error",
			data: checkResult{
				Containers: []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:        errors.New("network error communicating with Docker daemon"),
				health:     apiv1.HealthStateTypeUnhealthy,
				reason:     "error listing containers -- network error communicating with Docker daemon",
			},
			expectedText: "error listing containers",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Contains(t, tt.data.reason, tt.expectedText)
		})
	}

	// Test with nil data in a dedicated test case
	t.Run("Nil checkResult", func(t *testing.T) {
		var nilData *checkResult
		states := nilData.HealthStates()
		assert.Equal(t, "no data yet", states[0].Reason)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
		assert.Equal(t, Name, states[0].Name)
	})
}

func TestDataHealthField(t *testing.T) {
	tests := []struct {
		name           string
		data           checkResult
		expectedHealth apiv1.HealthStateType
	}{
		{
			name: "No error",
			data: checkResult{
				err:    nil,
				health: apiv1.HealthStateTypeHealthy,
				reason: "healthy",
			},
			expectedHealth: apiv1.HealthStateTypeHealthy,
		},
		{
			name: "Connection error - ignored",
			data: checkResult{
				err:    errors.New("Cannot connect to the Docker daemon"),
				health: apiv1.HealthStateTypeHealthy,
				reason: "connection error to docker daemon but ignored",
			},
			expectedHealth: apiv1.HealthStateTypeHealthy,
		},
		{
			name: "Connection error - not ignored",
			data: checkResult{
				err:    errors.New("Cannot connect to the Docker daemon"),
				health: apiv1.HealthStateTypeUnhealthy,
				reason: "connection error to docker daemon",
			},
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
		{
			name: "General error",
			data: checkResult{
				err:    errors.New("some general error"),
				health: apiv1.HealthStateTypeUnhealthy,
				reason: "error occurred",
			},
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
		// Additional test cases for error scenarios
		{
			name: "Permission denied error - not ignored",
			data: checkResult{
				err:    errors.New("permission denied"),
				health: apiv1.HealthStateTypeUnhealthy,
				reason: "permission denied error",
			},
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
		{
			name: "Docker service inactive error - not ignored",
			data: checkResult{
				err:                 errors.New("docker service is not active"),
				DockerServiceActive: false,
				health:              apiv1.HealthStateTypeUnhealthy,
				reason:              "docker service is not active",
			},
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
		{
			name: "Docker not found error - not ignored",
			data: checkResult{
				err:    errors.New("docker not found"),
				health: apiv1.HealthStateTypeUnhealthy,
				reason: "docker not found error",
			},
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
		{
			name: "Is docker daemon running - ignored",
			data: checkResult{
				err:    errors.New("Is the docker daemon running?"),
				health: apiv1.HealthStateTypeHealthy,
				reason: "connection error ignored",
			},
			expectedHealth: apiv1.HealthStateTypeHealthy,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			states := tt.data.HealthStates()
			assert.Equal(t, tt.expectedHealth, states[0].Health)
		})
	}

	// Test with nil data
	var nilData *checkResult
	states := nilData.HealthStates()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
}

func TestDataGetStates(t *testing.T) {
	tests := []struct {
		name           string
		data           checkResult
		stateCount     int
		expectedHealth apiv1.HealthStateType
	}{
		{
			name: "No containers",
			data: checkResult{
				DockerServiceActive: true,
				Containers:          []pkgdocker.DockerContainer{},
				err:                 nil,
				health:              apiv1.HealthStateTypeHealthy,
				reason:              "no container found",
			},
			stateCount:     1,
			expectedHealth: apiv1.HealthStateTypeHealthy,
		},
		{
			name: "With containers",
			data: checkResult{
				DockerServiceActive: true,
				Containers:          []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:                 nil,
				health:              apiv1.HealthStateTypeHealthy,
				reason:              "total 1 container(s)",
			},
			stateCount:     1,
			expectedHealth: apiv1.HealthStateTypeHealthy,
		},
		{
			name: "With error not ignored",
			data: checkResult{
				DockerServiceActive: true,
				Containers:          []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:                 errors.New("test error"),
				health:              apiv1.HealthStateTypeUnhealthy,
				reason:              "error listing containers -- test error",
			},
			stateCount:     1,
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
		{
			name: "With connection error ignored",
			data: checkResult{
				DockerServiceActive: true,
				Containers:          []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:                 errors.New("connection error"),
				health:              apiv1.HealthStateTypeHealthy,
				reason:              "connection error but ignored",
			},
			stateCount:     1,
			expectedHealth: apiv1.HealthStateTypeHealthy,
		},
		{
			name: "With connection error not ignored",
			data: checkResult{
				DockerServiceActive: true,
				Containers:          []pkgdocker.DockerContainer{{ID: "test-id"}},
				err:                 errors.New("connection error"),
				health:              apiv1.HealthStateTypeUnhealthy,
				reason:              "connection error not ignored",
			},
			stateCount:     1,
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			states := tt.data.HealthStates()

			assert.Equal(t, tt.stateCount, len(states))
			assert.Equal(t, Name, states[0].Name)
			assert.Equal(t, tt.expectedHealth, states[0].Health)
			assert.Equal(t, tt.data.reason, states[0].Reason)

			// For cases with containers, check ExtraInfo
			if len(tt.data.Containers) > 0 {
				assert.NotNil(t, states[0].ExtraInfo)
				assert.Contains(t, states[0].ExtraInfo, "data")
			}
		})
	}

	// Test with nil data
	var nilData *checkResult
	states := nilData.HealthStates()
	assert.Len(t, states, 1)
	assert.Equal(t, Name, states[0].Name)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
	assert.Equal(t, "no data yet", states[0].Reason)
}

func TestComponentName(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{RootCtx: ctx}
	c, err := New(gpudInstance)
	require.NoError(t, err)
	assert.Equal(t, Name, c.Name())
}

func TestTags(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{RootCtx: ctx}
	c, err := New(gpudInstance)
	require.NoError(t, err)

	expectedTags := []string{
		"container",
		"docker",
		Name,
	}

	tags := c.Tags()
	assert.Equal(t, expectedTags, tags, "Component tags should match expected values")
	assert.Len(t, tags, 3, "Component should return exactly 3 tags")
}

func TestComponentStart(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{RootCtx: ctx}
	c, err := New(gpudInstance)
	require.NoError(t, err)
	err = c.Start()
	assert.NoError(t, err)
}

func Test_componentStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &component{ctx: ctx, cancel: cancel}
	err := c.Start()
	assert.NoError(t, err)
}

func TestComponentEvents(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{RootCtx: ctx}

	t.Run("Default component with no events", func(t *testing.T) {
		c, err := New(gpudInstance)
		require.NoError(t, err)
		events, err := c.Events(ctx, time.Now().Add(-1*time.Hour))
		assert.NoError(t, err)
		assert.Empty(t, events)
	})

	t.Run("With null timestamp", func(t *testing.T) {
		c, err := New(gpudInstance)
		require.NoError(t, err)
		events, err := c.Events(ctx, time.Time{})
		assert.NoError(t, err)
		assert.Empty(t, events)
	})

	t.Run("With canceled context", func(t *testing.T) {
		c, err := New(gpudInstance)
		require.NoError(t, err)

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel() // Cancel immediately

		// The current implementation of Events just returns nil, nil regardless of context
		// so we should expect no error even with canceled context
		events, err := c.Events(canceledCtx, time.Now().Add(-1*time.Hour))
		assert.NoError(t, err)
		assert.Empty(t, events)
	})
}

func TestComponentClose(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{RootCtx: ctx}
	c, err := New(gpudInstance)
	require.NoError(t, err)
	err = c.Close()
	assert.NoError(t, err)
}

func TestNew(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{RootCtx: ctx}

	c, err := New(gpudInstance)
	require.NoError(t, err)
	assert.NotNil(t, c)
	assert.Equal(t, Name, c.Name())

	// Create a new instance with different ignoreConnectionErrors
	comp, ok := c.(*component)
	require.True(t, ok)
	comp.ignoreConnectionErrors = false
	assert.False(t, comp.ignoreConnectionErrors)
}

func TestComponentStates(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{RootCtx: ctx}
	c, err := New(gpudInstance)
	require.NoError(t, err)
	comp, ok := c.(*component)
	require.True(t, ok)

	// Test with empty data
	comp.lastCheckResult = &checkResult{
		DockerServiceActive: true,
		Containers:          []pkgdocker.DockerContainer{},
		ts:                  time.Now(),
		err:                 nil,
		health:              apiv1.HealthStateTypeHealthy,
		reason:              "total 0 container(s)",
	}

	states := comp.LastHealthStates()
	assert.Equal(t, 1, len(states))
	assert.Equal(t, Name, states[0].Name)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)

	// Test with containers
	comp.lastCheckResult = &checkResult{
		DockerServiceActive: true,
		Containers: []pkgdocker.DockerContainer{
			{ID: "test-id", Name: "test-name"},
		},
		ts:     time.Now(),
		err:    nil,
		health: apiv1.HealthStateTypeHealthy,
		reason: "total 1 container(s)",
	}

	states = comp.LastHealthStates()
	assert.Equal(t, 1, len(states))
	assert.NotNil(t, states[0].ExtraInfo)

	// Test with error but ignoreConnectionErrors is true
	comp.lastCheckResult = &checkResult{
		DockerServiceActive: false,
		Containers:          []pkgdocker.DockerContainer{},
		ts:                  time.Now(),
		err:                 errors.New("Cannot connect to the Docker daemon"),
		health:              apiv1.HealthStateTypeHealthy,
		reason:              "connection error to docker daemon -- Cannot connect to the Docker daemon",
	}

	states = comp.LastHealthStates()
	assert.Equal(t, 1, len(states))
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
}

func TestCheckOnceErrorConditions(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{RootCtx: ctx}
	c, err := New(gpudInstance)
	require.NoError(t, err)
	comp, ok := c.(*component)
	require.True(t, ok)

	// Test with connection error
	mockData := &checkResult{
		DockerServiceActive: false,
		Containers:          []pkgdocker.DockerContainer{},
		ts:                  time.Now(),
		err:                 errors.New("Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?"),
		health:              apiv1.HealthStateTypeHealthy,
		reason:              "connection error to docker daemon -- Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?",
	}

	comp.lastMu.Lock()
	comp.lastCheckResult = mockData
	comp.lastMu.Unlock()

	// Get states and verify error handling with ignoreConnectionErrors=true
	states := comp.LastHealthStates()
	assert.Equal(t, 1, len(states))
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health) // Should be healthy because we're ignoring connection errors

	// Create a new component that doesn't ignore connection errors
	c2, err := New(gpudInstance)
	require.NoError(t, err)
	comp2, ok := c2.(*component)
	require.True(t, ok)
	comp2.ignoreConnectionErrors = false

	mockData.health = apiv1.HealthStateTypeUnhealthy
	comp2.lastMu.Lock()
	comp2.lastCheckResult = mockData
	comp2.lastMu.Unlock()

	// Get states and verify error handling with ignoreConnectionErrors=false
	states = comp2.LastHealthStates()
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, states[0].Health) // Should be unhealthy because we're not ignoring connection errors

	// Test with client version newer than daemon error
	mockData = &checkResult{
		DockerServiceActive: false,
		Containers: []pkgdocker.DockerContainer{
			{ID: "test-id"},
		},
		ts:     time.Now(),
		err:    errors.New("Error response from daemon: client version 1.44 is too new. Maximum supported API version is 1.43"),
		health: apiv1.HealthStateTypeUnhealthy,
		reason: "not supported; Error response from daemon: client version 1.44 is too new. Maximum supported API version is 1.43 (needs upgrading docker daemon in the host)",
	}

	comp.lastMu.Lock()
	comp.lastCheckResult = mockData
	comp.lastMu.Unlock()

	// Get states and verify special error message
	states = comp.LastHealthStates()
	assert.Equal(t, 1, len(states))
	assert.Contains(t, states[0].Reason, "not supported")
	assert.Contains(t, states[0].Reason, "needs upgrading docker daemon")
}

// TestDirectCheckOnce directly tests the CheckOnce method with various conditions
func TestDirectCheckOnce(t *testing.T) {
	ctx := context.Background()

	// Test case 1: Docker is running successfully
	t.Run("Docker running successfully", func(t *testing.T) {
		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return true
			},
			listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
				return []pkgdocker.DockerContainer{{ID: "container1", Name: "test-container-1"}}, nil
			},
			lastCheckResult: &checkResult{},
		}

		// Call CheckOnce
		_ = comp.Check()

		// Verify data was saved
		comp.lastMu.RLock()
		assert.NotNil(t, comp.lastCheckResult)
		now := time.Now()
		assert.True(t, comp.lastCheckResult.ts.After(now.Add(-5*time.Second)), "Timestamp should be recent")
		assert.True(t, comp.lastCheckResult.ts.Before(now.Add(5*time.Second)), "Timestamp should be recent")
		comp.lastMu.RUnlock()
	})

	// Test case 2: Docker service is not active
	t.Run("Docker service not active", func(t *testing.T) {
		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkServiceActiveFunc: func() (bool, error) {
				return false, nil
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return true
			},
			lastCheckResult: &checkResult{},
		}

		// Call CheckOnce
		_ = comp.Check()

		// Verify error handling
		comp.lastMu.RLock()
		assert.False(t, comp.lastCheckResult.DockerServiceActive)
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, comp.lastCheckResult.health)
		assert.Contains(t, comp.lastCheckResult.reason, "docker service is not active")
		comp.lastMu.RUnlock()
	})

	// Test case 3: Docker is not running
	t.Run("Docker not running", func(t *testing.T) {
		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return false
			},
			lastCheckResult: &checkResult{},
		}

		// Call CheckOnce
		_ = comp.Check()

		// Verify error handling
		comp.lastMu.RLock()
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, comp.lastCheckResult.health)
		assert.Contains(t, comp.lastCheckResult.reason, "docker installed but docker is not running")
		comp.lastMu.RUnlock()
	})

	// Test case 4: Error listing containers
	t.Run("Error listing containers", func(t *testing.T) {
		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return true
			},
			checkServiceActiveFunc: func() (bool, error) {
				return true, nil
			},
			listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
				return nil, errors.New("listing error")
			},
			lastCheckResult: &checkResult{},
		}

		// Call CheckOnce
		_ = comp.Check()

		// Verify error handling
		comp.lastMu.RLock()
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, comp.lastCheckResult.health)
		assert.Contains(t, comp.lastCheckResult.reason, "error listing containers")
		comp.lastMu.RUnlock()
	})

	// Test case 5: Client version newer than daemon
	t.Run("Client version newer than daemon", func(t *testing.T) {
		versionErr := errors.New("Error response from daemon: client version 1.44 is too new. Maximum supported API version is 1.43")

		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return true
			},
			checkServiceActiveFunc: func() (bool, error) {
				return true, nil
			},
			listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
				return nil, versionErr
			},
			lastCheckResult: &checkResult{},
		}

		// Call CheckOnce
		_ = comp.Check()

		// Verify special error handling
		comp.lastMu.RLock()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, comp.lastCheckResult.health)
		assert.Contains(t, comp.lastCheckResult.reason, "not supported")
		assert.Contains(t, comp.lastCheckResult.reason, "needs upgrading docker daemon")
		comp.lastMu.RUnlock()
	})

	// Test case 6: Connection error with ignoreConnectionErrors=true
	t.Run("Connection error ignored", func(t *testing.T) {
		connErr := errors.New("Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?")

		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return true
			},
			checkServiceActiveFunc: func() (bool, error) {
				return true, nil
			},
			listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
				return nil, connErr
			},
			ignoreConnectionErrors: true,
			lastCheckResult:        &checkResult{},
		}

		// Call CheckOnce
		_ = comp.Check()

		// Verify connection error handling with ignoreConnectionErrors=true
		comp.lastMu.RLock()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, comp.lastCheckResult.health)
		assert.Contains(t, comp.lastCheckResult.reason, "connection error to docker daemon")
		comp.lastMu.RUnlock()
	})

	// Test case 7: Connection error with ignoreConnectionErrors=false
	t.Run("Connection error not ignored", func(t *testing.T) {
		connErr := errors.New("Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?")

		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return true
			},
			checkServiceActiveFunc: func() (bool, error) {
				return true, nil
			},
			listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
				return nil, connErr
			},
			ignoreConnectionErrors: false,
			lastCheckResult:        &checkResult{},
		}

		// Call CheckOnce
		_ = comp.Check()

		// Verify connection error handling with ignoreConnectionErrors=false
		comp.lastMu.RLock()
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, comp.lastCheckResult.health)
		assert.Contains(t, comp.lastCheckResult.reason, "connection error to docker daemon")
		comp.lastMu.RUnlock()
	})

	// Test case 8: Successful container list
	t.Run("Successful container list", func(t *testing.T) {
		containers := []pkgdocker.DockerContainer{
			{ID: "container1", Name: "test-container-1"},
			{ID: "container2", Name: "test-container-2"},
		}

		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return true
			},
			checkServiceActiveFunc: func() (bool, error) {
				return true, nil
			},
			listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
				return containers, nil
			},
			lastCheckResult: &checkResult{},
		}

		// Call CheckOnce
		_ = comp.Check()

		// Verify successful container list
		comp.lastMu.RLock()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, comp.lastCheckResult.health)
		assert.Equal(t, containers, comp.lastCheckResult.Containers)
		assert.Contains(t, comp.lastCheckResult.reason, "ok")
		comp.lastMu.RUnlock()
	})
}

func TestDataMarshalJSON(t *testing.T) {
	// Create a test container
	container := pkgdocker.DockerContainer{
		ID:    "test-id",
		Name:  "test-name",
		Image: "test-image",
	}

	cr := &checkResult{
		DockerServiceActive: true,
		Containers:          []pkgdocker.DockerContainer{container},
		ts:                  time.Now(),
		err:                 nil,
	}

	// Marshal to JSON
	jsonData, err := json.Marshal(cr)
	require.NoError(t, err)

	// Check for presence of key fields
	assert.Contains(t, string(jsonData), "test-id")
	assert.Contains(t, string(jsonData), "test-name")
	assert.Contains(t, string(jsonData), "test-image")
	assert.Contains(t, string(jsonData), "docker_service_active")
	assert.Contains(t, string(jsonData), "containers")

	// Unmarshal to verify the structure
	var decoded struct {
		DockerServiceActive bool                        `json:"docker_service_active"`
		Containers          []pkgdocker.DockerContainer `json:"containers"`
	}

	err = json.Unmarshal(jsonData, &decoded)
	require.NoError(t, err)

	// Verify structure and content
	assert.True(t, decoded.DockerServiceActive)
	require.Len(t, decoded.Containers, 1)
	assert.Equal(t, container.ID, decoded.Containers[0].ID)
	assert.Equal(t, container.Name, decoded.Containers[0].Name)
	assert.Equal(t, container.Image, decoded.Containers[0].Image)
}

func TestCheckResultString(t *testing.T) {
	// Test with nil
	var nilResult *checkResult
	assert.Equal(t, "", nilResult.String())

	// Test with empty containers
	emptyResult := &checkResult{
		Containers: []pkgdocker.DockerContainer{},
	}
	assert.Equal(t, "no container found", emptyResult.String())

	// Test with containers
	containersResult := &checkResult{
		Containers: []pkgdocker.DockerContainer{
			{ID: "id1", Name: "name1", Image: "image1", State: "running"},
			{ID: "id2", Name: "name2", Image: "image2", State: "stopped"},
		},
	}
	stringOutput := containersResult.String()

	// Table header checks (case-insensitive)
	assert.Regexp(t, "(?i)id", stringOutput)
	assert.Regexp(t, "(?i)name", stringOutput)
	assert.Regexp(t, "(?i)image", stringOutput)
	assert.Regexp(t, "(?i)state", stringOutput)

	// Content checks (case-sensitive)
	assert.Contains(t, stringOutput, "id1")
	assert.Contains(t, stringOutput, "name1")
	assert.Contains(t, stringOutput, "image1")
	assert.Contains(t, stringOutput, "running")
	assert.Contains(t, stringOutput, "id2")
	assert.Contains(t, stringOutput, "name2")
	assert.Contains(t, stringOutput, "image2")
	assert.Contains(t, stringOutput, "stopped")
}

func TestCheckResultSummary(t *testing.T) {
	// Test with nil
	var nilResult *checkResult
	assert.Equal(t, "", nilResult.Summary())

	// Test with reason
	result := &checkResult{
		reason: "test reason summary",
	}
	assert.Equal(t, "test reason summary", result.Summary())
}

func TestCheckResultHealthStateType(t *testing.T) {
	// Test with nil
	var nilResult *checkResult
	assert.Equal(t, apiv1.HealthStateType(""), nilResult.HealthStateType())

	// Test with health state
	result := &checkResult{
		health: apiv1.HealthStateTypeHealthy,
	}
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())

	// Test with unhealthy state
	result = &checkResult{
		health: apiv1.HealthStateTypeUnhealthy,
	}
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.HealthStateType())
}

// TestCheckErrorHandling tests the specific error handling logic in the Check method
// for the lines where cr.err != nil and docker client version mismatch
func TestCheckErrorHandling(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name                   string
		listContainersError    error
		expectedHealth         apiv1.HealthStateType
		expectedReasonContains string
		ignoreConnectionErrors bool
		shouldReturnEarly      bool
	}{
		{
			name:                   "General error listing containers",
			listContainersError:    errors.New("some general error"),
			expectedHealth:         apiv1.HealthStateTypeUnhealthy,
			expectedReasonContains: "error listing containers",
			ignoreConnectionErrors: true,
			shouldReturnEarly:      false,
		},
		{
			name:                   "Docker client version newer than daemon",
			listContainersError:    errors.New("Error response from daemon: client version 1.44 is too new. Maximum supported API version is 1.43"),
			expectedHealth:         apiv1.HealthStateTypeHealthy,
			expectedReasonContains: "not supported; needs upgrading docker daemon in the host",
			ignoreConnectionErrors: true,
			shouldReturnEarly:      true,
		},
		{
			name:                   "Docker client version newer than daemon - different version",
			listContainersError:    errors.New("Error response from daemon: client version 1.45 is too new. Maximum supported API version is 1.42"),
			expectedHealth:         apiv1.HealthStateTypeHealthy,
			expectedReasonContains: "not supported; needs upgrading docker daemon in the host",
			ignoreConnectionErrors: false,
			shouldReturnEarly:      true,
		},
		{
			name:                   "Connection error - ignore enabled",
			listContainersError:    errors.New("Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?"),
			expectedHealth:         apiv1.HealthStateTypeHealthy,
			expectedReasonContains: "connection error to docker daemon",
			ignoreConnectionErrors: true,
			shouldReturnEarly:      false,
		},
		{
			name:                   "Connection error - ignore disabled",
			listContainersError:    errors.New("Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?"),
			expectedHealth:         apiv1.HealthStateTypeUnhealthy,
			expectedReasonContains: "connection error to docker daemon",
			ignoreConnectionErrors: false,
			shouldReturnEarly:      false,
		},
		{
			name:                   "Connection error - daemon running check",
			listContainersError:    errors.New("Is the docker daemon running?"),
			expectedHealth:         apiv1.HealthStateTypeHealthy,
			expectedReasonContains: "connection error to docker daemon",
			ignoreConnectionErrors: true,
			shouldReturnEarly:      false,
		},
		{
			name:                   "Network timeout error",
			listContainersError:    errors.New("network timeout"),
			expectedHealth:         apiv1.HealthStateTypeUnhealthy,
			expectedReasonContains: "error listing containers",
			ignoreConnectionErrors: true,
			shouldReturnEarly:      false,
		},
		{
			name:                   "Permission denied error",
			listContainersError:    errors.New("permission denied while trying to connect to the Docker daemon socket"),
			expectedHealth:         apiv1.HealthStateTypeUnhealthy,
			expectedReasonContains: "error listing containers",
			ignoreConnectionErrors: true,
			shouldReturnEarly:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			comp := &component{
				ctx:    ctx,
				cancel: func() {},
				checkDependencyInstalledFunc: func() bool {
					return true
				},
				checkDockerRunningFunc: func(context.Context) bool {
					return true
				},
				checkServiceActiveFunc: func() (bool, error) {
					return true, nil
				},
				listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
					return nil, tt.listContainersError
				},
				ignoreConnectionErrors: tt.ignoreConnectionErrors,
				lastCheckResult:        &checkResult{},
			}

			result := comp.Check()
			cr, ok := result.(*checkResult)
			require.True(t, ok)

			// Verify the error was captured
			assert.NotNil(t, cr.err)
			assert.Equal(t, tt.listContainersError.Error(), cr.err.Error())

			// Verify health state
			assert.Equal(t, tt.expectedHealth, cr.health)

			// Verify reason contains expected text
			assert.Contains(t, cr.reason, tt.expectedReasonContains)

			// For docker client version errors, verify early return behavior
			if tt.shouldReturnEarly {
				assert.Equal(t, "not supported; needs upgrading docker daemon in the host", cr.reason)
			}
		})
	}
}

// TestCheckErrorHandlingEdgeCases tests edge cases in the error handling logic
func TestCheckErrorHandlingEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("Docker client version error with partial match", func(t *testing.T) {
		// This should not match the version error pattern
		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return true
			},
			checkServiceActiveFunc: func() (bool, error) {
				return true, nil
			},
			listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
				return nil, errors.New("client version 1.44 but not the full pattern")
			},
			ignoreConnectionErrors: true,
			lastCheckResult:        &checkResult{},
		}

		result := comp.Check()
		cr, ok := result.(*checkResult)
		require.True(t, ok)

		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.health)
		assert.Contains(t, cr.reason, "error listing containers")
		assert.NotContains(t, cr.reason, "not supported")
	})

	t.Run("Mixed error patterns - connection error takes precedence", func(t *testing.T) {
		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return true
			},
			checkServiceActiveFunc: func() (bool, error) {
				return true, nil
			},
			listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
				return nil, errors.New("Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running? client version might be newer")
			},
			ignoreConnectionErrors: true,
			lastCheckResult:        &checkResult{},
		}

		result := comp.Check()
		cr, ok := result.(*checkResult)
		require.True(t, ok)

		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)
		assert.Contains(t, cr.reason, "connection error to docker daemon")
	})

	t.Run("Error with empty message", func(t *testing.T) {
		comp := &component{
			ctx:    ctx,
			cancel: func() {},
			checkDependencyInstalledFunc: func() bool {
				return true
			},
			checkDockerRunningFunc: func(context.Context) bool {
				return true
			},
			checkServiceActiveFunc: func() (bool, error) {
				return true, nil
			},
			listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
				return nil, errors.New("")
			},
			ignoreConnectionErrors: true,
			lastCheckResult:        &checkResult{},
		}

		result := comp.Check()
		cr, ok := result.(*checkResult)
		require.True(t, ok)

		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.health)
		assert.Contains(t, cr.reason, "error listing containers")
	})
}

// TestCheckDockerClientVersionErrorHandling specifically tests the docker client version error handling
func TestCheckDockerClientVersionErrorHandling(t *testing.T) {
	ctx := context.Background()

	versionErrors := []string{
		"Error response from daemon: client version 1.44 is too new. Maximum supported API version is 1.43",
		"Error response from daemon: client version 1.45 is too new. Maximum supported API version is 1.44",
		"Error response from daemon: client version 2.0 is too new. Maximum supported API version is 1.43",
	}

	for i, errMsg := range versionErrors {
		t.Run(fmt.Sprintf("Version error case %d", i+1), func(t *testing.T) {
			comp := &component{
				ctx:    ctx,
				cancel: func() {},
				checkDependencyInstalledFunc: func() bool {
					return true
				},
				checkDockerRunningFunc: func(context.Context) bool {
					return true
				},
				checkServiceActiveFunc: func() (bool, error) {
					return true, nil
				},
				listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
					return nil, errors.New(errMsg)
				},
				ignoreConnectionErrors: false, // This shouldn't matter for version errors
				lastCheckResult:        &checkResult{},
			}

			result := comp.Check()
			cr, ok := result.(*checkResult)
			require.True(t, ok)

			// Verify the version error is handled specially
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)
			assert.Equal(t, "not supported; needs upgrading docker daemon in the host", cr.reason)
			assert.NotNil(t, cr.err)
			assert.Equal(t, errMsg, cr.err.Error())
		})
	}
}

// TestCheckErrorHandlingWithSuccessfulScenario tests the successful scenario for comparison
func TestCheckErrorHandlingWithSuccessfulScenario(t *testing.T) {
	ctx := context.Background()

	comp := &component{
		ctx:    ctx,
		cancel: func() {},
		checkDependencyInstalledFunc: func() bool {
			return true
		},
		checkDockerRunningFunc: func(context.Context) bool {
			return true
		},
		checkServiceActiveFunc: func() (bool, error) {
			return true, nil
		},
		listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
			return []pkgdocker.DockerContainer{
				{ID: "container1", Name: "test-container-1"},
				{ID: "container2", Name: "test-container-2"},
			}, nil
		},
		ignoreConnectionErrors: true,
		lastCheckResult:        &checkResult{},
	}

	result := comp.Check()
	cr, ok := result.(*checkResult)
	require.True(t, ok)

	// Verify successful scenario
	assert.Nil(t, cr.err)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)
	assert.Equal(t, "ok", cr.reason)
	assert.Len(t, cr.Containers, 2)
}

func TestComponentIsSupported(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{RootCtx: ctx}
	c, err := New(gpudInstance)
	require.NoError(t, err)
	assert.True(t, c.IsSupported())
}

func TestNewDefaultCheckServiceActiveFunc(t *testing.T) {
	ctx := context.Background()
	gpudInstance := &components.GPUdInstance{RootCtx: ctx}
	c, err := New(gpudInstance)
	require.NoError(t, err)

	comp, ok := c.(*component)
	require.True(t, ok)

	// the default constructor wires the systemd-based activeness check;
	// invoke it once to exercise the closure (the result depends on the host)
	_, _ = comp.checkServiceActiveFunc()
}

func TestCheckResultComponentName(t *testing.T) {
	cr := &checkResult{}
	assert.Equal(t, Name, cr.ComponentName())
}

func TestComponentStartExitsOnCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before Start so the run loop exits via ctx.Done

	c := &component{
		ctx:                          ctx,
		cancel:                       cancel,
		checkDependencyInstalledFunc: func() bool { return false },
		checkDockerRunningFunc:       func(context.Context) bool { return false },
		checkServiceActiveFunc:       func() (bool, error) { return false, nil },
		listContainersFunc: func(context.Context) ([]pkgdocker.DockerContainer, error) {
			return nil, nil
		},
	}

	require.NoError(t, c.Start())

	// the first Check runs immediately before the loop blocks on ctx.Done
	require.Eventually(t, func() bool {
		c.lastMu.RLock()
		defer c.lastMu.RUnlock()
		return c.lastCheckResult != nil
	}, 3*time.Second, 10*time.Millisecond)
}

func TestComponentStartTickerRechecks(t *testing.T) {
	mockey.PatchConvey("ticker triggers a Docker health recheck", t, func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		ticks := make(chan time.Time, 1)
		ticker.C = ticks
		mockey.Mock(time.NewTicker).To(func(_ time.Duration) *time.Ticker {
			return ticker
		}).Build()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := make(chan int, 2)
		callCount := 0 // Only the background check calls this function.
		c := &component{
			ctx:    ctx,
			cancel: cancel,
			checkDependencyInstalledFunc: func() bool {
				callCount++
				calls <- callCount
				return callCount > 1
			},
			checkDockerRunningFunc: func(context.Context) bool { return false },
		}

		waitCall := func(want int) {
			t.Helper()
			select {
			case got := <-calls:
				require.Equal(t, want, got)
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for Docker check")
			}
		}
		waitResult := func(want apiv1.HealthStateType) *checkResult {
			t.Helper()
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				c.lastMu.RLock()
				result := c.lastCheckResult
				c.lastMu.RUnlock()
				if result != nil && result.HealthStateType() == want {
					return result
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("timed out waiting for Docker health result")
			return nil
		}

		require.NoError(t, c.Start())
		waitCall(1)
		first := waitResult(apiv1.HealthStateTypeHealthy)
		assert.Equal(t, "docker not installed", first.Summary())

		ticks <- time.Now()
		waitCall(2)
		second := waitResult(apiv1.HealthStateTypeUnhealthy)
		assert.Equal(t, "docker installed but docker is not running", second.Summary())
	})
}
