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

	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestNewStore(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)
	require.NotNil(t, store)

	// Verify that the store implements the Store interface
	require.Implements(t, (*Store)(nil), store)
}

func TestNewStoreWithCustomValues(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)
	require.NotNil(t, store)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Verify default values are set correctly
	assert.Equal(t, defaultHistoryTable, s.historyTable)
	assert.Equal(t, defaultMetadataTable, s.metadataTable)
	assert.Equal(t, defaultMinInsertInterval, s.minInsertInterval)
	assert.Equal(t, defaultPurgeInterval, s.purgeInterval)
	assert.NotNil(t, s.getTimeNow)
	assert.NotNil(t, s.allDeviceValues)
	assert.NotNil(t, s.allPortValues)
}

func TestReadAllDeviceValuesErrorHandling(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	tableName := "test_history_table"

	// Test with non-existent table
	_, err := readAllDeviceValues(ctx, dbRO, "non_existent_table")
	require.Error(t, err)

	// Create table and add some test data
	err = createHistoryTable(ctx, dbRW, tableName)
	require.NoError(t, err)

	// Insert test data.
	insertQuery := `INSERT INTO ` + tableName + ` (` + // #nosec G202 -- Table and column names are fixed test identifiers.
		historyTableColumnTimestamp + `, ` +
		historyTableColumnDevice + `, ` +
		historyTableColumnPort + `, ` +
		historyTableColumnLinkLayer + `, ` +
		historyTableColumnState + `, ` +
		historyTableColumnPhysicalState + `, ` +
		historyTableColumnRateGBSec + `, ` +
		historyTableColumnTotalLinkDowned + `) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`

	_, err = dbRW.ExecContext(ctx, insertQuery, "2024-01-01T12:00:00Z", "mlx5_0", "1", "InfiniBand", "Active", "LinkUp", 100, 0)
	require.NoError(t, err)
	_, err = dbRW.ExecContext(ctx, insertQuery, "2024-01-01T12:01:00Z", "mlx5_1", "2", "InfiniBand", "Active", "LinkUp", 200, 0)
	require.NoError(t, err)

	// Test successful read
	devices, err := readAllDeviceValues(ctx, dbRO, tableName)
	require.NoError(t, err)
	assert.Len(t, devices, 2)
	assert.Contains(t, devices, "mlx5_0")
	assert.Contains(t, devices, "mlx5_1")

	// Test with closed database
	_ = dbRO.Close()
	_, err = readAllDeviceValues(ctx, dbRO, tableName)
	require.Error(t, err)
}

func TestReadAllPortValuesErrorHandling(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	tableName := "test_history_table"

	// Test with non-existent table
	_, err := readAllPortValues(ctx, dbRO, "non_existent_table")
	require.Error(t, err)

	// Create table and add some test data
	err = createHistoryTable(ctx, dbRW, tableName)
	require.NoError(t, err)

	// Insert test data
	//nolint:gosec // tableName and columns are test-controlled identifiers.
	insertQuery := fmt.Sprintf(`INSERT INTO %s (%s, %s, %s, %s, %s, %s, %s, %s) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		tableName,
		historyTableColumnTimestamp,
		historyTableColumnDevice,
		historyTableColumnPort,
		historyTableColumnLinkLayer,
		historyTableColumnState,
		historyTableColumnPhysicalState,
		historyTableColumnRateGBSec,
		historyTableColumnTotalLinkDowned)

	_, err = dbRW.ExecContext(ctx, insertQuery, "2024-01-01T12:00:00Z", "mlx5_0", "1", "InfiniBand", "Active", "LinkUp", 100, 0)
	require.NoError(t, err)
	_, err = dbRW.ExecContext(ctx, insertQuery, "2024-01-01T12:01:00Z", "mlx5_1", "2", "InfiniBand", "Active", "LinkUp", 200, 0)
	require.NoError(t, err)

	// Test successful read
	ports, err := readAllPortValues(ctx, dbRO, tableName)
	require.NoError(t, err)
	assert.Len(t, ports, 2)
	assert.Contains(t, ports, uint(1))
	assert.Contains(t, ports, uint(2))

	// Test with closed database
	_ = dbRO.Close()
	_, err = readAllPortValues(ctx, dbRO, tableName)
	require.Error(t, err)
}

func TestCreateHistoryTableTransactionErrors(t *testing.T) {
	ctx := context.Background()
	dbRW, _, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	tableName := "test_history_table"

	// Test successful creation
	err := createHistoryTable(ctx, dbRW, tableName)
	require.NoError(t, err)

	// Test with closed database - should fail to begin transaction
	_ = dbRW.Close()
	err = createHistoryTable(ctx, dbRW, "test_table_2")
	require.Error(t, err)
}

func TestCreateTableErrors(t *testing.T) {
	ctx := context.Background()
	dbRW, _, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Close database to simulate error conditions
	_ = dbRW.Close()

	// Test transaction begin failure
	err := createHistoryTable(ctx, dbRW, "test_table")
	require.Error(t, err)
}

func TestCreateHistoryTableWithIndexErrors(t *testing.T) {
	ctx := context.Background()
	dbRW, _, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create a table with an invalid name that would cause index creation to fail
	tableName := "invalid-table-name-with-reserved-characters"
	err := createHistoryTable(ctx, dbRW, tableName)
	// SQLite might be permissive with table names, but the test ensures we handle errors
	// The actual error depends on SQLite's behavior
	// Since SQLite is quite permissive, we test that it doesn't panic
	if err != nil {
		t.Logf("Expected error for invalid table name: %v", err)
	}
}

func TestCreateHistoryTableSuccess(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	testTable := "test_history_table"
	err := createHistoryTable(ctx, dbRW, testTable)
	require.NoError(t, err)

	// Verify table was created by checking if we can query it
	//nolint:gosec // testTable is a test-controlled identifier.
	query := fmt.Sprintf(`SELECT name FROM sqlite_master WHERE type='table' AND name='%s'`, testTable)
	row := dbRO.QueryRowContext(ctx, query)
	var tableName string
	err = row.Scan(&tableName)
	require.NoError(t, err)
	assert.Equal(t, testTable, tableName)

	// Verify indexes were created
	//nolint:gosec // testTable is a test-controlled identifier.
	query = fmt.Sprintf(`SELECT name FROM sqlite_master WHERE type='index' AND tbl_name='%s'`, testTable)
	rows, err := dbRO.QueryContext(ctx, query)
	require.NoError(t, err)
	defer func() {
		_ = rows.Close()
	}()

	var indexCount int
	for rows.Next() {
		var indexName string
		err := rows.Scan(&indexName)
		require.NoError(t, err)
		indexCount++
	}
	assert.GreaterOrEqual(t, indexCount, 5, "Should have created at least 5 indexes")
}

func TestGetLastTimestampWithClosedDB(t *testing.T) {
	ctx := context.Background()
	_, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Close the read-only database to force an error
	_ = dbRO.Close()

	// This should return an error when trying to query a closed database
	_, err := readLastTimestamp(ctx, dbRO, "non_existent_table")
	require.Error(t, err)
}

func TestSelectAllDevices(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create table
	tableName := "test_select_devices"
	err := createHistoryTable(ctx, dbRW, tableName)
	require.NoError(t, err)

	// Test empty table - should return empty map
	devices, err := readAllDeviceValues(ctx, dbRO, tableName)
	require.NoError(t, err)
	assert.Len(t, devices, 0)

	// Insert test data with various devices
	//nolint:gosec // tableName is a test-controlled identifier.
	insertSQL := fmt.Sprintf(`INSERT INTO %s (timestamp, device, port, link_layer, state, physical_state, rate_gb_sec, total_link_downed, event_type, event_reason, extra_info) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, tableName)

	// Insert multiple entries with same device
	_, err = dbRW.ExecContext(ctx, insertSQL, time.Now().Unix(), "mlx5_0", 1, "infiniband", "active", "linkup", 400, 0, "", "", "")
	require.NoError(t, err)
	_, err = dbRW.ExecContext(ctx, insertSQL, time.Now().Unix(), "mlx5_0", 2, "infiniband", "active", "linkup", 400, 0, "", "", "")
	require.NoError(t, err)

	// Insert different devices
	_, err = dbRW.ExecContext(ctx, insertSQL, time.Now().Unix(), "mlx5_1", 1, "ethernet", "down", "linkdown", 0, 0, "", "", "")
	require.NoError(t, err)
	_, err = dbRW.ExecContext(ctx, insertSQL, time.Now().Unix(), "mlx5_2", 1, "infiniband", "active", "linkup", 200, 0, "", "", "")
	require.NoError(t, err)

	// Get all devices - should return unique devices
	devices, err = readAllDeviceValues(ctx, dbRO, tableName)
	require.NoError(t, err)
	assert.Len(t, devices, 3)
	assert.Contains(t, devices, "mlx5_0")
	assert.Contains(t, devices, "mlx5_1")
	assert.Contains(t, devices, "mlx5_2")
}

func TestSelectAllDevicesWithErrors(t *testing.T) {
	ctx := context.Background()
	_, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Test with non-existent table
	devices, err := readAllDeviceValues(ctx, dbRO, "non_existent_table")
	require.Error(t, err)
	assert.Nil(t, devices)

	// Test with closed database
	_ = dbRO.Close()
	devices, err = readAllDeviceValues(ctx, dbRO, "any_table")
	require.Error(t, err)
	assert.Nil(t, devices)
}

func TestSelectAllPorts(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create table
	tableName := "test_select_ports"
	err := createHistoryTable(ctx, dbRW, tableName)
	require.NoError(t, err)

	// Test empty table - should return empty map
	ports, err := readAllPortValues(ctx, dbRO, tableName)
	require.NoError(t, err)
	assert.Len(t, ports, 0)

	// Insert test data with various ports
	//nolint:gosec // tableName is a test-controlled identifier.
	insertSQL := fmt.Sprintf(`INSERT INTO %s (timestamp, device, port, link_layer, state, physical_state, rate_gb_sec, total_link_downed, event_type, event_reason, extra_info) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, tableName)

	// Insert multiple entries with same port
	_, err = dbRW.ExecContext(ctx, insertSQL, time.Now().Unix(), "mlx5_0", 1, "infiniband", "active", "linkup", 400, 0, "", "", "")
	require.NoError(t, err)
	_, err = dbRW.ExecContext(ctx, insertSQL, time.Now().Unix(), "mlx5_1", 1, "ethernet", "down", "linkdown", 0, 0, "", "", "")
	require.NoError(t, err)

	// Insert different ports
	_, err = dbRW.ExecContext(ctx, insertSQL, time.Now().Unix(), "mlx5_0", 2, "infiniband", "active", "linkup", 400, 0, "", "", "")
	require.NoError(t, err)
	_, err = dbRW.ExecContext(ctx, insertSQL, time.Now().Unix(), "mlx5_2", 3, "infiniband", "active", "linkup", 200, 0, "", "", "")
	require.NoError(t, err)
	_, err = dbRW.ExecContext(ctx, insertSQL, time.Now().Unix(), "mlx5_3", 10, "infiniband", "active", "linkup", 100, 0, "", "", "")
	require.NoError(t, err)

	// Get all ports - should return unique ports
	ports, err = readAllPortValues(ctx, dbRO, tableName)
	require.NoError(t, err)
	assert.Len(t, ports, 4)
	assert.Contains(t, ports, uint(1))
	assert.Contains(t, ports, uint(2))
	assert.Contains(t, ports, uint(3))
	assert.Contains(t, ports, uint(10))
}

func TestSelectAllPortsWithErrors(t *testing.T) {
	ctx := context.Background()
	_, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Test with non-existent table
	ports, err := readAllPortValues(ctx, dbRO, "non_existent_table")
	require.Error(t, err)
	assert.Nil(t, ports)

	// Test with closed database
	_ = dbRO.Close()
	ports, err = readAllPortValues(ctx, dbRO, "any_table")
	require.Error(t, err)
	assert.Nil(t, ports)
}

func TestSelectAllDevicesQueryError(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create table with correct schema first to test Rows.Err() path
	tableName := "test_scan_error"
	err := createHistoryTable(ctx, dbRW, tableName)
	require.NoError(t, err)

	// Close the database after creating table to force rows.Err()
	_ = dbRO.Close()

	// This should succeed initially but fail on query
	devices, err := readAllDeviceValues(ctx, dbRO, tableName)
	require.Error(t, err)
	assert.Nil(t, devices)
}

func TestSelectAllPortsRowsError(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create a table with incompatible schema to trigger scan error
	tableName := "test_port_scan_error"
	//nolint:gosec // tableName is a test-controlled identifier.
	_, err := dbRW.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (port TEXT)`, tableName))
	require.NoError(t, err)

	// Insert string data where we expect uint
	//nolint:gosec // tableName is a test-controlled identifier.
	_, err = dbRW.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (port) VALUES ('not_a_number')`, tableName))
	require.NoError(t, err)

	// This should fail when trying to scan string as uint
	ports, err := readAllPortValues(ctx, dbRO, tableName)
	require.Error(t, err)
	assert.Nil(t, ports)
}

func TestNewStoreWithSelectErrors(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create table first
	err := createHistoryTable(ctx, dbRW, defaultHistoryTable)
	require.NoError(t, err)

	// Close the read-only database to force selectAllDevices/selectAllPorts to fail
	_ = dbRO.Close()

	// New should fail when it can't query existing devices/ports
	_, err = New(ctx, dbRW, dbRO)
	require.Error(t, err)
}

func TestNewStoreWithGetLastTimestampError(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create table first
	err := createHistoryTable(ctx, dbRW, defaultHistoryTable)
	require.NoError(t, err)

	// Close the read-only database to force getLastTimestamp to fail
	_ = dbRO.Close()

	// New should fail when it can't get the last timestamp
	_, err = New(ctx, dbRW, dbRO)
	require.Error(t, err)
}

func TestNewStoreWithMetadataTableCreationError(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create history table first
	err := createHistoryTable(ctx, dbRW, defaultHistoryTable)
	require.NoError(t, err)

	// Close the write database to force metadata table creation to fail
	_ = dbRW.Close()

	// New should fail when it can't create metadata table
	_, err = New(ctx, dbRW, dbRO)
	require.Error(t, err)
}

func TestStoreInitialization(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Insert some test data before creating store
	err := createHistoryTable(ctx, dbRW, defaultHistoryTable)
	require.NoError(t, err)

	// Insert test data
	//nolint:gosec // defaultHistoryTable is a test-controlled identifier.
	insertSQL := fmt.Sprintf(`INSERT INTO %s (timestamp, device, port, link_layer, state, physical_state, rate_gb_sec, total_link_downed, event_type, event_reason, extra_info) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, defaultHistoryTable)
	testTime := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	_, err = dbRW.ExecContext(ctx, insertSQL, testTime.Unix(), "mlx5_0", 1, "infiniband", "active", "linkup", 400, 0, "", "", "")
	require.NoError(t, err)
	_, err = dbRW.ExecContext(ctx, insertSQL, testTime.Unix(), "mlx5_1", 2, "infiniband", "active", "linkup", 200, 0, "", "", "")
	require.NoError(t, err)

	// Create store - should initialize with existing data
	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Verify initialization
	assert.Equal(t, testTime.Unix(), s.getLastInsertTimestamp().Unix())

	devices := s.getAllDeviceValues()
	assert.Contains(t, devices, "mlx5_0")
	assert.Contains(t, devices, "mlx5_1")
	assert.Len(t, devices, 2)

	ports := s.getAllPortValues()
	assert.Contains(t, ports, uint(1))
	assert.Contains(t, ports, uint(2))
	assert.Len(t, ports, 2)
}

func TestUpdateAllDeviceValues(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Initial state should be empty
	devices := s.getAllDeviceValues()
	assert.Empty(t, devices)

	// Update with new devices
	newDevices := map[string]any{
		"mlx5_0": nil,
		"mlx5_1": nil,
	}
	s.updateAllDeviceValues(newDevices)

	// Verify devices were added
	devices = s.getAllDeviceValues()
	assert.Contains(t, devices, "mlx5_0")
	assert.Contains(t, devices, "mlx5_1")
	assert.Len(t, devices, 2)

	// Update with overlapping devices
	moreDevices := map[string]any{
		"mlx5_1": nil, // Already exists
		"mlx5_2": nil, // New device
	}
	s.updateAllDeviceValues(moreDevices)

	// Verify all devices are present
	devices = s.getAllDeviceValues()
	assert.Contains(t, devices, "mlx5_0")
	assert.Contains(t, devices, "mlx5_1")
	assert.Contains(t, devices, "mlx5_2")
	assert.Len(t, devices, 3)
}

func TestUpdateAllPortValues(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Initial state should be empty
	ports := s.getAllPortValues()
	assert.Empty(t, ports)

	// Update with new ports
	newPorts := map[uint]any{
		1: nil,
		2: nil,
	}
	s.updateAllPortValues(newPorts)

	// Verify ports were added
	ports = s.getAllPortValues()
	assert.Contains(t, ports, uint(1))
	assert.Contains(t, ports, uint(2))
	assert.Len(t, ports, 2)

	// Update with overlapping ports
	morePorts := map[uint]any{
		2: nil, // Already exists
		3: nil, // New port
	}
	s.updateAllPortValues(morePorts)

	// Verify all ports are present
	ports = s.getAllPortValues()
	assert.Contains(t, ports, uint(1))
	assert.Contains(t, ports, uint(2))
	assert.Contains(t, ports, uint(3))
	assert.Len(t, ports, 3)
}

func TestGetAllDeviceValuesThreadSafety(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Add some initial devices
	initialDevices := map[string]any{
		"mlx5_0": nil,
		"mlx5_1": nil,
	}
	s.updateAllDeviceValues(initialDevices)

	// Test concurrent access
	done := make(chan bool)

	// Reader goroutine
	go func() {
		for range 100 {
			devices := s.getAllDeviceValues()
			assert.GreaterOrEqual(t, len(devices), 2)
		}
		done <- true
	}()

	// Writer goroutine
	go func() {
		for i := range 100 {
			newDevices := map[string]any{
				fmt.Sprintf("mlx5_%d", i): nil,
			}
			s.updateAllDeviceValues(newDevices)
		}
		done <- true
	}()

	// Wait for both goroutines to complete
	<-done
	<-done

	// Verify final state
	devices := s.getAllDeviceValues()
	assert.GreaterOrEqual(t, len(devices), 2)
}

func TestGetAllPortValuesThreadSafety(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s, ok := store.(*ibPortsStore)
	require.True(t, ok)

	// Add some initial ports
	initialPorts := map[uint]any{
		1: nil,
		2: nil,
	}
	s.updateAllPortValues(initialPorts)

	// Test concurrent access
	done := make(chan bool)

	// Reader goroutine
	go func() {
		for range 100 {
			ports := s.getAllPortValues()
			assert.GreaterOrEqual(t, len(ports), 2)
		}
		done <- true
	}()

	// Writer goroutine
	go func() {
		for port := uint(10); port < 110; port++ {
			newPorts := map[uint]any{
				port: nil,
			}
			s.updateAllPortValues(newPorts)
		}
		done <- true
	}()

	// Wait for both goroutines to complete
	<-done
	<-done

	// Verify final state
	ports := s.getAllPortValues()
	assert.GreaterOrEqual(t, len(ports), 2)
}

func TestStoreWithZeroRetentionAndPurge(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	// Create stores normally and verify they have default values
	store1, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s1, ok := store1.(*ibPortsStore)
	require.True(t, ok)
	assert.Equal(t, defaultPurgeInterval, s1.purgeInterval, "First store should use default purge interval")

	// Create second store with the same context and verify it gets its own default values
	store2, err := New(ctx, dbRW, dbRO)
	require.NoError(t, err)

	s2, ok := store2.(*ibPortsStore)
	require.True(t, ok)
	assert.Equal(t, defaultPurgeInterval, s2.purgeInterval, "Second store should also use default purge interval")

	// Verify that both stores are independent instances
	assert.NotSame(t, s1, s2, "Stores should be different instances")

	// Verify that stores can be used concurrently without issues
	// Test basic operations on both stores
	eventTime := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	ibPorts := []types.IBPort{{Device: "mlx5_0", Port: 1, State: "active"}}

	err1 := s1.Insert(eventTime, ibPorts)
	err2 := s2.Insert(eventTime, ibPorts)

	// Both should succeed
	assert.NoError(t, err1, "Store1 insert should succeed")
	assert.NoError(t, err2, "Store2 insert should succeed")
}

func TestCreateHistoryTableIndexFailureRollsBack(t *testing.T) {
	const tableName = "test_history"
	for _, suffix := range []string{"timestamp", "device", "port", "event_type", "state"} {
		t.Run(suffix, func(t *testing.T) {
			ctx := context.Background()
			db, err := sql.Open("sqlite3", ":memory:")
			require.NoError(t, err)
			defer func() { assert.NoError(t, db.Close()) }()
			db.SetMaxOpenConns(1)

			conflict := "idx_" + tableName + "_" + suffix
			//nolint:gosec // conflict is built from fixed test identifiers.
			_, err = db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (value INTEGER)`, conflict))
			require.NoError(t, err)

			err = createHistoryTable(ctx, db, tableName)
			require.Error(t, err)
			require.ErrorContains(t, err, conflict)

			var count int
			err = db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, tableName).Scan(&count)
			require.NoError(t, err)
			assert.Zero(t, count, "history table must be rolled back")

			err = db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, conflict).Scan(&count)
			require.NoError(t, err)
			assert.Equal(t, 1, count, "conflicting table must remain")

			err = db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = ?`, tableName).Scan(&count)
			require.NoError(t, err)
			assert.Zero(t, count, "earlier indexes must also be rolled back")
		})
	}
}

func TestReadAllDeviceValuesNullDevice(t *testing.T) {
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	_, err := dbRW.ExecContext(ctx, `CREATE TABLE bad_devices (device TEXT)`)
	require.NoError(t, err)
	_, err = dbRW.ExecContext(ctx, `INSERT INTO bad_devices (device) VALUES (NULL)`)
	require.NoError(t, err)

	devices, err := readAllDeviceValues(ctx, dbRO, "bad_devices")
	require.ErrorContains(t, err, "converting NULL to string is unsupported")
	assert.Nil(t, devices)
}

type iterationErrorConnector struct {
	column string
	value  driver.Value
	err    error
}

func (c iterationErrorConnector) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c iterationErrorConnector) Driver() driver.Driver                        { return iterationErrorDriver{} }
func (c iterationErrorConnector) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (c iterationErrorConnector) Close() error { return nil }
func (c iterationErrorConnector) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected begin")
}
func (c iterationErrorConnector) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &iterationErrorRows{connector: c}, nil
}

type iterationErrorDriver struct{}

func (iterationErrorDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("unexpected open")
}

type iterationErrorRows struct {
	connector iterationErrorConnector
	returned  bool
}

func (r *iterationErrorRows) Columns() []string { return []string{r.connector.column} }
func (r *iterationErrorRows) Close() error      { return nil }
func (r *iterationErrorRows) Next(dest []driver.Value) error {
	if !r.returned {
		r.returned = true
		dest[0] = r.connector.value
		return nil
	}
	return r.connector.err
}

func TestReadAllDeviceValuesIterationError(t *testing.T) {
	sentinel := errors.New("device iteration failed")
	db := sql.OpenDB(iterationErrorConnector{column: "device", value: "mlx5_0", err: sentinel})
	defer func() { assert.NoError(t, db.Close()) }()

	devices, err := readAllDeviceValues(context.Background(), db, "history")
	require.ErrorIs(t, err, sentinel)
	assert.Nil(t, devices)
}

func TestReadAllPortValuesIterationError(t *testing.T) {
	sentinel := errors.New("port iteration failed")
	db := sql.OpenDB(iterationErrorConnector{column: "port", value: int64(1), err: sentinel})
	defer func() { assert.NoError(t, db.Close()) }()

	ports, err := readAllPortValues(context.Background(), db, "history")
	require.ErrorIs(t, err, sentinel)
	assert.Nil(t, ports)
}
