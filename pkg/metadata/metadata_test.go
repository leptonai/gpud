package metadata

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestCreateTableMetadata(t *testing.T) {
	t.Parallel()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	err := CreateTableMetadata(ctx, dbRW)
	require.NoError(t, err)

	// Verify table exists
	var name string
	err = dbRO.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", tableNameGPUdMetadata).Scan(&name)
	require.NoError(t, err)
	assert.Equal(t, tableNameGPUdMetadata, name)

	// Verify columns exist
	columns := []string{columnKey, columnValue}
	for _, col := range columns {
		var columnName string
		err = dbRO.QueryRow("SELECT name FROM pragma_table_info(?) WHERE name=?", tableNameGPUdMetadata, col).Scan(&columnName)
		require.NoError(t, err)
		assert.Equal(t, col, columnName)
	}

	// Test idempotency - calling create again should not fail
	err = CreateTableMetadata(ctx, dbRW)
	require.NoError(t, err)

	// Test error case with canceled context
	canceledCtx, cancelFunc := context.WithCancel(context.Background())
	cancelFunc() // Immediately cancel
	err = CreateTableMetadata(canceledCtx, dbRW)
	assert.Error(t, err)
}

func TestSetAndReadMetadata(t *testing.T) {
	t.Parallel()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// Create metadata table
	err := CreateTableMetadata(ctx, dbRW)
	require.NoError(t, err)

	// Test setting and reading metadata
	testKey := "test_key"
	testValue := "test_value"

	// Initial read should return empty string
	value, err := ReadMetadata(ctx, dbRO, testKey)
	require.NoError(t, err)
	assert.Empty(t, value)

	// Set metadata
	err = SetMetadata(ctx, dbRW, testKey, testValue)
	require.NoError(t, err)

	// Read metadata
	value, err = ReadMetadata(ctx, dbRO, testKey)
	require.NoError(t, err)
	assert.Equal(t, testValue, value)

	// Update metadata
	updatedValue := "updated_value"
	err = SetMetadata(ctx, dbRW, testKey, updatedValue)
	require.NoError(t, err)

	// Read updated metadata
	value, err = ReadMetadata(ctx, dbRO, testKey)
	require.NoError(t, err)
	assert.Equal(t, updatedValue, value)

	// Setting the same value again should not cause an error
	err = SetMetadata(ctx, dbRW, testKey, updatedValue)
	require.NoError(t, err)

	// Test with predefined metadata keys
	err = SetMetadata(ctx, dbRW, MetadataKeyMachineID, "machine-123")
	require.NoError(t, err)
	machineID, err := ReadMetadata(ctx, dbRO, MetadataKeyMachineID)
	require.NoError(t, err)
	assert.Equal(t, "machine-123", machineID)

	err = SetMetadata(ctx, dbRW, MetadataKeyToken, "token-abc")
	require.NoError(t, err)
	token, err := ReadMetadata(ctx, dbRO, MetadataKeyToken)
	require.NoError(t, err)
	assert.Equal(t, "token-abc", token)

	// Test error case in ReadMetadata during SetMetadata
	canceledCtx, cancelFunc := context.WithCancel(context.Background())
	cancelFunc() // Immediately cancel
	err = SetMetadata(canceledCtx, dbRW, "error-key", "error-value")
	assert.Error(t, err)

	// Test error case in insert operation
	err = SetMetadata(canceledCtx, dbRW, "new-key", "new-value")
	assert.Error(t, err)

	// Test error case in update operation
	err = SetMetadata(canceledCtx, dbRW, testKey, "another-value")
	assert.Error(t, err)

	// Test error case in ReadMetadata
	_, err = ReadMetadata(canceledCtx, dbRO, testKey)
	assert.Error(t, err)
}

func TestTakeMetadataConsumesValueOnce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "metadata.db")
	db, err := sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	peer, err := sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, peer.Close()) })
	ctx := t.Context()
	require.NoError(t, CreateTableMetadata(ctx, db))
	require.NoError(t, SetMetadata(ctx, db, "checkpoint", "saved"))
	require.NoError(t, SetMetadata(ctx, db, "other", "keep"))

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = TakeMetadata(canceled, db, "checkpoint")
	require.ErrorIs(t, err, context.Canceled)

	type result struct {
		value string
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, writer := range []*sql.DB{db, peer} {
		go func() {
			<-start
			value, err := TakeMetadata(ctx, writer, "checkpoint")
			results <- result{value, err}
		}()
	}
	close(start)
	var values []string
	for range 2 {
		r := <-results
		require.NoError(t, r.err)
		values = append(values, r.value)
	}
	require.ElementsMatch(t, []string{"saved", ""}, values)
	remaining, err := ReadMetadata(ctx, db, "other")
	require.NoError(t, err)
	require.Equal(t, "keep", remaining)

	_, err = db.ExecContext(ctx, "INSERT INTO gpud_metadata (key, value) VALUES (?, NULL)", "empty")
	require.NoError(t, err)
	value, err := TakeMetadata(ctx, db, "empty")
	require.NoError(t, err)
	require.Empty(t, value)
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM gpud_metadata WHERE key = ?", "empty").Scan(&count))
	require.Zero(t, count)
}

func TestSetAndReadMetadata_LastSentNodeLabels(t *testing.T) {
	t.Parallel()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	require.NoError(t, CreateTableMetadata(ctx, dbRW))

	initialLabels := `{"rack":"r42"}`
	require.NoError(t, SetMetadata(ctx, dbRW, MetadataKeyLastSentNodeLabels, initialLabels))

	value, err := ReadMetadata(ctx, dbRO, MetadataKeyLastSentNodeLabels)
	require.NoError(t, err)
	assert.Equal(t, initialLabels, value)

	updatedLabels := `{}`
	require.NoError(t, SetMetadata(ctx, dbRW, MetadataKeyLastSentNodeLabels, updatedLabels))

	value, err = ReadMetadata(ctx, dbRO, MetadataKeyLastSentNodeLabels)
	require.NoError(t, err)
	assert.Equal(t, updatedLabels, value)

	var rowCount int
	err = dbRO.QueryRow(
		"SELECT COUNT(*) FROM "+tableNameGPUdMetadata+" WHERE "+columnKey+" = ?",
		MetadataKeyLastSentNodeLabels,
	).Scan(&rowCount)
	require.NoError(t, err)
	assert.Equal(t, 1, rowCount)
}

func TestSetMetadata_EmptyValue(t *testing.T) {
	t.Parallel()
	for _, initial := range []string{"10.16.5.100", ""} {
		t.Run(initial, func(t *testing.T) {
			db, _, cleanup := sqlite.OpenTestDB(t)
			defer cleanup()
			ctx := context.Background()
			require.NoError(t, CreateTableMetadata(ctx, db))

			for _, value := range []string{initial, "", "10.16.5.101"} {
				require.NoError(t, SetMetadata(ctx, db, MetadataKeyPrivateIP, value))
				got, err := ReadMetadata(ctx, db, MetadataKeyPrivateIP)
				require.NoError(t, err)
				require.Equal(t, value, got)
				var count int
				require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM gpud_metadata WHERE key = ?", MetadataKeyPrivateIP).Scan(&count))
				require.Equal(t, 1, count)
			}

			var before, after int
			require.NoError(t, db.QueryRow("SELECT total_changes()").Scan(&before))
			require.NoError(t, SetMetadata(ctx, db, MetadataKeyPrivateIP, "10.16.5.101"))
			require.NoError(t, db.QueryRow("SELECT total_changes()").Scan(&after))
			require.Equal(t, before, after, "unchanged values must not update the row")
		})
	}
}

func TestSetMetadata_ConcurrentCreation(t *testing.T) {
	t.Parallel()
	db, _, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, CreateTableMetadata(ctx, db))

	const writers = 16
	start := make(chan struct{})
	errs := make(chan error, writers)
	for range writers {
		go func() {
			<-start
			errs <- SetMetadata(ctx, db, MetadataKeyPrivateIP, "10.16.5.101")
		}()
	}
	close(start)
	for range writers {
		assert.NoError(t, <-errs)
	}
	values, err := ReadAllMetadata(ctx, db)
	require.NoError(t, err)
	require.Equal(t, map[string]string{MetadataKeyPrivateIP: "10.16.5.101"}, values)
}

func TestReadAllMetadata_IncludesLastSentNodeLabels(t *testing.T) {
	t.Parallel()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	require.NoError(t, CreateTableMetadata(ctx, dbRW))
	require.NoError(t, SetMetadata(ctx, dbRW, MetadataKeyMachineID, "machine-123"))
	require.NoError(t, SetMetadata(ctx, dbRW, MetadataKeyToken, "token-abc"))
	require.NoError(t, SetMetadata(ctx, dbRW, MetadataKeyLastSentNodeLabels, `{"team":"ml"}`))

	metadata, err := ReadAllMetadata(ctx, dbRO)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		MetadataKeyMachineID:          "machine-123",
		MetadataKeyToken:              "token-abc",
		MetadataKeyLastSentNodeLabels: `{"team":"ml"}`,
	}, metadata)
}

func TestSetMetadataBatchRollsBack(t *testing.T) {
	db, reader, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	ctx := t.Context()
	require.NoError(t, CreateTableMetadata(ctx, db))
	original := map[string]string{MetadataKeyEndpoint: "old-endpoint", MetadataKeyToken: "old-token"}
	require.NoError(t, SetMetadataBatch(ctx, db, original))
	// Reject the second update regardless of map iteration order.
	_, err := db.Exec(`CREATE TRIGGER reject_second AFTER UPDATE ON gpud_metadata
		WHEN (SELECT COUNT(*) FROM gpud_metadata WHERE value LIKE 'new-%') = 2
		BEGIN SELECT RAISE(ABORT, 'second write rejected'); END`)
	require.NoError(t, err)
	err = SetMetadataBatch(ctx, db, map[string]string{MetadataKeyEndpoint: "new-endpoint", MetadataKeyToken: "new-token"})
	require.ErrorContains(t, err, "second write rejected")
	actual, err := ReadAllMetadata(ctx, reader)
	require.NoError(t, err)
	require.Equal(t, original, actual)
}

func TestMachineMetadataReplacement(t *testing.T) {
	ctx := t.Context()
	db, reader, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	require.NoError(t, CreateTableMetadata(ctx, db))
	old := map[string]string{MetadataKeyMachineID: "old", MetadataKeyToken: "old-token", MetadataKeyMachineProof: "old-proof"}
	next := map[string]string{MetadataKeyMachineID: "next", MetadataKeyToken: "next-token"}
	require.NoError(t, SetMetadataBatch(ctx, db, old))
	require.ErrorContains(t, SetMachineMetadata(ctx, db, "stale", next), "machine ID changed")
	_, err := db.Exec(`CREATE TRIGGER reject_token BEFORE INSERT ON gpud_metadata
		WHEN NEW.key = 'token' BEGIN SELECT RAISE(ABORT, 'token rejected'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, SetMachineMetadata(ctx, db, "old", next), "token rejected")
	actual, err := ReadAllMetadata(ctx, reader)
	require.NoError(t, err)
	require.Equal(t, old, actual)
}

func TestInitialMachineAssignmentKeepsWorkspaceSettings(t *testing.T) {
	ctx := t.Context()
	db, reader, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	require.NoError(t, CreateTableMetadata(ctx, db))
	require.NoError(t, SetMetadataBatch(ctx, db, map[string]string{
		MetadataKeyEndpoint: "example.org", MetadataKeyToken: "workspace-token",
		MetadataKeyMachineProof: "orphan", MetadataKeyLastSentNodeLabels: "{}",
		MetadataKeyLoginID: "old", MetadataKeyControlPlaneLoginSuccess: "123",
	}))
	require.NoError(t, SetMachineMetadata(ctx, db, "", map[string]string{MetadataKeyMachineID: "first"}))
	got, err := ReadAllMetadata(ctx, reader)
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		MetadataKeyMachineID: "first", MetadataKeyEndpoint: "example.org", MetadataKeyToken: "workspace-token",
	}, got)
}

func TestConcurrentSessionTokenRotations(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sqlite.Open(path)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	peer, err := sqlite.Open(path)
	require.NoError(t, err)
	defer func() { _ = peer.Close() }()
	require.NoError(t, CreateTableMetadata(ctx, db))
	login := SessionCredentials{MachineID: "node", Endpoint: "login.example", Token: "initial", MachineProof: "proof", LoginID: "login", LoginSuccess: "123"}
	require.NoError(t, login.Store(ctx, db))

	type result struct {
		token string
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for token, writer := range map[string]*sql.DB{"first": db, "second": peer} {
		go func() {
			<-start
			results <- result{token, login.RotateToken(ctx, writer, token)}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	require.NoError(t, first.err)
	require.ErrorContains(t, second.err, "credentials changed")
	stored, err := ReadSessionCredentials(ctx, db)
	require.NoError(t, err)
	require.True(t, login.SameLogin(stored))
	want := login
	want.Token = first.token
	require.Equal(t, want, stored)
}

func TestLegacySessionTokenRotationRollback(t *testing.T) {
	ctx := t.Context()
	db, reader, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	legacy := SessionCredentials{MachineID: "node", Endpoint: "login.example", Token: "original"}
	require.Error(t, legacy.RotateToken(ctx, db, "replacement"))
	require.NoError(t, CreateTableMetadata(ctx, db))
	require.NoError(t, SetMetadataBatch(ctx, db, map[string]string{
		MetadataKeyMachineID: legacy.MachineID, MetadataKeyEndpoint: legacy.Endpoint, MetadataKeyToken: legacy.Token,
	}))
	stored, err := ReadSessionCredentials(ctx, reader)
	require.NoError(t, err)
	require.Equal(t, legacy, stored)
	require.True(t, stored.Complete())
	require.False(t, stored.SameLogin(legacy))

	_, err = db.Exec(`CREATE TRIGGER reject_rotation BEFORE UPDATE ON gpud_metadata
		WHEN NEW.key = 'token' BEGIN SELECT RAISE(ABORT, 'rotation rejected'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, legacy.RotateToken(ctx, db, "replacement"), "rotation rejected")
	stored, err = ReadSessionCredentials(ctx, reader)
	require.NoError(t, err)
	require.Equal(t, legacy, stored)

	_, err = db.Exec("DROP TRIGGER reject_rotation")
	require.NoError(t, err)
	require.NoError(t, legacy.RotateToken(ctx, db, "replacement"))
	stored, err = ReadSessionCredentials(ctx, reader)
	require.NoError(t, err)
	legacy.Token = "replacement"
	require.Equal(t, legacy, stored)
}

func TestMetadataTransactionsFailOnClosedDatabase(t *testing.T) {
	db, _, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	ctx := t.Context()
	require.NoError(t, db.Close())

	require.Error(t, SetMetadataBatch(ctx, db, map[string]string{MetadataKeyToken: "token"}))
	credentials := SessionCredentials{MachineID: "node", Endpoint: "example.org", Token: "token"}
	require.Error(t, credentials.RotateToken(ctx, db, "replacement"))
}

func TestMachineMetadataDeleteFailures(t *testing.T) {
	for _, tc := range []struct {
		name       string
		previousID string
		original   map[string]string
		wantError  string
	}{
		{
			name: "first assignment", original: map[string]string{MetadataKeyMachineProof: "orphan", MetadataKeyToken: "workspace-token"},
			wantError: "failed to clear unassigned machine metadata",
		},
		{
			name: "replacement", previousID: "old", original: map[string]string{MetadataKeyMachineID: "old", MetadataKeyToken: "old-token"},
			wantError: "failed to clear previous login metadata",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, reader, cleanup := sqlite.OpenTestDB(t)
			defer cleanup()
			ctx := t.Context()
			require.NoError(t, CreateTableMetadata(ctx, db))
			require.NoError(t, SetMetadataBatch(ctx, db, tc.original))
			_, err := db.ExecContext(ctx, `CREATE TRIGGER reject_delete BEFORE DELETE ON gpud_metadata
				BEGIN SELECT RAISE(ABORT, 'delete rejected'); END`)
			require.NoError(t, err)

			err = SetMachineMetadata(ctx, db, tc.previousID, map[string]string{
				MetadataKeyMachineID: "next", MetadataKeyToken: "next-token",
			})
			require.ErrorContains(t, err, tc.wantError)
			require.ErrorContains(t, err, "delete rejected")
			actual, err := ReadAllMetadata(ctx, reader)
			require.NoError(t, err)
			require.Equal(t, tc.original, actual)
		})
	}
}
