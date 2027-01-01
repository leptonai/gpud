// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/pkg/sqlite"
)

type snapshotErrorConnector struct {
	queryErr error
	rowsErr  error
}

func (c *snapshotErrorConnector) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *snapshotErrorConnector) Driver() driver.Driver                        { return snapshotErrorDriver{} }
func (c *snapshotErrorConnector) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *snapshotErrorConnector) Close() error { return nil }
func (c *snapshotErrorConnector) Begin() (driver.Tx, error) {
	return nil, errors.New("begin not supported")
}
func (c *snapshotErrorConnector) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	if c.queryErr != nil {
		return nil, c.queryErr
	}
	return &snapshotErrorRows{err: c.rowsErr}, nil
}

type snapshotErrorDriver struct{}

func (snapshotErrorDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("use connector")
}

type snapshotErrorRows struct {
	err     error
	readRow bool
}

func (*snapshotErrorRows) Columns() []string {
	return []string{"timestamp", "state", "total_link_downed", "link_downed_unavailable"}
}
func (*snapshotErrorRows) Close() error { return nil }
func (r *snapshotErrorRows) Next(dest []driver.Value) error {
	if r.readRow {
		return r.err
	}
	r.readRow = true
	dest[0], dest[1], dest[2], dest[3] = int64(1700000000), "active", int64(5), false
	return nil
}

func TestReadDevPortSnapshotsDriverErrors(t *testing.T) {
	iterationErr := errors.New("snapshot iteration failed")
	tests := []struct {
		name     string
		queryErr error
		rowsErr  error
		wantErr  error
	}{
		{name: "query returns no rows", queryErr: sql.ErrNoRows},
		{name: "iteration fails after a row", rowsErr: iterationErr, wantErr: iterationErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := sql.OpenDB(&snapshotErrorConnector{queryErr: tt.queryErr, rowsErr: tt.rowsErr})
			defer func() { assert.NoError(t, db.Close()) }()
			store := &ibPortsStore{rootCtx: context.Background(), historyTable: "test_snapshots", dbRO: db}

			snapshots, err := store.readDevPortSnapshots("mlx5_0", 1, time.Time{})
			assert.Nil(t, snapshots)
			if tt.wantErr == nil {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, tt.wantErr)
			}
		})
	}
}

func TestReadDevPortSnapshots(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_table",
		dbRO:         dbRO,
	}

	// Create history table
	err := createHistoryTable(ctx, dbRW, store.historyTable)
	require.NoError(t, err)

	// Insert test data for specific device and port
	device := "mlx5_0"
	port := uint(1)
	currentTime := time.Now()

	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-4*time.Hour), device, port, "down", 5)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-3*time.Hour), device, port, "active", 5)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-2*time.Hour), device, port, "active", 7)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-1*time.Hour), device, port, "down", 10)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-30*time.Minute), device, port, "active", 12)

	// Insert data for different device/port to ensure filtering works
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-2*time.Hour), "mlx5_1", 2, "active", 3)

	// Test reading all snapshots for device and port
	snapshots, err := store.readDevPortSnapshots(device, port, time.Time{})
	require.NoError(t, err)
	assert.Len(t, snapshots, 5)

	// Verify snapshots are ordered by timestamp ascending
	for i := 1; i < len(snapshots); i++ {
		assert.True(t, snapshots[i-1].ts.Before(snapshots[i].ts), "Snapshots should be ordered by timestamp")
	}

	// Verify specific snapshot data
	assert.Equal(t, "down", snapshots[0].state)
	assert.Equal(t, uint64(5), snapshots[0].totalLinkDowned)
	assert.Equal(t, "active", snapshots[4].state)
	assert.Equal(t, uint64(12), snapshots[4].totalLinkDowned)
}

func TestReadDevPortSnapshotsWithSinceFilter(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_since_table",
		dbRO:         dbRO,
	}

	// Create history table
	err := createHistoryTable(ctx, dbRW, store.historyTable)
	require.NoError(t, err)

	// Insert test data
	device := "mlx5_0"
	port := uint(1)
	currentTime := time.Now()

	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-4*time.Hour), device, port, "down", 5)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-3*time.Hour), device, port, "active", 5)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-2*time.Hour), device, port, "active", 7)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-1*time.Hour), device, port, "down", 10)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-30*time.Minute), device, port, "active", 12)

	// Test reading snapshots since 2.5 hours ago
	since := currentTime.Add(-2*time.Hour - 30*time.Minute)
	snapshots, err := store.readDevPortSnapshots(device, port, since)
	require.NoError(t, err)
	assert.Len(t, snapshots, 3) // Should exclude the first two entries

	// Verify correct snapshots are returned
	assert.Equal(t, "active", snapshots[0].state)
	assert.Equal(t, uint64(7), snapshots[0].totalLinkDowned)
	assert.Equal(t, "active", snapshots[2].state)
	assert.Equal(t, uint64(12), snapshots[2].totalLinkDowned)
}

func TestReadDevPortSnapshotsNoResults(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_no_results_table",
		dbRO:         dbRO,
	}

	// Create history table
	err := createHistoryTable(ctx, dbRW, store.historyTable)
	require.NoError(t, err)

	// Insert data for different device/port
	currentTime := time.Now()
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-1*time.Hour), "mlx5_1", 2, "active", 3)

	// Test reading snapshots for non-existent device/port
	snapshots, err := store.readDevPortSnapshots("mlx5_0", 1, time.Time{})
	require.NoError(t, err)
	assert.Empty(t, snapshots) // Should return empty slice, not nil
}

func TestReadDevPortSnapshotsWithFutureTimestamp(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_future_table",
		dbRO:         dbRO,
	}

	// Create history table
	err := createHistoryTable(ctx, dbRW, store.historyTable)
	require.NoError(t, err)

	// Insert test data
	device := "mlx5_0"
	port := uint(1)
	currentTime := time.Now()

	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-2*time.Hour), device, port, "active", 5)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-1*time.Hour), device, port, "down", 7)

	// Test reading snapshots since future timestamp
	futureTime := currentTime.Add(1 * time.Hour)
	snapshots, err := store.readDevPortSnapshots(device, port, futureTime)
	require.NoError(t, err)
	assert.Empty(t, snapshots) // Should return empty slice, not nil
}

func TestReadDevPortSnapshotsWithNonExistentTable(t *testing.T) {
	ctx := context.Background()
	_, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store with non-existent table
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "non_existent_table",
		dbRO:         dbRO,
	}

	// Test reading snapshots from non-existent table
	snapshots, err := store.readDevPortSnapshots("mlx5_0", 1, time.Time{})
	require.Error(t, err)
	assert.Nil(t, snapshots)
}

func TestReadDevPortSnapshotsWithClosedDB(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_closed_db_table",
		dbRO:         dbRO,
	}

	// Create history table
	err := createHistoryTable(ctx, dbRW, store.historyTable)
	require.NoError(t, err)

	// Close the read-only database
	_ = dbRO.Close()

	// Test reading snapshots with closed database
	snapshots, err := store.readDevPortSnapshots("mlx5_0", 1, time.Time{})
	require.Error(t, err)
	assert.Nil(t, snapshots)
}

func TestReadDevPortSnapshotsWithCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_canceled_table",
		dbRO:         dbRO,
	}

	// Create history table
	err := createHistoryTable(ctx, dbRW, store.historyTable)
	require.NoError(t, err)

	// Cancel context
	cancel()

	// Test reading snapshots with canceled context
	snapshots, err := store.readDevPortSnapshots("mlx5_0", 1, time.Time{})
	require.Error(t, err)
	assert.Nil(t, snapshots)
}

func TestReadDevPortSnapshotsWithTimeout(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create history table first with a valid context
	historyTable := "test_snapshots_timeout_table"
	err := createHistoryTable(ctx, dbRW, historyTable)
	require.NoError(t, err)

	// Insert some test data
	device := "mlx5_0"
	port := uint(1)
	currentTime := time.Now()
	insertSnapshotData(ctx, t, dbRW, historyTable, currentTime.Add(-1*time.Hour), device, port, "active", 5)

	// Create store with a canceled context to simulate timeout/cancellation
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	store := &ibPortsStore{
		rootCtx:      canceledCtx,
		historyTable: historyTable,
		dbRO:         dbRO,
	}

	// Test reading snapshots with canceled context - should reliably fail
	snapshots, err := store.readDevPortSnapshots(device, port, time.Time{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context canceled")
	assert.Nil(t, snapshots)
}

func TestReadDevPortSnapshotsWithInvalidData(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_invalid_data_table",
		dbRO:         dbRO,
	}

	// Create a table with incompatible schema
	_, err := dbRW.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (
		timestamp TEXT,
		state TEXT,
		total_link_downed TEXT,
		extra_info TEXT,
		device TEXT,
		port INTEGER
	)`, store.historyTable))
	require.NoError(t, err)

	// Insert data with invalid timestamp format
	_, err = dbRW.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s VALUES (?, ?, ?, ?, ?, ?)`,
		store.historyTable), "invalid_timestamp", "active", "invalid_number", "", "mlx5_0", 1)
	require.NoError(t, err)

	// Test reading snapshots with invalid data
	snapshots, err := store.readDevPortSnapshots("mlx5_0", 1, time.Time{})
	require.Error(t, err)
	assert.Nil(t, snapshots)
}

func TestReadDevPortSnapshotsLargeDataSet(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_large_table",
		dbRO:         dbRO,
	}

	// Create history table
	err := createHistoryTable(ctx, dbRW, store.historyTable)
	require.NoError(t, err)

	// Insert large dataset
	device := "mlx5_0"
	port := uint(1)
	currentTime := time.Now()
	numEntries := 1000

	totalLinkDowned := uint64(0)
	for i := range numEntries {
		ts := currentTime.Add(-time.Duration(i) * time.Minute)
		state := "active"
		if i%10 == 0 {
			state = "down"
		}
		if i > 0 && i%10 == 0 {
			totalLinkDowned++
		}
		insertSnapshotData(ctx, t, dbRW, store.historyTable, ts, device, port, state, totalLinkDowned)
	}

	// Test reading all snapshots
	snapshots, err := store.readDevPortSnapshots(device, port, time.Time{})
	require.NoError(t, err)
	assert.Len(t, snapshots, numEntries)

	// Verify ordering
	for i := 1; i < len(snapshots); i++ {
		assert.True(t, snapshots[i-1].ts.Before(snapshots[i].ts), "Snapshots should be ordered by timestamp")
	}
}

func TestReadDevPortSnapshotsWithSpecialCharacters(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_special_chars_table",
		dbRO:         dbRO,
	}

	// Create history table
	err := createHistoryTable(ctx, dbRW, store.historyTable)
	require.NoError(t, err)

	// Insert data with special characters in device name
	device := "mlx5_0-test!@#$%"
	port := uint(1)
	currentTime := time.Now()

	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-1*time.Hour), device, port, "active", 5)

	// Test reading snapshots with special characters
	snapshots, err := store.readDevPortSnapshots(device, port, time.Time{})
	require.NoError(t, err)
	assert.Len(t, snapshots, 1)
	assert.Equal(t, "active", snapshots[0].state)
	assert.Equal(t, uint64(5), snapshots[0].totalLinkDowned)
}

func TestReadDevPortSnapshotsWithZeroValues(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_zero_values_table",
		dbRO:         dbRO,
	}

	// Create history table
	err := createHistoryTable(ctx, dbRW, store.historyTable)
	require.NoError(t, err)

	// Insert data with zero values
	device := "mlx5_0"
	port := uint(0) // Zero port
	currentTime := time.Now()

	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-1*time.Hour), device, port, "down", 0)

	// Test reading snapshots with zero values
	snapshots, err := store.readDevPortSnapshots(device, port, time.Time{})
	require.NoError(t, err)
	assert.Len(t, snapshots, 1)
	assert.Equal(t, "down", snapshots[0].state)
	assert.Equal(t, uint64(0), snapshots[0].totalLinkDowned)
}

func TestReadDevPortSnapshotsWithExactTimestampMatch(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create store
	store := &ibPortsStore{
		rootCtx:      ctx,
		historyTable: "test_snapshots_exact_match_table",
		dbRO:         dbRO,
	}

	// Create history table
	err := createHistoryTable(ctx, dbRW, store.historyTable)
	require.NoError(t, err)

	// Insert test data
	device := "mlx5_0"
	port := uint(1)
	currentTime := time.Now()

	exactTime := currentTime.Add(-1 * time.Hour)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, exactTime, device, port, "active", 5)
	insertSnapshotData(ctx, t, dbRW, store.historyTable, currentTime.Add(-30*time.Minute), device, port, "down", 7)

	// Test reading snapshots with exact timestamp match
	snapshots, err := store.readDevPortSnapshots(device, port, exactTime)
	require.NoError(t, err)
	assert.Len(t, snapshots, 2) // Should include the exact match and later entries

	// Verify first snapshot matches the exact timestamp
	assert.Equal(t, exactTime.Unix(), snapshots[0].ts.Unix())
	assert.Equal(t, "active", snapshots[0].state)
	assert.Equal(t, uint64(5), snapshots[0].totalLinkDowned)
}

func TestDevPortSnapshotStructure(t *testing.T) {
	// Test the devPortSnapshot struct
	ts := time.Now()
	snapshot := devPortSnapshot{
		ts:              ts,
		state:           "active",
		totalLinkDowned: 42,
	}

	assert.Equal(t, ts, snapshot.ts)
	assert.Equal(t, "active", snapshot.state)
	assert.Equal(t, uint64(42), snapshot.totalLinkDowned)
}

func TestDevPortSnapshotsSlice(t *testing.T) {
	// Test the devPortSnapshots slice type
	snapshots := devPortSnapshots{
		{ts: time.Now(), state: "active", totalLinkDowned: 1},
		{ts: time.Now().Add(1 * time.Hour), state: "down", totalLinkDowned: 2},
	}

	assert.Len(t, snapshots, 2)
	assert.Equal(t, "active", snapshots[0].state)
	assert.Equal(t, "down", snapshots[1].state)
}

// Helper function to insert snapshot test data
func insertSnapshotData(ctx context.Context, t *testing.T, dbRW *sql.DB, tableName string, ts time.Time, device string, port uint, state string, totalLinkDowned uint64) {
	t.Helper()

	query := `INSERT INTO ` + tableName + ` (` + // #nosec G202 -- Table and column names are fixed test identifiers.
		historyTableColumnTimestamp + `, ` +
		historyTableColumnDevice + `, ` +
		historyTableColumnPort + `, ` +
		historyTableColumnLinkLayer + `, ` +
		historyTableColumnState + `, ` +
		historyTableColumnPhysicalState + `, ` +
		historyTableColumnRateGBSec + `, ` +
		historyTableColumnTotalLinkDowned + `, ` +
		historyTableColumnEventType + `, ` +
		historyTableColumnEventReason + `, ` +
		historyTableColumnExtraInfo + `) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	_, err := dbRW.ExecContext(ctx, query, ts.Unix(), device, port, "infiniband", state, "linkup", 100, totalLinkDowned, "", "", "")
	require.NoError(t, err)
}
