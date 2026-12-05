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
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestDisabledPersistenceInspection(t *testing.T) {
	now := time.Now()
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
	c.getTimeNowFunc = func() time.Time { return now }
	c.daemonPersistenceModesFunc = func(string) (map[int]bool, error) { return held, procErr }

	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += checkInterval {
		state := c.Check().HealthStates()[0]
		require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
		require.Nil(t, state.SuggestedActions)
		now = now.Add(checkInterval)
	}
	state := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	raw, err := json.Marshal(c.LastHealthStates())
	require.NoError(t, err)
	require.Contains(t, string(raw), `"repair_actions":["HARDWARE_INSPECTION"]`)

	// A newly disabled GPU has its own window when the first GPU recovers.
	now = now.Add(checkInterval)
	held = map[int]bool{0: true}
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Nil(t, state.SuggestedActions)
	held[1] = true
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeHealthy, state.Health)
	require.Nil(t, state.SuggestedActions)

	held = nil
	procErr = errDaemonNotFound
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += checkInterval {
		require.Nil(t, c.Check().HealthStates()[0].SuggestedActions)
		now = now.Add(checkInterval)
	}
	require.NotNil(t, c.Check().HealthStates()[0].SuggestedActions)
	now = now.Add(checkInterval)
	procErr = errors.New("cannot inspect daemon handles")
	held = map[int]bool{0: true}
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Contains(t, state.Reason, "gpu-b persistence mode supported but not enabled")
	require.NotContains(t, state.Reason, "gpu-a")
	require.Nil(t, state.SuggestedActions)
	procErr = errDaemonNotFound
	require.Nil(t, c.Check().HealthStates()[0].SuggestedActions)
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
			require.False(t, w.observe(readCtx, time.Now(), nil))
			require.False(t, w.observe(ctx, time.Now(), nil))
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
	now := time.Now()
	disabled := []string{"gpu-a"}
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += checkInterval {
		require.False(t, w.observe(ctx, now, disabled))
		now = now.Add(checkInterval)
	}
	var resumed inspectionWindow
	resumed.restore(ctx, db, "boot-a")
	require.True(t, resumed.observe(ctx, now, disabled))
	now = now.Add(checkInterval)
	var rebooted inspectionWindow
	rebooted.restore(ctx, db, "boot-b")
	require.False(t, rebooted.observe(ctx, now, disabled))
}

func TestInspectionWindowObservationGap(t *testing.T) {
	var w inspectionWindow
	ctx := t.Context()
	now := time.Now()
	disabled := []string{"gpu-a"}
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += checkInterval {
		require.False(t, w.observe(ctx, now, disabled))
		now = now.Add(checkInterval)
	}
	require.False(t, w.observe(ctx, now.Add(maxObservationGap), disabled))
}
