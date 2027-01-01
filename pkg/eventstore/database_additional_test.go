// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package eventstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestBucketWithDisablePurge(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(dbRW, dbRO, 30*time.Second)
	require.NoError(t, err)

	bucket, err := store.Bucket("test_bucket_disable_purge", WithDisablePurge())
	require.NoError(t, err)
	defer bucket.Close()

	internal, ok := bucket.(*table)
	require.True(t, ok)
	assert.Equal(t, time.Duration(0), internal.retention)
	assert.Equal(t, time.Duration(0), internal.purgeInterval)

	osBucket, err := store.Bucket("os")
	require.NoError(t, err)
	defer osBucket.Close()
	assert.Equal(t, 30*time.Second, osBucket.(*table).retention)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ev := Event{
		Time:    time.Now().UTC(),
		Name:    "test",
		Type:    string(apiv1.EventTypeInfo),
		Message: "disable purge bucket still writable",
	}
	require.NoError(t, bucket.Insert(ctx, ev))

	events, err := bucket.Get(ctx, time.Now().UTC().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, ev.Name, events[0].Name)
	assert.Equal(t, ev.Type, events[0].Type)
	assert.Equal(t, ev.Message, events[0].Message)
}

func TestCreateTableWithClosedDB(t *testing.T) {
	dbRW, _, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	require.NoError(t, dbRW.Close())

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := createTable(ctx, dbRW, "test_table_closed_db")
	require.Error(t, err)
}

func TestCreateTableInvalidIdentifierRollback(t *testing.T) {
	dbRW, _, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx := context.Background()
	err := createTable(ctx, dbRW, "invalid;table;name")
	require.Error(t, err)

	err = createTable(ctx, dbRW, "recovery_table")
	require.NoError(t, err)

	var tableCount int
	err = dbRW.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", "recovery_table").Scan(&tableCount)
	require.NoError(t, err)
	assert.Equal(t, 1, tableCount)
}

func TestGetInvalidTimestamp(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(dbRW, dbRO, 0)
	require.NoError(t, err)
	bucket, err := store.Bucket("invalid_timestamp")
	require.NoError(t, err)
	defer bucket.Close()

	ctx := context.Background()
	_, err = dbRW.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO %s (timestamp, name, type) VALUES (?, ?, ?)", bucket.Name()),
		"invalid-timestamp", "test", "Info")
	require.NoError(t, err)

	events, err := bucket.Get(ctx, time.Unix(0, 0))
	assert.Nil(t, events)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "converting driver.Value")
		assert.Contains(t, err.Error(), "invalid-timestamp")
	}
}

func TestPurgeCanceledContextPreservesEvent(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := New(dbRW, dbRO, 0)
	require.NoError(t, err)
	bucket, err := store.Bucket("canceled_purge")
	require.NoError(t, err)
	defer bucket.Close()

	ctx := context.Background()
	ev := Event{
		Time: time.Unix(1700000000, 0).UTC(),
		Name: "test",
		Type: string(apiv1.EventTypeInfo),
	}
	require.NoError(t, bucket.Insert(ctx, ev))

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	deleted, err := bucket.Purge(canceledCtx, ev.Time.Add(time.Second).Unix())
	assert.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, deleted)

	found, err := bucket.Find(ctx, ev)
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, ev.Name, found.Name)
	assert.Equal(t, ev.Type, found.Type)
	assert.True(t, ev.Time.Equal(found.Time))
}

func TestBucketIncompatibleTableIndexRollback(t *testing.T) {
	tests := []struct {
		name          string
		columns       string
		missingColumn string
	}{
		{name: "missing timestamp", columns: "other TEXT", missingColumn: "timestamp"},
		{name: "missing name", columns: "timestamp INTEGER", missingColumn: "name"},
		{name: "missing type", columns: "timestamp INTEGER, name TEXT", missingColumn: "type"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
			defer cleanup()

			const bucketName = "incompatible_schema"
			tableName := defaultTableName(bucketName, schemaVersion)
			_, err := dbRW.Exec(fmt.Sprintf("CREATE TABLE %s (%s)", tableName, tt.columns))
			require.NoError(t, err)

			store, err := New(dbRW, dbRO, 0)
			require.NoError(t, err)
			bucket, err := store.Bucket(bucketName)
			require.ErrorContains(t, err, "no such column: "+tt.missingColumn)
			assert.Nil(t, bucket)

			var tableCount, indexCount int
			err = dbRW.QueryRow("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", tableName).Scan(&tableCount)
			require.NoError(t, err)
			assert.Equal(t, 1, tableCount)
			err = dbRW.QueryRow("SELECT count(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = ?", tableName).Scan(&indexCount)
			require.NoError(t, err)
			assert.Equal(t, 0, indexCount)
		})
	}
}
