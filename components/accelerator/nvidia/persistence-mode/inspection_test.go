// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package persistencemode

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/metadata"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestDisabledPersistenceInspection(t *testing.T) {
	uptime := 10 * time.Minute
	devices := map[string]device.Device{"gpu-a": nil, "gpu-b": nil}
	held := map[int]bool{1: true}
	var procErr error
	c := mustComponent(t, mockComponent(t.Context(),
		func() map[string]device.Device { return devices },
		func(uuid string, _ device.Device) (PersistenceMode, error) {
			minor := 0
			if uuid == "gpu-b" {
				minor = 1
			}
			return PersistenceMode{UUID: uuid, minorNumber: minor, Supported: true}, nil
		}))
	c.getBootElapsedFunc = func() (time.Duration, error) { return uptime, nil }
	c.daemonPersistenceModesFunc = func(string) (map[int]bool, error) { return held, procErr }

	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += checkInterval {
		state := c.Check().HealthStates()[0]
		require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
		require.Nil(t, state.SuggestedActions)
		require.Contains(t, state.Error, "gpu-a")
		uptime += checkInterval
	}
	state := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	raw, err := json.Marshal(c.LastHealthStates())
	require.NoError(t, err)
	require.Contains(t, string(raw), `"repair_actions":["HARDWARE_INSPECTION"]`)

	// A newly disabled GPU has its own window when the first GPU recovers.
	uptime += checkInterval
	held = map[int]bool{0: true}
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Nil(t, state.SuggestedActions)
	held[1] = true
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeHealthy, state.Health)
	require.Nil(t, state.SuggestedActions)

	held = nil
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += checkInterval {
		require.Nil(t, c.Check().HealthStates()[0].SuggestedActions)
		uptime += checkInterval
	}
	require.NotNil(t, c.Check().HealthStates()[0].SuggestedActions)
	uptime += checkInterval
	procErr = errors.New("cannot inspect daemon handles")
	held = map[int]bool{0: true}
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Contains(t, state.Reason, "gpu-b persistence mode supported but not enabled")
	require.NotContains(t, state.Reason, "gpu-a")
	require.Empty(t, state.Error, "a partial scan cannot confirm that gpu-b is disabled")
	require.Nil(t, state.SuggestedActions)
	procErr = nil
	require.Nil(t, c.Check().HealthStates()[0].SuggestedActions)

	for elapsed := time.Duration(0); elapsed < inspectionDelay; elapsed += checkInterval {
		uptime += checkInterval
		c.Check()
	}
	require.NotNil(t, c.LastHealthStates()[0].SuggestedActions)
	c.getBootElapsedFunc = func() (time.Duration, error) { return 0, errors.New("clock unavailable") }
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Nil(t, state.SuggestedActions)
	c.getBootElapsedFunc = func() (time.Duration, error) { return uptime, nil }
	require.Nil(t, c.Check().HealthStates()[0].SuggestedActions)
}

func TestAllDisabledStaggeredInspectionMessage(t *testing.T) {
	uptime := 10 * time.Minute
	c := mustComponent(t, mockComponent(t.Context(),
		func() map[string]device.Device { return map[string]device.Device{"GPU-a": nil, "GPU-b": nil} },
		func(uuid string, _ device.Device) (PersistenceMode, error) {
			return PersistenceMode{UUID: uuid, Supported: true, Enabled: uuid == "GPU-b" && uptime < 65*time.Minute}, nil
		}))
	c.getBootElapsedFunc = func() (time.Duration, error) { return uptime, nil }
	c.daemonPersistenceModesFunc = func(string) (map[int]bool, error) { return nil, nil }
	for ; uptime <= 70*time.Minute; uptime += checkInterval {
		state := c.Check().HealthStates()[0]
		require.Contains(t, state.Error, "GPU-a")
		if uptime < 65*time.Minute {
			require.NotContains(t, state.Error, "GPU-b")
		} else {
			require.Contains(t, state.Error, "GPU-b")
		}
		if uptime < 70*time.Minute {
			require.Nil(t, state.SuggestedActions)
			continue
		}
		require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeHardwareInspection}, state.SuggestedActions.RepairActions)
		require.Contains(t, state.SuggestedActions.Description, "GPU-a")
		require.NotContains(t, state.SuggestedActions.Description, "GPU-b")
	}
}

func TestInspectionIsIndependentOfOtherGPUs(t *testing.T) {
	uptime := 10 * time.Minute
	devices := map[string]device.Device{"gpu-a": nil, "gpu-b": nil, "gpu-c": nil}
	queryErr := errors.New("persistence query failed")
	newlyDisabled := false
	c := mustComponent(t, mockComponent(t.Context(),
		func() map[string]device.Device { return devices },
		func(uuid string, _ device.Device) (PersistenceMode, error) {
			if uuid == "gpu-b" && queryErr != nil {
				return PersistenceMode{}, queryErr
			}
			return PersistenceMode{UUID: uuid, Supported: true, Enabled: uuid == "gpu-c" && !newlyDisabled}, nil
		}))
	c.getBootElapsedFunc = func() (time.Duration, error) { return uptime, nil }
	c.daemonPersistenceModesFunc = func(string) (map[int]bool, error) { return nil, nil }

	for elapsed := time.Duration(0); elapsed < inspectionDelay; elapsed += checkInterval {
		require.Nil(t, c.Check().HealthStates()[0].SuggestedActions)
		uptime += checkInterval
	}
	newlyDisabled = true
	state := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Contains(t, state.Error, queryErr.Error())
	require.Contains(t, state.Error, "gpu-a, gpu-c")
	require.Contains(t, state.Reason, "error getting persistence mode")
	require.Contains(t, state.Reason, "gpu-a persistence mode supported but not enabled")
	require.Contains(t, state.Reason, "gpu-c persistence mode supported but not enabled")
	require.NotContains(t, state.Reason, "gpu-b persistence mode supported but not enabled")
	require.NotNil(t, state.SuggestedActions)
	require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeHardwareInspection}, state.SuggestedActions.RepairActions)
	require.Contains(t, state.SuggestedActions.Description, "gpu-a")
	require.NotContains(t, state.SuggestedActions.Description, "gpu-b")
	require.NotContains(t, state.SuggestedActions.Description, "gpu-c")

	for _, err := range []error{nvmlerrors.ErrGPULost, nvmlerrors.ErrGPURequiresReset} {
		queryErr = err
		uptime += checkInterval
		state = c.Check().HealthStates()[0]
		require.Contains(t, state.Reason, err.Error())
		require.Contains(t, state.Error, "gpu-a, gpu-c")
		require.Contains(t, state.Error, "gpu-b: "+err.Error())
		require.Contains(t, state.Reason, "gpu-a persistence mode supported but not enabled")
		require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeHardwareInspection, apiv1.RepairActionTypeRebootSystem}, state.SuggestedActions.RepairActions)
	}

	queryErr = nil
	uptime += checkInterval
	state = c.Check().HealthStates()[0]
	require.Contains(t, state.Error, "gpu-a, gpu-b, gpu-c")
	require.NotNil(t, state.SuggestedActions)
	require.Contains(t, state.SuggestedActions.Description, "gpu-a")
	require.NotContains(t, state.SuggestedActions.Description, "gpu-b")
	require.NotContains(t, state.SuggestedActions.Description, "gpu-c")
}

func TestCheckRetriesUnavailableCheckpoint(t *testing.T) {
	db, _, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	inst := &mockNVMLInstance{nvmlExists: true, devicesFunc: func() map[string]device.Device {
		return map[string]device.Device{"gpu-a": nil}
	}}
	comp, err := New(&components.GPUdInstance{RootCtx: ctx, DBRW: db, NVMLInstance: inst})
	require.NoError(t, err)
	c := comp.(*component)
	c.inspection.BootID = "boot-a"
	uptime := 10 * time.Minute
	c.getBootElapsedFunc = func() (time.Duration, error) { return uptime, nil }
	c.getPersistenceModeFunc = func(uuid string, _ device.Device) (PersistenceMode, error) {
		return PersistenceMode{UUID: uuid, Supported: true}, nil
	}
	c.daemonPersistenceModesFunc = func(string) (map[int]bool, error) { return nil, nil }

	state := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeDegraded, state.Health)
	require.Equal(t, apiv1.NotEvaluated(apiv1.NotEvaluatedCollection), state.Evaluation)
	require.Contains(t, state.Error, "checkpoint")
	require.Nil(t, state.SuggestedActions)

	require.NoError(t, metadata.CreateTableMetadata(ctx, db))
	saved := inspectionCheckpoint{BootID: "boot-a", LastBootElapsed: uptime - checkInterval, DisabledFor: map[string]time.Duration{"gpu-a": inspectionDelay - checkInterval}}
	raw, err := json.Marshal(saved)
	require.NoError(t, err)
	require.NoError(t, metadata.SetMetadata(ctx, db, inspectionKey, string(raw)))
	state = c.Check().HealthStates()[0]
	require.NotNil(t, state.SuggestedActions)
	require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeHardwareInspection}, state.SuggestedActions.RepairActions)
	remaining, err := metadata.ReadMetadata(ctx, db, inspectionKey)
	require.NoError(t, err)
	require.Empty(t, remaining)
	require.NoError(t, c.Close())
}

func TestExpiredCheckpointRetryResumesDeviceChecks(t *testing.T) {
	db, _, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	c := mustComponent(t, mockComponent(t.Context(),
		func() map[string]device.Device { return map[string]device.Device{"gpu-a": nil} },
		func(uuid string, _ device.Device) (PersistenceMode, error) {
			return PersistenceMode{UUID: uuid, Supported: true}, nil
		}))
	c.inspection = newInspectionWindow(db, "boot-a")
	now := time.Now()
	c.getTimeNowFunc = func() time.Time { return now }
	c.daemonPersistenceModesFunc = func(string) (map[int]bool, error) { return nil, nil }
	require.Contains(t, c.Check().HealthStates()[0].Error, "checkpoint")
	now = now.Add(maxObservationGap + checkInterval)
	state := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Contains(t, state.Error, "gpu-a")
	require.Nil(t, state.SuggestedActions)
}

func TestCorruptCheckpointIsDiscarded(t *testing.T) {
	db, _, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	require.NoError(t, metadata.CreateTableMetadata(ctx, db))
	require.NoError(t, metadata.SetMetadata(ctx, db, inspectionKey, "{"))
	w := newInspectionWindow(db, "boot-a")
	require.NoError(t, w.restore(ctx, time.Now()))
	require.Empty(t, w.observe(inspectionDelay, []string{"gpu-a"}))
	remaining, err := metadata.ReadMetadata(ctx, db, inspectionKey)
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestRecoveryThenFailedShutdownStartsFreshWindow(t *testing.T) {
	db, _, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	require.NoError(t, metadata.CreateTableMetadata(ctx, db))
	disabled := []string{"gpu-a"}
	w := newInspectionWindow(db, "boot-a")
	require.NoError(t, w.restore(ctx, time.Now()))
	uptime := 10 * time.Minute
	for elapsed := time.Duration(0); elapsed < inspectionDelay; elapsed += checkInterval {
		require.Empty(t, w.observe(uptime, disabled))
		uptime += checkInterval
	}
	require.NoError(t, w.close(ctx))
	second := newInspectionWindow(db, "boot-a")
	require.NoError(t, second.restore(ctx, time.Now()))
	second.observe(uptime, nil) // confirmed recovery
	second.observe(uptime+checkInterval, disabled)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, second.close(canceled))
	restarted := newInspectionWindow(db, "boot-a")
	require.NoError(t, restarted.restore(ctx, time.Now()))
	require.Empty(t, restarted.observe(uptime+2*checkInterval, disabled))
	require.Zero(t, restarted.DisabledFor["gpu-a"])
}

func TestInspectionWindowAcrossRestart(t *testing.T) {
	db, _, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	require.NoError(t, metadata.CreateTableMetadata(ctx, db))
	w := newInspectionWindow(db, "boot-a")
	require.NoError(t, w.restore(ctx, time.Now()))
	uptime := 10 * time.Minute
	disabled := []string{"gpu-a"}
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += checkInterval {
		require.Empty(t, w.observe(uptime, disabled))
		uptime += checkInterval
	}
	require.NoError(t, w.close(ctx))
	resumed := newInspectionWindow(db, "boot-a")
	require.NoError(t, resumed.restore(ctx, time.Now()))
	require.Equal(t, disabled, resumed.observe(uptime, disabled))
	uptime += checkInterval
	require.NoError(t, resumed.close(ctx))
	rebooted := newInspectionWindow(db, "boot-b")
	require.NoError(t, rebooted.restore(ctx, time.Now()))
	require.Empty(t, rebooted.observe(uptime, disabled))
}

func TestWallClockOnlyCheckpointCannotTriggerInspection(t *testing.T) {
	db, _, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	require.NoError(t, metadata.CreateTableMetadata(ctx, db))
	now := time.Now()
	saved := map[string]any{
		"boot_id":      "boot-a",
		"last":         now.Add(-checkInterval),
		"disabled_for": map[string]time.Duration{"gpu-a": inspectionDelay - checkInterval},
	}
	raw, err := json.Marshal(saved)
	require.NoError(t, err)
	require.NoError(t, metadata.SetMetadata(ctx, db, inspectionKey, string(raw)))
	w := newInspectionWindow(db, "boot-a")
	require.NoError(t, w.restore(ctx, time.Now()))
	require.Empty(t, w.observe(inspectionDelay, []string{"gpu-a"}))
}

func TestInspectionWindowObservationGap(t *testing.T) {
	var w inspectionWindow
	uptime := 10 * time.Minute
	disabled := []string{"gpu-a"}
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += checkInterval {
		require.Empty(t, w.observe(uptime, disabled))
		uptime += checkInterval
	}
	require.Empty(t, w.observe(uptime+maxObservationGap, disabled))
}
