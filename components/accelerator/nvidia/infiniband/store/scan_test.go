package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestScanPersistsDetectedEvents(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)
	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	now := time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC)
	s.getTimeNow = func() time.Time { return now }
	s.retentionPeriod = time.Hour
	s.ibPortFlapDownIntervalThreshold = 20 * time.Second
	s.ibPortFlapBackToActiveThreshold = 2
	s.ibPortDropThreshold = 2 * time.Minute
	s.updateAllDeviceValues(map[string]any{"mlx5_0": nil})
	s.updateAllPortValues(map[uint]any{1: nil})

	firstDown := now.Add(-10 * time.Minute)
	secondDown := now.Add(-9 * time.Minute)
	flapTime := secondDown.Add(30 * time.Second)
	dropStart := now.Add(-5 * time.Minute)
	dropTime := now.Add(-2 * time.Minute)
	for _, snapshot := range []struct {
		ts    time.Time
		state string
	}{
		{firstDown, "down"},
		{firstDown.Add(25 * time.Second), "down"},
		{firstDown.Add(30 * time.Second), "active"},
		{secondDown, "down"},
		{secondDown.Add(25 * time.Second), "down"},
		{flapTime, "active"},
		{dropStart, "down"},
		{dropTime, "down"},
	} {
		insertSnapshotData(ctx, t, dbRW, s.historyTable, snapshot.ts, "mlx5_0", 1, snapshot.state, 5)
	}

	require.NoError(t, store.Scan())

	query := fmt.Sprintf("SELECT timestamp, event_type, event_reason FROM %s WHERE event_type != '' ORDER BY timestamp", s.historyTable)
	rows, err := dbRO.QueryContext(ctx, query)
	require.NoError(t, err)
	defer func() { assert.NoError(t, rows.Close()) }()

	type eventMark struct {
		timestamp int64
		eventType string
		reason    string
	}
	var marks []eventMark
	for rows.Next() {
		var mark eventMark
		require.NoError(t, rows.Scan(&mark.timestamp, &mark.eventType, &mark.reason))
		marks = append(marks, mark)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []eventMark{
		{flapTime.Unix(), EventTypeIbPortFlap, fmt.Sprintf("mlx5_0 port 1 down since %s (and flapped back to active)", secondDown.Format(time.RFC3339))},
		{dropTime.Unix(), EventTypeIbPortDrop, fmt.Sprintf("mlx5_0 port 1 down since %s", dropStart.Format(time.RFC3339))},
	}, marks)
}

func TestScan(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Add some mock devices and ports to scan
	s.updateAllDeviceValues(map[string]any{"mlx5_0": nil, "mlx5_1": nil})
	s.updateAllPortValues(map[uint]any{1: nil, 2: nil})

	// Test basic scan operation
	err = store.Scan()
	require.NoError(t, err)
}

func TestScanWithNoDevicesOrPorts(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	// Scan with no devices or ports should still work
	err = store.Scan()
	require.NoError(t, err)
}

func TestScanWithTombstoneTimestamp(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Add some mock devices and ports
	s.updateAllDeviceValues(map[string]any{"mlx5_0": nil})
	s.updateAllPortValues(map[uint]any{1: nil})

	// Set tombstone timestamp
	tombstoneTime := time.Now().Add(-1 * time.Hour)
	err = setTombstoneTimestamp(ctx, dbRW, s.metadataTable, tombstoneTime)
	require.NoError(t, err)

	// Scan should use tombstone timestamp for since calculation
	err = store.Scan()
	require.NoError(t, err)
}

func TestScanWithTombstoneTimestampError(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Corrupt the metadata table to cause getTombstoneTimestamp to fail
	s.configMu.Lock()
	s.metadataTable = "non_existent_table"
	s.configMu.Unlock()

	// Scan should fail when getTombstoneTimestamp fails
	err = store.Scan()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no such table")
}

func TestScanWithScanIBPortDropsError(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Add devices and ports
	s.updateAllDeviceValues(map[string]any{"mlx5_0": nil})
	s.updateAllPortValues(map[uint]any{1: nil})

	// Corrupt the history table to cause scanIBPortDrops to fail
	s.configMu.Lock()
	s.historyTable = "non_existent_table"
	s.configMu.Unlock()

	// Scan should fail when scanIBPortDrops fails
	err = store.Scan()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no such table")
}

func TestScanWithScanIBPortFlapsError(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Add devices and ports
	s.updateAllDeviceValues(map[string]any{"mlx5_0": nil})
	s.updateAllPortValues(map[uint]any{1: nil})

	// Corrupt the history table to make scanIBPortFlaps fail
	s.configMu.Lock()
	s.historyTable = "non_existent_table"
	s.configMu.Unlock()

	// This should fail when trying to scan flaps
	err = store.Scan()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no such table")
}

func TestScanWithSetEventTypeError(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Add devices and ports
	s.updateAllDeviceValues(map[string]any{"mlx5_0": nil})
	s.updateAllPortValues(map[uint]any{1: nil})

	// Insert test data that would create a drop event
	currentTime := time.Now()
	insertData(ctx, t, dbRW, s.historyTable, currentTime.Add(-10*time.Minute), "mlx5_0", 1, "")
	insertData(ctx, t, dbRW, s.historyTable, currentTime.Add(-9*time.Minute), "mlx5_0", 1, "")
	insertData(ctx, t, dbRW, s.historyTable, currentTime.Add(-8*time.Minute), "mlx5_0", 1, "")

	// Corrupt the history table to make SetEventType fail
	// This will cause the UPDATE statement in SetEventType to fail
	s.configMu.Lock()
	s.historyTable = "non_existent_table"
	s.configMu.Unlock()

	// This should fail when trying to set event types
	err = store.Scan()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no such table")
}

func TestScanWithCustomThresholds(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Set specific thresholds for testing
	s.configMu.Lock()
	s.ibPortDropThreshold = 30 * time.Minute
	s.ibPortFlapDownIntervalThreshold = 45 * time.Minute
	s.retentionPeriod = 2 * time.Hour
	s.configMu.Unlock()

	// Add devices and ports
	s.updateAllDeviceValues(map[string]any{"mlx5_0": nil})
	s.updateAllPortValues(map[uint]any{1: nil})

	// Scan should work with configured thresholds
	err = store.Scan()
	require.NoError(t, err)
}

func TestScanWithZeroTombstoneTimestamp(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Add devices and ports
	s.updateAllDeviceValues(map[string]any{"mlx5_0": nil})
	s.updateAllPortValues(map[uint]any{1: nil})

	// Verify tombstone timestamp is zero initially
	tombstoneTS, err := getTombstoneTimestamp(ctx, dbRO, s.metadataTable)
	require.NoError(t, err)
	assert.True(t, tombstoneTS.IsZero())

	// Scan should use retention period when tombstone is zero
	err = store.Scan()
	require.NoError(t, err)
}

func TestScanWithTombstoneBeforeRetentionPeriod(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Add devices and ports
	s.updateAllDeviceValues(map[string]any{"mlx5_0": nil})
	s.updateAllPortValues(map[uint]any{1: nil})

	// Set tombstone timestamp to be before retention period
	tombstoneTime := time.Now().Add(-3 * time.Hour)
	err = setTombstoneTimestamp(ctx, dbRW, s.metadataTable, tombstoneTime)
	require.NoError(t, err)

	// Scan should use retention period since tombstone is older
	err = store.Scan()
	require.NoError(t, err)
}

func TestScanWithContextTimeout(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Use a context with very short timeout
	shortCtx, cancel := context.WithTimeout(ctx, 1*time.Nanosecond)
	defer cancel()
	s.configMu.Lock()
	s.rootCtx = shortCtx
	s.configMu.Unlock()

	// Add devices and ports
	s.updateAllDeviceValues(map[string]any{"mlx5_0": nil})
	s.updateAllPortValues(map[uint]any{1: nil})

	// Scan should fail due to context timeout
	err = store.Scan()
	require.Error(t, err)
}

func TestScanSeparatesRestrictedAndMeasuredDropWindows(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	st, err := New(t.Context(), dbRW, dbRO)
	require.NoError(t, err)
	s := st.(*ibPortsStore)
	start := time.Now().UTC().Truncate(time.Second).Add(-30 * time.Minute)
	s.ibPortDropThreshold = 4 * time.Minute
	s.ibPortFlapDownIntervalThreshold = time.Minute
	s.ibPortFlapBackToActiveThreshold = 1
	insert := func(minute int, state string, unavailable bool, counter uint64) {
		t.Helper()
		require.NoError(t, st.Insert(start.Add(time.Duration(minute)*time.Minute), []types.IBPort{{
			Device: "mlx5_0", Port: 1, LinkLayer: "InfiniBand", State: state,
			LinkDownedUnavailable: unavailable, TotalLinkDowned: counter,
		}}))
	}
	events := func() []Event {
		t.Helper()
		require.NoError(t, st.Scan())
		found, err := st.LastEvents(start)
		require.NoError(t, err)
		return found
	}

	insert(0, "down", true, 0)
	insert(4, "down", true, 0)
	restricted := events()
	require.Len(t, restricted, 1)
	require.Equal(t, EventTypeIbPortDrop, restricted[0].EventType)
	require.Contains(t, restricted[0].EventReason, "counter unavailable")
	insert(5, "active", true, 0)
	flap := events()
	require.Len(t, flap, 1)
	require.Equal(t, EventTypeIbPortFlap, flap[0].EventType)
	require.True(t, flap[0].Port.LinkDownedUnavailable)

	insert(6, "down", false, 0)
	insert(8, "down", true, 0)
	insert(10, "down", false, 0)
	require.Equal(t, flap, events())
	insert(11, "down", false, 1)
	insert(15, "down", false, 1)
	require.Equal(t, flap, events(), "a changed counter during the same down period is a potential flap")
	insert(16, "down", true, 0)
	insert(17, "down", false, 1)
	insert(21, "down", false, 1)
	drop := events()
	require.Len(t, drop, 1)
	require.Equal(t, EventTypeIbPortDrop, drop[0].EventType)
	require.False(t, drop[0].Port.LinkDownedUnavailable)
	require.Contains(t, drop[0].EventReason, start.Add(17*time.Minute).Format(time.RFC3339))
}

func TestScanEventUpdateFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		message   string
		snapshots []struct {
			offset time.Duration
			state  string
		}
	}{
		{
			name: "drop", message: "drop update rejected",
			snapshots: []struct {
				offset time.Duration
				state  string
			}{{-5 * time.Minute, "down"}, {-2 * time.Minute, "down"}},
		},
		{
			name: "flap", message: "flap update rejected",
			snapshots: []struct {
				offset time.Duration
				state  string
			}{
				{-10 * time.Minute, "down"}, {-10*time.Minute + 25*time.Second, "down"}, {-10*time.Minute + 30*time.Second, "active"},
				{-9 * time.Minute, "down"}, {-9*time.Minute + 25*time.Second, "down"}, {-9*time.Minute + 30*time.Second, "active"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
			defer cleanup()
			store, err := New(ctx, dbRW, dbRO)
			require.NoError(t, err)
			s := store.(*ibPortsStore)
			now := time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC)
			s.getTimeNow = func() time.Time { return now }
			s.retentionPeriod = time.Hour
			s.ibPortDropThreshold = 2 * time.Minute
			if tc.name == "flap" {
				s.ibPortDropThreshold = time.Hour
			}
			s.ibPortFlapDownIntervalThreshold = 20 * time.Second
			s.ibPortFlapBackToActiveThreshold = 2
			s.updateAllDeviceValues(map[string]any{"mlx5_0": nil})
			s.updateAllPortValues(map[uint]any{1: nil})
			for _, snapshot := range tc.snapshots {
				insertSnapshotData(ctx, t, dbRW, s.historyTable, now.Add(snapshot.offset), "mlx5_0", 1, snapshot.state, 5)
			}

			drops, err := s.scanIBPortDrops("mlx5_0", 1, now.Add(-time.Hour))
			require.NoError(t, err)
			flaps, err := s.scanIBPortFlaps("mlx5_0", 1, now.Add(-time.Hour))
			require.NoError(t, err)
			if tc.name == "drop" {
				require.Len(t, drops, 1)
			} else {
				require.Empty(t, drops)
				require.Len(t, flaps, 1)
			}

			_, err = dbRW.ExecContext(ctx, fmt.Sprintf("CREATE TRIGGER reject_event BEFORE UPDATE ON %s BEGIN SELECT RAISE(FAIL, '%s'); END", s.historyTable, tc.message))
			require.NoError(t, err)
			err = store.Scan()
			require.ErrorContains(t, err, tc.message)

			var marked int
			err = dbRO.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE COALESCE(event_type, '') != '' OR COALESCE(event_reason, '') != ''", s.historyTable)).Scan(&marked)
			require.NoError(t, err)
			assert.Zero(t, marked)
		})
	}
}
