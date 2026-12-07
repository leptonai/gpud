package persistencemode

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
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
		require.Contains(t, state.Reason, "gpu-a persistence mode supported but not enabled")
		require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, state.SuggestedActions.RepairActions)
	}

	queryErr = nil
	uptime += checkInterval
	state = c.Check().HealthStates()[0]
	require.Empty(t, state.Error)
	require.NotNil(t, state.SuggestedActions)
	require.Contains(t, state.SuggestedActions.Description, "gpu-a")
	require.NotContains(t, state.SuggestedActions.Description, "gpu-b")
	require.NotContains(t, state.SuggestedActions.Description, "gpu-c")
}

func TestRecoveryClearsUnreadableCheckpoint(t *testing.T) {
	db, _, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	require.NoError(t, metadata.CreateTableMetadata(ctx, db))
	for _, tc := range []struct {
		name       string
		raw        string
		cancelRead bool
	}{
		{"interrupted read", `{"boot_id":"boot-a","disabled_for":{"gpu-a":3600000000000}}`, true},
		{"corrupt checkpoint", "{", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, metadata.SetMetadata(ctx, db, inspectionKey, tc.raw))
			readCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if tc.cancelRead {
				cancel()
			}
			var w inspectionWindow
			w.restore(readCtx, db, "boot-a")

			// Recovery should also retry a failed write on the next healthy poll.
			cancel()
			require.Empty(t, w.observe(readCtx, 0, nil))
			require.Empty(t, w.observe(ctx, 0, nil))
			saved, err := metadata.ReadMetadata(ctx, db, inspectionKey)
			require.NoError(t, err)
			require.Empty(t, saved)
		})
	}
}

func TestInspectionWindowAcrossRestart(t *testing.T) {
	db, _, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	require.NoError(t, metadata.CreateTableMetadata(ctx, db))
	var w inspectionWindow
	w.restore(ctx, db, "boot-a")
	uptime := 10 * time.Minute
	disabled := []string{"gpu-a"}
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += checkInterval {
		require.Empty(t, w.observe(ctx, uptime, disabled))
		uptime += checkInterval
	}
	var resumed inspectionWindow
	resumed.restore(ctx, db, "boot-a")
	require.Equal(t, disabled, resumed.observe(ctx, uptime, disabled))
	uptime += checkInterval
	var rebooted inspectionWindow
	rebooted.restore(ctx, db, "boot-b")
	require.Empty(t, rebooted.observe(ctx, uptime, disabled))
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
	var w inspectionWindow
	w.restore(ctx, db, "boot-a")
	require.Empty(t, w.observe(ctx, inspectionDelay, []string{"gpu-a"}))
}

func TestInspectionWindowObservationGap(t *testing.T) {
	var w inspectionWindow
	ctx := t.Context()
	uptime := 10 * time.Minute
	disabled := []string{"gpu-a"}
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += checkInterval {
		require.Empty(t, w.observe(ctx, uptime, disabled))
		uptime += checkInterval
	}
	require.Empty(t, w.observe(ctx, uptime+maxObservationGap, disabled))
}
