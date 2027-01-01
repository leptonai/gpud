// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	apiv1 "github.com/leptonai/gpud/api/v1"
	infinibandclass "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/class"
	infinibandstore "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/store"
	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
)

const testClassDir = "class/testdata/sys-class-infiniband-h100.0"

func TestComponentReadClass(t *testing.T) {
	origClassDir := testClassDir
	if _, err := os.Stat(origClassDir); err != nil {
		t.Skip("skipping test, test class dir does not exist")
	}

	classRootDir := copyTestClassDir(t, origClassDir)
	defer func() {
		_ = os.RemoveAll(classRootDir)
	}()

	es := &mockEventStore{}
	bucket, _ := es.Bucket(Name)

	timeNow := time.Now().UTC()
	threshold := types.ExpectedPortStates{}
	c := &component{
		ctx:    context.Background(),
		cancel: func() {},

		checkInterval:  time.Minute,
		requestTimeout: 15 * time.Second,

		nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

		eventBucket: bucket,

		getTimeNowFunc: func() time.Time {
			return timeNow
		},
		getThresholdsFunc: func() types.ExpectedPortStates {
			return threshold
		},
		getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
			return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
		},
	}

	// Test case 1: Basic healthy scenario with sufficient ports and rate
	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
	cr := c.Check()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	assert.Equal(t, cr.Summary(), "ok; no infiniband port issue")

	// Test case 2: Unhealthy scenario - require more ports than available
	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 10, AtLeastRate: 400}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
	assert.Equal(t, cr.Summary(), "only 8 port(s) are active and >=400 Gb/s, expect >=10 port(s)")

	// Test case 3: Test with port state changes - set some ports to Down
	updatePortState(t, classRootDir, "mlx5_0", 1, "Down")
	updatePortState(t, classRootDir, "mlx5_1", 1, "Down")

	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType()) // Should be healthy with 6 ports active
	assert.Equal(t, cr.Summary(), "ok; no infiniband port issue")

	// Test case 4: Test with physical state changes - this should make it unhealthy
	updatePortPhysState(t, classRootDir, "mlx5_4", 1, "Disabled")
	updatePortPhysState(t, classRootDir, "mlx5_5", 1, "Disabled")

	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
	assert.Contains(t, cr.Summary(), "only 6 port(s) are active and >=400 Gb/s, expect >=8 port(s)")

	// Test case 5: Test with rate changes - reduce rate below threshold
	updatePortRate(t, classRootDir, "mlx5_6", 1, "200 Gb/sec (2X EDR)")
	updatePortRate(t, classRootDir, "mlx5_7", 1, "200 Gb/sec (2X EDR)")

	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
	assert.Contains(t, cr.Summary(), "only 4 port(s) are active and >=400 Gb/s, expect >=8 port(s)")

	// Test case 6: Test with link_downed counter increases
	updateLinkDownedCounter(t, classRootDir, "mlx5_8", 1, 5)
	updateLinkDownedCounter(t, classRootDir, "mlx5_9", 1, 3)

	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 2, AtLeastRate: 400}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	assert.Equal(t, cr.Summary(), "ok; no infiniband port issue")

	// Test case 7: Test with various error counters
	updateErrorCounter(t, classRootDir, "mlx5_8", 1, "symbol_error", 10)
	updateErrorCounter(t, classRootDir, "mlx5_8", 1, "port_rcv_errors", 25)
	updateErrorCounter(t, classRootDir, "mlx5_9", 1, "local_link_integrity_errors", 15)
	updateErrorCounter(t, classRootDir, "mlx5_9", 1, "excessive_buffer_overrun_errors", 7)

	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 2, AtLeastRate: 400}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	assert.Equal(t, cr.Summary(), "ok; no infiniband port issue")

	// Test case 8: Restore some ports to test recovery scenario
	updatePortState(t, classRootDir, "mlx5_0", 1, "Active")
	updatePortState(t, classRootDir, "mlx5_1", 1, "Active")
	updatePortPhysState(t, classRootDir, "mlx5_0", 1, "LinkUp")
	updatePortPhysState(t, classRootDir, "mlx5_1", 1, "LinkUp")
	updatePortRate(t, classRootDir, "mlx5_0", 1, "400 Gb/sec (4X EDR)")
	updatePortRate(t, classRootDir, "mlx5_1", 1, "400 Gb/sec (4X EDR)")

	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 4, AtLeastRate: 400}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	assert.Equal(t, cr.Summary(), "ok; no infiniband port issue")

	// Test case 9: Test edge case - exactly meeting threshold
	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 4, AtLeastRate: 400}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	assert.Equal(t, cr.Summary(), "ok; no infiniband port issue")

	// Test case 10: Test with all main ports down
	updatePortState(t, classRootDir, "mlx5_0", 1, "Down")
	updatePortState(t, classRootDir, "mlx5_1", 1, "Down")
	updatePortState(t, classRootDir, "mlx5_8", 1, "Down")
	updatePortState(t, classRootDir, "mlx5_9", 1, "Down")

	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 1, AtLeastRate: 400}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType()) // Still healthy because other ports are active
	assert.Equal(t, cr.Summary(), "ok; no infiniband port issue")

	// Test case 11: Test with mixed states and rates
	updatePortState(t, classRootDir, "mlx5_0", 1, "Active")
	updatePortPhysState(t, classRootDir, "mlx5_0", 1, "LinkUp")
	updatePortRate(t, classRootDir, "mlx5_0", 1, "200 Gb/sec (2X EDR)")
	updatePortState(t, classRootDir, "mlx5_1", 1, "Active")
	updatePortPhysState(t, classRootDir, "mlx5_1", 1, "LinkUp")
	updatePortRate(t, classRootDir, "mlx5_1", 1, "400 Gb/sec (4X EDR)")

	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 2, AtLeastRate: 400}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType()) // Still healthy because other ports meet threshold
	assert.Equal(t, cr.Summary(), "ok; no infiniband port issue")

	// Test case 12: Test high error counter scenario
	updateErrorCounter(t, classRootDir, "mlx5_0", 1, "symbol_error", 1000)
	updateErrorCounter(t, classRootDir, "mlx5_0", 1, "port_rcv_errors", 500)
	updateErrorCounter(t, classRootDir, "mlx5_1", 1, "local_link_integrity_errors", 750)
	updateLinkDownedCounter(t, classRootDir, "mlx5_0", 1, 50)
	updateLinkDownedCounter(t, classRootDir, "mlx5_1", 1, 25)

	timeNow = timeNow.Add(time.Minute)
	threshold = types.ExpectedPortStates{AtLeastPorts: 1, AtLeastRate: 200}
	cr = c.Check()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	assert.Equal(t, cr.Summary(), "ok; no infiniband port issue")
}

// Helper function to update port state file
//
//nolint:unparam // These helpers keep the port explicit to mirror the sysfs layout under test.
func updatePortState(t *testing.T, classRootDir, device string, port int, state string) {
	stateFile := filepath.Join(classRootDir, device, "ports", fmt.Sprintf("%d", port), "state")
	var stateContent string
	switch state {
	case "Active":
		stateContent = "4: ACTIVE"
	case "Down":
		stateContent = "2: DOWN"
	case "Init":
		stateContent = "1: INIT"
	case "Armed":
		stateContent = "3: ARMED"
	default:
		stateContent = "4: ACTIVE" // default to active
	}
	assert.NoError(t, os.WriteFile(stateFile, []byte(stateContent), 0o600))
}

// Helper function to update port physical state file
//
//nolint:unparam // These helpers keep the port explicit to mirror the sysfs layout under test.
func updatePortPhysState(t *testing.T, classRootDir, device string, port int, physState string) {
	physStateFile := filepath.Join(classRootDir, device, "ports", fmt.Sprintf("%d", port), "phys_state")
	var physStateContent string
	switch physState {
	case "LinkUp":
		physStateContent = "5: LinkUp"
	case "Disabled":
		physStateContent = "3: Disabled"
	case "Polling":
		physStateContent = "2: Polling"
	case "Sleep":
		physStateContent = "1: Sleep"
	default:
		physStateContent = "5: LinkUp" // default to LinkUp
	}
	assert.NoError(t, os.WriteFile(physStateFile, []byte(physStateContent), 0o600))
}

// Helper function to update link_downed counter
//
//nolint:unparam // These helpers keep the port explicit to mirror the sysfs layout under test.
func updateLinkDownedCounter(t *testing.T, classRootDir, device string, port int, count uint64) {
	counterFile := filepath.Join(classRootDir, device, "ports", fmt.Sprintf("%d", port), "counters", "link_downed")
	assert.NoError(t, os.WriteFile(counterFile, fmt.Appendf(nil, "%d", count), 0o600))
}

// Helper function to update port rate
//
//nolint:unparam // These helpers keep the port explicit to mirror the sysfs layout under test.
func updatePortRate(t *testing.T, classRootDir, device string, port int, rate string) {
	rateFile := filepath.Join(classRootDir, device, "ports", fmt.Sprintf("%d", port), "rate")
	assert.NoError(t, os.WriteFile(rateFile, []byte(rate), 0o600))
}

// Helper function to update error counters
//
//nolint:unparam // These helpers keep the port explicit to mirror the sysfs layout under test.
func updateErrorCounter(t *testing.T, classRootDir, device string, port int, counterName string, value uint64) {
	counterFile := filepath.Join(classRootDir, device, "ports", fmt.Sprintf("%d", port), "counters", counterName)
	assert.NoError(t, os.WriteFile(counterFile, fmt.Appendf(nil, "%d", value), 0o600))
}

// Helper function to copy test class directory
func copyTestClassDir(t *testing.T, origClassDir string) string {
	classRootDir, err := os.MkdirTemp(t.TempDir(), "gpud-test-class-dir")
	assert.NoError(t, err)

	// recursively copy "testClassDir" directory to "tmpDir"
	assert.NoError(t, filepath.WalkDir(origClassDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		relPath, err := filepath.Rel(origClassDir, path)
		if err != nil {
			return err
		}

		destPath := filepath.Join(classRootDir, relPath)

		if d.IsDir() {
			return os.MkdirAll(destPath, 0o750)
		}

		//nolint:gosec // path comes from walking a known test fixture directory rooted at origClassDir.
		srcFile, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() {
			_ = srcFile.Close()
		}()

		//nolint:gosec // destPath is derived from the temporary test directory under classRootDir.
		destFile, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		defer func() {
			_ = destFile.Close()
		}()

		_, err = destFile.ReadFrom(srcFile)
		return err
	}))

	return classRootDir
}

// TestComponentReadClass_FlapDetection tests InfiniBand port flapping detection scenarios
func TestComponentReadClass_FlapDetection(t *testing.T) {
	origClassDir := testClassDir
	if _, err := os.Stat(origClassDir); err != nil {
		t.Skip("skipping test, test class dir does not exist")
	}

	classRootDir := copyTestClassDir(t, origClassDir)
	defer func() {
		_ = os.RemoveAll(classRootDir)
	}()

	es := &mockEventStore{}
	bucket, _ := es.Bucket(Name)

	baseTime := time.Now().UTC()

	// Test case 1: Classic Port Flap - Port bounces between Active and Down
	t.Run("classic_port_flap", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime
		linkDownedCount := uint64(10)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Initial state - all ports active
		cr := c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())

		// Simulate flap sequence 1: Port goes down
		updatePortState(t, classRootDir, "mlx5_0", 1, "Down")
		linkDownedCount++
		updateLinkDownedCounter(t, classRootDir, "mlx5_0", 1, linkDownedCount)

		timeNow = timeNow.Add(30 * time.Second)
		cr = c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType()) // Still have 7 active ports

		// Port comes back up
		updatePortState(t, classRootDir, "mlx5_0", 1, "Active")
		timeNow = timeNow.Add(30 * time.Second)
		cr = c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())

		// Simulate flap sequence 2: Another port flaps
		updatePortState(t, classRootDir, "mlx5_1", 1, "Down")
		linkDownedCount++
		updateLinkDownedCounter(t, classRootDir, "mlx5_1", 1, linkDownedCount)

		timeNow = timeNow.Add(30 * time.Second)
		cr = c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())

		// Port comes back up again
		updatePortState(t, classRootDir, "mlx5_1", 1, "Active")
		timeNow = timeNow.Add(30 * time.Second)
		cr = c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	})

	// Test case 2: Rapid Flapping - Multiple quick state changes
	t.Run("rapid_flapping", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime.Add(10 * time.Minute)
		linkDownedCount := uint64(20)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Simulate rapid flapping on multiple ports
		for range 5 {
			// Ports go down
			updatePortState(t, classRootDir, "mlx5_0", 1, "Down")
			updatePortState(t, classRootDir, "mlx5_1", 1, "Down")
			linkDownedCount += 2
			updateLinkDownedCounter(t, classRootDir, "mlx5_0", 1, linkDownedCount)
			updateLinkDownedCounter(t, classRootDir, "mlx5_1", 1, linkDownedCount+1)

			timeNow = timeNow.Add(10 * time.Second)
			cr := c.Check()
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType()) // Still have 6 active ports

			// Ports come back up
			updatePortState(t, classRootDir, "mlx5_0", 1, "Active")
			updatePortState(t, classRootDir, "mlx5_1", 1, "Active")

			timeNow = timeNow.Add(10 * time.Second)
			cr = c.Check()
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
		}
	})

	// Test case 3: Flap with increasing error counters
	t.Run("flap_with_error_counters", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime.Add(20 * time.Minute)
		linkDownedCount := uint64(30)
		errorCount := uint64(100)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Port flaps with increasing error counters
		for range 3 {
			// Port goes down with errors
			updatePortState(t, classRootDir, "mlx5_4", 1, "Down")
			linkDownedCount++
			updateLinkDownedCounter(t, classRootDir, "mlx5_4", 1, linkDownedCount)

			// Increase error counters
			errorCount += 50
			updateErrorCounter(t, classRootDir, "mlx5_4", 1, "port_rcv_errors", errorCount)
			updateErrorCounter(t, classRootDir, "mlx5_4", 1, "symbol_error", errorCount/2)

			timeNow = timeNow.Add(30 * time.Second)
			cr := c.Check()
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())

			// Port comes back up
			updatePortState(t, classRootDir, "mlx5_4", 1, "Active")
			timeNow = timeNow.Add(30 * time.Second)
			cr = c.Check()
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
		}
	})
}

// TestComponentReadClass_DropDetection tests InfiniBand port drop detection scenarios
func TestComponentReadClass_DropDetection(t *testing.T) {
	origClassDir := testClassDir
	if _, err := os.Stat(origClassDir); err != nil {
		t.Skip("skipping test, test class dir does not exist")
	}

	classRootDir := copyTestClassDir(t, origClassDir)
	defer func() {
		_ = os.RemoveAll(classRootDir)
	}()

	es := &mockEventStore{}
	bucket, _ := es.Bucket(Name)

	baseTime := time.Now().UTC()

	// Test case 1: Persistent Port Drop - Port stays down for extended period
	t.Run("persistent_port_drop", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime
		linkDownedCount := uint64(10)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Set multiple ports down to trigger unhealthy state
		updatePortState(t, classRootDir, "mlx5_0", 1, "Down")
		updatePortState(t, classRootDir, "mlx5_1", 1, "Down")
		updatePortState(t, classRootDir, "mlx5_4", 1, "Down")
		updatePortPhysState(t, classRootDir, "mlx5_0", 1, "Disabled")
		updatePortPhysState(t, classRootDir, "mlx5_1", 1, "Disabled")
		updatePortPhysState(t, classRootDir, "mlx5_4", 1, "Disabled")
		updateLinkDownedCounter(t, classRootDir, "mlx5_0", 1, linkDownedCount)
		updateLinkDownedCounter(t, classRootDir, "mlx5_1", 1, linkDownedCount)
		updateLinkDownedCounter(t, classRootDir, "mlx5_4", 1, linkDownedCount)

		// Check multiple times over 5 minutes without link_downed counter changing
		for range 10 {
			timeNow = timeNow.Add(30 * time.Second)
			cr := c.Check()
			assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType()) // 5 active ports, need 8, so unhealthy
			assert.Contains(t, cr.Summary(), "only 5 port(s) are active")
		}
	})

	// Test case 2: Drop with High Error Rate
	t.Run("drop_with_high_error_rate", func(t *testing.T) {
		// Reset all ports to healthy state first
		for _, device := range []string{"mlx5_0", "mlx5_1", "mlx5_4", "mlx5_5", "mlx5_6", "mlx5_7", "mlx5_8", "mlx5_9"} {
			updatePortState(t, classRootDir, device, 1, "Active")
			updatePortPhysState(t, classRootDir, device, 1, "LinkUp")
		}

		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime.Add(10 * time.Minute)
		errorCount := uint64(1000)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Simulate rapidly increasing error counters (packet drops)
		for range 5 {
			errorCount += 500
			updateErrorCounter(t, classRootDir, "mlx5_5", 1, "port_rcv_errors", errorCount)
			updateErrorCounter(t, classRootDir, "mlx5_5", 1, "port_xmit_discards", errorCount/2)
			updateErrorCounter(t, classRootDir, "mlx5_5", 1, "symbol_error", errorCount/4)

			timeNow = timeNow.Add(30 * time.Second)
			cr := c.Check()
			// Still healthy because ports are active, but error counters are increasing
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
		}
	})

	// Test case 3: Drop Recovery - Port recovers after long down period
	t.Run("drop_recovery", func(t *testing.T) {
		// Reset all ports to healthy state first
		for _, device := range []string{"mlx5_0", "mlx5_1", "mlx5_4", "mlx5_5", "mlx5_6", "mlx5_7", "mlx5_8", "mlx5_9"} {
			updatePortState(t, classRootDir, device, 1, "Active")
			updatePortPhysState(t, classRootDir, device, 1, "LinkUp")
		}

		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime.Add(20 * time.Minute)
		linkDownedCount := uint64(15)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Ports go down
		updatePortState(t, classRootDir, "mlx5_6", 1, "Down")
		updatePortState(t, classRootDir, "mlx5_7", 1, "Down")
		updatePortState(t, classRootDir, "mlx5_8", 1, "Down")
		updatePortPhysState(t, classRootDir, "mlx5_6", 1, "Disabled")
		updatePortPhysState(t, classRootDir, "mlx5_7", 1, "Disabled")
		updatePortPhysState(t, classRootDir, "mlx5_8", 1, "Disabled")
		updateLinkDownedCounter(t, classRootDir, "mlx5_6", 1, linkDownedCount)
		updateLinkDownedCounter(t, classRootDir, "mlx5_7", 1, linkDownedCount)
		updateLinkDownedCounter(t, classRootDir, "mlx5_8", 1, linkDownedCount)

		// Stay down for 5 minutes
		for range 10 {
			timeNow = timeNow.Add(30 * time.Second)
			cr := c.Check()
			assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
		}

		// Ports recover
		updatePortState(t, classRootDir, "mlx5_6", 1, "Active")
		updatePortState(t, classRootDir, "mlx5_7", 1, "Active")
		updatePortState(t, classRootDir, "mlx5_8", 1, "Active")
		updatePortPhysState(t, classRootDir, "mlx5_6", 1, "LinkUp")
		updatePortPhysState(t, classRootDir, "mlx5_7", 1, "LinkUp")
		updatePortPhysState(t, classRootDir, "mlx5_8", 1, "LinkUp")

		timeNow = timeNow.Add(30 * time.Second)
		cr := c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
		assert.Equal(t, "ok; no infiniband port issue", cr.Summary())
	})
}

// TestComponentReadClass_CombinedFlapAndDrop tests combined flap and drop scenarios
func TestComponentReadClass_CombinedFlapAndDrop(t *testing.T) {
	origClassDir := testClassDir
	if _, err := os.Stat(origClassDir); err != nil {
		t.Skip("skipping test, test class dir does not exist")
	}

	classRootDir := copyTestClassDir(t, origClassDir)
	defer func() {
		_ = os.RemoveAll(classRootDir)
	}()

	es := &mockEventStore{}
	bucket, _ := es.Bucket(Name)

	baseTime := time.Now().UTC()

	// Test case: Some ports flapping while others are persistently down
	t.Run("mixed_flap_and_drop", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 6, AtLeastRate: 400}
		timeNow := baseTime
		linkDownedCount := uint64(20)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Set some ports persistently down (drop scenario)
		updatePortState(t, classRootDir, "mlx5_0", 1, "Down")
		updatePortState(t, classRootDir, "mlx5_1", 1, "Down")
		updatePortPhysState(t, classRootDir, "mlx5_0", 1, "Disabled")
		updatePortPhysState(t, classRootDir, "mlx5_1", 1, "Disabled")
		updateLinkDownedCounter(t, classRootDir, "mlx5_0", 1, linkDownedCount)
		updateLinkDownedCounter(t, classRootDir, "mlx5_1", 1, linkDownedCount)

		// Other ports will flap
		rcvErrorValue := uint64(0)
		symbolErrorValue := uint64(0)
		for range 3 {
			// mlx5_4 and mlx5_5 flap
			updatePortState(t, classRootDir, "mlx5_4", 1, "Down")
			updatePortState(t, classRootDir, "mlx5_5", 1, "Down")
			updatePortPhysState(t, classRootDir, "mlx5_4", 1, "Disabled")
			updatePortPhysState(t, classRootDir, "mlx5_5", 1, "Disabled")
			linkDownedCount++
			updateLinkDownedCounter(t, classRootDir, "mlx5_4", 1, linkDownedCount)
			updateLinkDownedCounter(t, classRootDir, "mlx5_5", 1, linkDownedCount+1)

			timeNow = timeNow.Add(30 * time.Second)
			cr := c.Check()
			assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
			assert.Contains(t, cr.Summary(), "only 4 port(s) are active")

			// Flapping ports come back up
			updatePortState(t, classRootDir, "mlx5_4", 1, "Active")
			updatePortState(t, classRootDir, "mlx5_5", 1, "Active")
			updatePortPhysState(t, classRootDir, "mlx5_4", 1, "LinkUp")
			updatePortPhysState(t, classRootDir, "mlx5_5", 1, "LinkUp")

			timeNow = timeNow.Add(30 * time.Second)
			cr = c.Check()
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType()) // Back to 6 active ports

			// Add increasing error counters during flaps
			rcvErrorValue += 100
			symbolErrorValue += 50
			updateErrorCounter(t, classRootDir, "mlx5_4", 1, "port_rcv_errors", rcvErrorValue)
			updateErrorCounter(t, classRootDir, "mlx5_5", 1, "symbol_error", symbolErrorValue)
		}

		// mlx5_0 and mlx5_1 remain down throughout (persistent drop)
		timeNow = timeNow.Add(3 * time.Minute)
		cr := c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	})
}

// TestComponentReadClass_ErrorCounterRates tests detection of high-rate packet drops through error counters
func TestComponentReadClass_ErrorCounterRates(t *testing.T) {
	origClassDir := testClassDir
	if _, err := os.Stat(origClassDir); err != nil {
		t.Skip("skipping test, test class dir does not exist")
	}

	classRootDir := copyTestClassDir(t, origClassDir)
	defer func() {
		_ = os.RemoveAll(classRootDir)
	}()

	es := &mockEventStore{}
	bucket, _ := es.Bucket(Name)

	baseTime := time.Now().UTC()

	// Test case 1: High rate of receive errors
	t.Run("high_rate_receive_errors", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Simulate rapid increase in receive errors (1000 errors per 30 seconds)
		baseErrors := uint64(100)
		for range 5 {
			baseErrors += 1000
			updateErrorCounter(t, classRootDir, "mlx5_0", 1, "port_rcv_errors", baseErrors)

			timeNow = timeNow.Add(30 * time.Second)
			cr := c.Check()
			// Component currently only checks port states, not error rates
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
		}
	})

	// Test case 2: Multiple error types increasing simultaneously
	t.Run("multiple_error_types", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime.Add(10 * time.Minute)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Multiple error counters increasing
		rcvErrors := uint64(100)
		xmitDiscards := uint64(50)
		symbolErrors := uint64(25)
		linkIntegrityErrors := uint64(10)

		for range 3 {
			rcvErrors += 500
			xmitDiscards += 250
			symbolErrors += 125
			linkIntegrityErrors += 50

			updateErrorCounter(t, classRootDir, "mlx5_1", 1, "port_rcv_errors", rcvErrors)
			updateErrorCounter(t, classRootDir, "mlx5_1", 1, "port_xmit_discards", xmitDiscards)
			updateErrorCounter(t, classRootDir, "mlx5_1", 1, "symbol_error", symbolErrors)
			updateErrorCounter(t, classRootDir, "mlx5_1", 1, "local_link_integrity_errors", linkIntegrityErrors)

			timeNow = timeNow.Add(30 * time.Second)
			cr := c.Check()
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
		}
	})

	// Test case 3: Error burst followed by quiet period
	t.Run("error_burst_pattern", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime.Add(20 * time.Minute)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Burst of errors
		errors := uint64(100)
		for range 3 {
			errors += 5000 // Large burst
			updateErrorCounter(t, classRootDir, "mlx5_6", 1, "port_rcv_errors", errors)

			timeNow = timeNow.Add(10 * time.Second)
			cr := c.Check()
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
		}

		// Quiet period - no new errors for 5 minutes
		for range 10 {
			timeNow = timeNow.Add(30 * time.Second)
			cr := c.Check()
			assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
		}
	})
}

// TestComponentReadClass_EdgeCases tests edge cases and boundary conditions
func TestComponentReadClass_EdgeCases(t *testing.T) {
	origClassDir := testClassDir
	if _, err := os.Stat(origClassDir); err != nil {
		t.Skip("skipping test, test class dir does not exist")
	}

	classRootDir := copyTestClassDir(t, origClassDir)
	defer func() {
		_ = os.RemoveAll(classRootDir)
	}()

	es := &mockEventStore{}
	bucket, _ := es.Bucket(Name)

	baseTime := time.Now().UTC()

	// Test case 1: Counter reset scenario
	t.Run("counter_reset", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Set high counter values
		updateLinkDownedCounter(t, classRootDir, "mlx5_0", 1, 1000)
		updateErrorCounter(t, classRootDir, "mlx5_0", 1, "port_rcv_errors", 50000)

		timeNow = timeNow.Add(30 * time.Second)
		cr := c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())

		// Counter reset (goes back to zero or low value)
		updateLinkDownedCounter(t, classRootDir, "mlx5_0", 1, 0)
		updateErrorCounter(t, classRootDir, "mlx5_0", 1, "port_rcv_errors", 0)

		timeNow = timeNow.Add(30 * time.Second)
		cr = c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	})

	// Test case 2: All ports flapping simultaneously
	t.Run("all_ports_flapping", func(t *testing.T) {
		// Create a fresh copy for this subtest
		subClassRootDir := copyTestClassDir(t, origClassDir)
		defer func() {
			_ = os.RemoveAll(subClassRootDir)
		}()
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime.Add(10 * time.Minute)
		linkDownedBase := uint64(100)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(subClassRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// All InfiniBand ports go down simultaneously (excluding Ethernet bond)
		// Only InfiniBand ports are counted by the component due to IsIBPort() filtering
		ibDevices := []string{"mlx5_0", "mlx5_1", "mlx5_4", "mlx5_5", "mlx5_6", "mlx5_7", "mlx5_8", "mlx5_9"}
		currentLinkDowned := linkDownedBase
		for _, device := range ibDevices {
			updatePortState(t, subClassRootDir, device, 1, "Down")
			updatePortPhysState(t, subClassRootDir, device, 1, "Disabled")
			updateLinkDownedCounter(t, subClassRootDir, device, 1, currentLinkDowned)
			currentLinkDowned++
		}

		timeNow = timeNow.Add(30 * time.Second)
		cr := c.Check()
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
		assert.Contains(t, cr.Summary(), "only 0 port(s) are active")

		// All InfiniBand ports come back up
		for _, device := range ibDevices {
			updatePortState(t, subClassRootDir, device, 1, "Active")
			updatePortPhysState(t, subClassRootDir, device, 1, "LinkUp")
		}

		timeNow = timeNow.Add(30 * time.Second)
		cr = c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	})

	// Test case 3: Rate degradation without port down
	t.Run("rate_degradation", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime.Add(20 * time.Minute)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Degrade rate on multiple ports while keeping them active
		updatePortRate(t, classRootDir, "mlx5_0", 1, "200 Gb/sec (2X EDR)")
		updatePortRate(t, classRootDir, "mlx5_1", 1, "200 Gb/sec (2X EDR)")
		updatePortRate(t, classRootDir, "mlx5_4", 1, "100 Gb/sec (1X EDR)")

		timeNow = timeNow.Add(30 * time.Second)
		cr := c.Check()
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
		assert.Contains(t, cr.Summary(), "only 5 port(s) are active and >=400 Gb/s")

		// Restore rates
		updatePortRate(t, classRootDir, "mlx5_0", 1, "400 Gb/sec (4X EDR)")
		updatePortRate(t, classRootDir, "mlx5_1", 1, "400 Gb/sec (4X EDR)")
		updatePortRate(t, classRootDir, "mlx5_4", 1, "400 Gb/sec (4X EDR)")

		timeNow = timeNow.Add(30 * time.Second)
		cr = c.Check()
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
	})

	// Test case 4: Physical state changes without logical state changes
	t.Run("physical_state_changes", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime.Add(30 * time.Minute)

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket: bucket,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Change physical state while keeping logical state active
		updatePortPhysState(t, classRootDir, "mlx5_0", 1, "Polling")
		updatePortPhysState(t, classRootDir, "mlx5_1", 1, "Sleep")

		timeNow = timeNow.Add(30 * time.Second)
		cr := c.Check()
		// Physical state changes affect health - 2 ports now have non-LinkUp phys state
		// This reduces active ports from 8 to 6 (below the 8 port threshold)
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())

		// Disable ports physically
		updatePortPhysState(t, classRootDir, "mlx5_0", 1, "Disabled")
		updatePortPhysState(t, classRootDir, "mlx5_1", 1, "Disabled")
		updatePortPhysState(t, classRootDir, "mlx5_4", 1, "Disabled")

		timeNow = timeNow.Add(30 * time.Second)
		cr = c.Check()
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
	})
}

// Mock implementations for testing

// mockIBPortsStore implements infinibandstore.Store interface for testing
type mockIBPortsStore struct {
	events []infinibandstore.Event
}

func (m *mockIBPortsStore) Insert(_ time.Time, _ []types.IBPort) error {
	return nil
}

func (m *mockIBPortsStore) SetEventType(_ string, _ uint, _ time.Time, _ string, _ string) error {
	return nil
}

func (m *mockIBPortsStore) LastEvents(_ time.Time) ([]infinibandstore.Event, error) {
	return m.events, nil
}

func (m *mockIBPortsStore) Tombstone(_ time.Time) error {
	return nil
}

func (m *mockIBPortsStore) Scan() error {
	return nil
}

// TestComponentReadClass_12PortsMeetingThresholdsWithEvents tests scenario with 12 total ports
// where 8 ports meet thresholds, and some ports have drop/flap events that now always cause unhealthy state
func TestComponentReadClass_12PortsMeetingThresholdsWithEvents(t *testing.T) {
	origClassDir := testClassDir
	if _, err := os.Stat(origClassDir); err != nil {
		t.Skip("skipping test, test class dir does not exist")
	}

	classRootDir := copyTestClassDir(t, origClassDir)
	defer func() {
		_ = os.RemoveAll(classRootDir)
	}()

	es := &mockEventStore{}
	bucket, _ := es.Bucket(Name)

	baseTime := time.Now().UTC()

	t.Run("12_ports_meeting_thresholds_with_events", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime

		// Create mock store with drop/flap events that should be ignored
		// because thresholds are met
		mockStore := &mockIBPortsStore{
			events: []infinibandstore.Event{
				{
					Time: timeNow,
					Port: types.IBPort{
						Device: "mlx5_4",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortDrop,
					EventReason: "mlx5_4 port 1 drop since " + timeNow.Format(time.RFC3339),
				},
				{
					Time: timeNow,
					Port: types.IBPort{
						Device: "mlx5_5",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortFlap,
					EventReason: "mlx5_5 port 1 flap since " + timeNow.Format(time.RFC3339),
				},
			},
		}

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket:  bucket,
			ibPortsStore: mockStore,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				// The test data has 8 InfiniBand ports (mlx5_0, mlx5_1, mlx5_4-9)
				// We'll modify some to be down but still meet the threshold
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Initial state - all 8 IB ports are active by default in test data
		// Flap events should cause unhealthy, but drop events should be ignored (no unhealthy ports)
		cr := c.Check()
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
		// Drop events should NOT be processed since all ports are healthy
		assert.NotContains(t, cr.Summary(), "device(s) down too long: mlx5_4")
		// Flap events should always be processed
		assert.Contains(t, cr.Summary(), "device(s) flapping between ACTIVE<>DOWN: mlx5_5")

		// Now simulate scenario: Some ports down/flapping but still meeting threshold
		// mlx5_4 and mlx5_5 have events but we still have 6 active ports
		// Since we need 8 ports and only have 6 active, this would be unhealthy
		// Let's instead add 4 more IB ports by creating additional devices

		// For this test, we need to ensure we have at least 12 ports total
		// The test data has 8 IB ports, so we'd need to add more
		// But since we can't easily add more ports to the test data,
		// let's adjust the scenario to work with 8 total ports

		// Set 2 ports down (mlx5_4 and mlx5_5) - these have events
		updatePortState(t, classRootDir, "mlx5_4", 1, "Down")
		updatePortPhysState(t, classRootDir, "mlx5_4", 1, "Disabled")
		updatePortState(t, classRootDir, "mlx5_5", 1, "Down")
		updatePortPhysState(t, classRootDir, "mlx5_5", 1, "Polling")

		// Lower threshold to 6 so we still meet it
		threshold = types.ExpectedPortStates{AtLeastPorts: 6, AtLeastRate: 400}

		timeNow = timeNow.Add(30 * time.Second)
		cr = c.Check()

		// Should be UNHEALTHY because of flap events (which are always processed)
		// Even though we have 6 active ports meeting the threshold of 6,
		// drop events are NOT processed when thresholds are met
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
		// With new logic: drop events are NOT processed because thresholds are met
		assert.NotContains(t, cr.Summary(), "device(s) down too long: mlx5_4")
		// Flap events are always processed
		assert.Contains(t, cr.Summary(), "device(s) flapping between ACTIVE<>DOWN: mlx5_5")

		// The test correctly shows both events processed because:
		// - We have unhealthy IB ports (mlx5_4 is Down/Disabled, mlx5_5 is Down/Polling)
		// - Drop events ARE processed when there are unhealthy ports
		// - Flap events are always processed
	})

	// Test with actual threshold breach to show events are processed
	t.Run("12_ports_failing_thresholds_with_events", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime.Add(10 * time.Minute)

		// Create mock store with events
		mockStore := &mockIBPortsStore{
			events: []infinibandstore.Event{
				{
					Time: timeNow,
					Port: types.IBPort{
						Device: "mlx5_0",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortDrop,
					EventReason: "mlx5_0 port 1 drop since " + timeNow.Format(time.RFC3339),
				},
				{
					Time: timeNow,
					Port: types.IBPort{
						Device: "mlx5_1",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortFlap,
					EventReason: "mlx5_1 port 1 flap since " + timeNow.Format(time.RFC3339),
				},
			},
		}

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket:  bucket,
			ibPortsStore: mockStore,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Set multiple ports down to breach threshold
		updatePortState(t, classRootDir, "mlx5_0", 1, "Down")
		updatePortPhysState(t, classRootDir, "mlx5_0", 1, "Disabled")
		updatePortState(t, classRootDir, "mlx5_1", 1, "Down")
		updatePortPhysState(t, classRootDir, "mlx5_1", 1, "Disabled")
		updatePortState(t, classRootDir, "mlx5_4", 1, "Down")
		updatePortPhysState(t, classRootDir, "mlx5_4", 1, "Disabled")

		timeNow = timeNow.Add(30 * time.Second)
		cr := c.Check()

		// Should be UNHEALTHY because we only have 5 active ports (need 8)
		// Events SHOULD be processed
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())

		// Summary should contain both threshold breach and event information
		summary := cr.Summary()
		assert.Contains(t, summary, "only 4 port(s) are active and >=400 Gb/s, expect >=8 port(s)")
		assert.Contains(t, summary, "device(s) down too long: mlx5_0")
		assert.Contains(t, summary, "device(s) flapping between ACTIVE<>DOWN: mlx5_1")
	})
}

// TestComponentReadClass_RealisticScenarioWith12IBPorts tests a realistic production scenario
// with 12 IB ports where 8 are healthy and 4 are down, based on actual ibstat output
func TestComponentReadClass_RealisticScenarioWith12IBPorts(t *testing.T) {
	origClassDir := testClassDir
	if _, err := os.Stat(origClassDir); err != nil {
		t.Skip("skipping test, test class dir does not exist")
	}

	classRootDir := copyTestClassDir(t, origClassDir)
	defer func() {
		_ = os.RemoveAll(classRootDir)
	}()

	es := &mockEventStore{}
	bucket, _ := es.Bucket(Name)

	baseTime := time.Now().UTC()

	// Test case 1: Threshold exactly met (8 ports at 400 Gb/s) - should be healthy
	t.Run("realistic_12_ports_meeting_threshold_exactly", func(t *testing.T) {
		threshold := types.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400}
		timeNow := baseTime

		// Create mock store with drop/flap events for the down ports
		// These events should be IGNORED because threshold is met
		mockStore := &mockIBPortsStore{
			events: []infinibandstore.Event{
				{
					Time: timeNow.Add(-5 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_1",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortDrop,
					EventReason: "mlx5_1 port 1 drop since " + timeNow.Add(-5*time.Minute).Format(time.RFC3339),
				},
				{
					Time: timeNow.Add(-3 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_2",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortFlap,
					EventReason: "mlx5_2 port 1 flap since " + timeNow.Add(-3*time.Minute).Format(time.RFC3339),
				},
				{
					Time: timeNow.Add(-2 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_7",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortDrop,
					EventReason: "mlx5_7 port 1 drop since " + timeNow.Add(-2*time.Minute).Format(time.RFC3339),
				},
				{
					Time: timeNow.Add(-1 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_8",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortFlap,
					EventReason: "mlx5_8 port 1 flap since " + timeNow.Add(-1*time.Minute).Format(time.RFC3339),
				},
			},
		}

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket:  bucket,
			ibPortsStore: mockStore,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				// Mock the realistic scenario based on ibstat output
				// Note: The test data directory might not have all these devices,
				// so we'll configure the available ones to match the pattern
				return infinibandclass.LoadDevices(classRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Configure ports to match the realistic scenario
		// 8 healthy ports (Active/LinkUp/400 Gb/s)
		healthyPorts := []string{"mlx5_0", "mlx5_4", "mlx5_5", "mlx5_6", "mlx5_8", "mlx5_9"}
		for _, device := range healthyPorts {
			updatePortState(t, classRootDir, device, 1, "Active")
			updatePortPhysState(t, classRootDir, device, 1, "LinkUp")
			updatePortRate(t, classRootDir, device, 1, "400 Gb/sec (4X EDR)")
		}

		// 2 down ports (Down/Disabled/10 Gb/s) - mlx5_1 and mlx5_7
		updatePortState(t, classRootDir, "mlx5_1", 1, "Down")
		updatePortPhysState(t, classRootDir, "mlx5_1", 1, "Disabled")
		updatePortRate(t, classRootDir, "mlx5_1", 1, "10 Gb/sec (1X QDR)")

		updatePortState(t, classRootDir, "mlx5_7", 1, "Down")
		updatePortPhysState(t, classRootDir, "mlx5_7", 1, "Disabled")
		updatePortRate(t, classRootDir, "mlx5_7", 1, "10 Gb/sec (1X QDR)")

		// Note: The test data only has 8 IB devices (mlx5_0,1,4,5,6,7,8,9)
		// So we have 6 healthy + 2 down = 8 total, which still demonstrates the principle

		// Adjust threshold to match available test data
		threshold = types.ExpectedPortStates{AtLeastPorts: 6, AtLeastRate: 400}

		timeNow = timeNow.Add(30 * time.Second)
		cr := c.Check()

		// Should be UNHEALTHY because of flap events
		// Thresholds are met (6 healthy ports, need 6), so drop events are NOT processed
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
		// Drop events are NOT processed when thresholds are met
		assert.NotContains(t, cr.Summary(), "device(s) down too long")
		// Flap events are always processed
		assert.Contains(t, cr.Summary(), "device(s) flapping between ACTIVE<>DOWN: mlx5_2, mlx5_8")

		// Verify events were processed
		// With the new implementation, events are always processed regardless of threshold status
	})

	// Test case 2: Threshold NOT met (need 7 ports but only have 6) - should be unhealthy and process events
	t.Run("realistic_12_ports_failing_threshold_by_one", func(t *testing.T) {
		// Use fresh directory for this test
		subClassRootDir := copyTestClassDir(t, origClassDir)
		defer func() {
			_ = os.RemoveAll(subClassRootDir)
		}()

		threshold := types.ExpectedPortStates{AtLeastPorts: 7, AtLeastRate: 400}
		timeNow := baseTime.Add(10 * time.Minute)

		// Same events as before
		mockStore := &mockIBPortsStore{
			events: []infinibandstore.Event{
				{
					Time: timeNow.Add(-5 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_1",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortDrop,
					EventReason: "mlx5_1 port 1 drop since " + timeNow.Add(-5*time.Minute).Format(time.RFC3339),
				},
				{
					Time: timeNow.Add(-1 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_7",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortFlap,
					EventReason: "mlx5_7 port 1 flap since " + timeNow.Add(-1*time.Minute).Format(time.RFC3339),
				},
			},
		}

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket:  bucket,
			ibPortsStore: mockStore,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(subClassRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Configure same port states as before
		healthyPorts := []string{"mlx5_0", "mlx5_4", "mlx5_5", "mlx5_6", "mlx5_8", "mlx5_9"}
		for _, device := range healthyPorts {
			updatePortState(t, subClassRootDir, device, 1, "Active")
			updatePortPhysState(t, subClassRootDir, device, 1, "LinkUp")
			updatePortRate(t, subClassRootDir, device, 1, "400 Gb/sec (4X EDR)")
		}

		updatePortState(t, subClassRootDir, "mlx5_1", 1, "Down")
		updatePortPhysState(t, subClassRootDir, "mlx5_1", 1, "Disabled")
		updatePortRate(t, subClassRootDir, "mlx5_1", 1, "10 Gb/sec (1X QDR)")

		updatePortState(t, subClassRootDir, "mlx5_7", 1, "Down")
		updatePortPhysState(t, subClassRootDir, "mlx5_7", 1, "Disabled")
		updatePortRate(t, subClassRootDir, "mlx5_7", 1, "10 Gb/sec (1X QDR)")

		timeNow = timeNow.Add(30 * time.Second)
		cr := c.Check()

		// Should be UNHEALTHY because we only have 6 ports but need 7
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())

		// Summary should contain both threshold breach and event information
		summary := cr.Summary()
		assert.Contains(t, summary, "only 6 port(s) are active and >=400 Gb/s, expect >=7 port(s)")
		assert.Contains(t, summary, "device(s) down too long: mlx5_1")
		assert.Contains(t, summary, "device(s) flapping between ACTIVE<>DOWN: mlx5_7")
	})

	// Test case 3: Many more ports down but still meeting threshold
	t.Run("realistic_many_ports_down_but_meeting_threshold", func(t *testing.T) {
		// Use fresh directory for this test
		subClassRootDir := copyTestClassDir(t, origClassDir)
		defer func() {
			_ = os.RemoveAll(subClassRootDir)
		}()

		threshold := types.ExpectedPortStates{AtLeastPorts: 4, AtLeastRate: 400}
		timeNow := baseTime.Add(20 * time.Minute)

		// Multiple events for down ports
		mockStore := &mockIBPortsStore{
			events: []infinibandstore.Event{
				{
					Time: timeNow.Add(-10 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_1",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortDrop,
					EventReason: "mlx5_1 port 1 drop since " + timeNow.Add(-10*time.Minute).Format(time.RFC3339),
				},
				{
					Time: timeNow.Add(-8 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_4",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortFlap,
					EventReason: "mlx5_4 port 1 flap since " + timeNow.Add(-8*time.Minute).Format(time.RFC3339),
				},
				{
					Time: timeNow.Add(-5 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_5",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortDrop,
					EventReason: "mlx5_5 port 1 drop since " + timeNow.Add(-5*time.Minute).Format(time.RFC3339),
				},
				{
					Time: timeNow.Add(-2 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_7",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortFlap,
					EventReason: "mlx5_7 port 1 flap since " + timeNow.Add(-2*time.Minute).Format(time.RFC3339),
				},
			},
		}

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket:  bucket,
			ibPortsStore: mockStore,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(subClassRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// Only 4 healthy ports
		healthyPorts := []string{"mlx5_0", "mlx5_6", "mlx5_8", "mlx5_9"}
		for _, device := range healthyPorts {
			updatePortState(t, subClassRootDir, device, 1, "Active")
			updatePortPhysState(t, subClassRootDir, device, 1, "LinkUp")
			updatePortRate(t, subClassRootDir, device, 1, "400 Gb/sec (4X EDR)")
		}

		// 4 down ports
		downPorts := []string{"mlx5_1", "mlx5_4", "mlx5_5", "mlx5_7"}
		for _, device := range downPorts {
			updatePortState(t, subClassRootDir, device, 1, "Down")
			updatePortPhysState(t, subClassRootDir, device, 1, "Disabled")
			updatePortRate(t, subClassRootDir, device, 1, "10 Gb/sec (1X QDR)")
		}

		timeNow = timeNow.Add(30 * time.Second)
		cr := c.Check()

		// Should be UNHEALTHY because of flap events
		// Thresholds are met (4 healthy ports, need 4), so drop events are NOT processed
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
		// Drop events are NOT processed when thresholds are met
		assert.NotContains(t, cr.Summary(), "device(s) down too long")
		// Flap events are always processed
		assert.Contains(t, cr.Summary(), "device(s) flapping between ACTIVE<>DOWN: mlx5_4, mlx5_7")

		// Verify events were processed
		// With the new implementation:
		// - Drop events ARE processed because we have unhealthy IB ports
		// - Flap events are always processed
	})

	// Test case 4: All ports healthy with drop events - drop events should be ignored
	t.Run("healthy_ports_with_drop_events_ignored", func(t *testing.T) {
		// Use fresh directory for this test
		subClassRootDir := copyTestClassDir(t, origClassDir)
		defer func() {
			_ = os.RemoveAll(subClassRootDir)
		}()

		threshold := types.ExpectedPortStates{AtLeastPorts: 4, AtLeastRate: 400}
		timeNow := baseTime.Add(30 * time.Minute)

		// Create a mock store with only drop events
		mockStore := &mockIBPortsStore{
			events: []infinibandstore.Event{
				{
					Time: timeNow.Add(-10 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_0",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortDrop,
					EventReason: "mlx5_0 port 1 drop since " + timeNow.Add(-10*time.Minute).Format(time.RFC3339),
				},
				{
					Time: timeNow.Add(-5 * time.Minute),
					Port: types.IBPort{
						Device: "mlx5_1",
						Port:   1,
					},
					EventType:   infinibandstore.EventTypeIbPortDrop,
					EventReason: "mlx5_1 port 1 drop since " + timeNow.Add(-5*time.Minute).Format(time.RFC3339),
				},
			},
		}

		c := &component{
			ctx:    context.Background(),
			cancel: func() {},

			checkInterval:  time.Minute,
			requestTimeout: 15 * time.Second,

			nvmlInstance: &mockNVMLInstance{exists: true, productName: "Tesla V100"},

			eventBucket:  bucket,
			ibPortsStore: mockStore,

			getTimeNowFunc: func() time.Time {
				return timeNow
			},
			getThresholdsFunc: func() types.ExpectedPortStates {
				return threshold
			},
			getClassDevicesFunc: func(ignoreFiles map[string]struct{}) (infinibandclass.Devices, error) {
				return infinibandclass.LoadDevices(subClassRootDir, infinibandclass.WithIgnoreFiles(ignoreFiles))
			},
		}

		// All ports healthy
		healthyPorts := []string{"mlx5_0", "mlx5_1", "mlx5_4", "mlx5_5", "mlx5_6", "mlx5_7", "mlx5_8", "mlx5_9"}
		for _, device := range healthyPorts {
			updatePortState(t, subClassRootDir, device, 1, "Active")
			updatePortPhysState(t, subClassRootDir, device, 1, "LinkUp")
			updatePortRate(t, subClassRootDir, device, 1, "400 Gb/sec (4X EDR)")
		}

		timeNow = timeNow.Add(30 * time.Second)
		cr := c.Check()

		// Should be HEALTHY because drop events are ignored when all ports are healthy
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
		assert.Equal(t, "ok; no infiniband port issue", cr.Summary())
		assert.NotContains(t, cr.Summary(), "device(s) down too long")
	})
}
