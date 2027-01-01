// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//nolint:forcetypeassert // tests intentionally inspect the concrete component implementation.
package os

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/pstore"
	"github.com/leptonai/gpud/pkg/sqlite"
)

type pstoreImportFake struct {
	failAt string
	err    error
	ctx    context.Context
	calls  []string
}

func (f *pstoreImportFake) Scan(ctx context.Context, _ func(string) (string, string)) error {
	f.ctx = ctx
	f.calls = append(f.calls, "scan")
	if f.failAt == "scan" {
		return f.err
	}
	return nil
}

func (f *pstoreImportFake) Get(_ context.Context, _ time.Time) ([]pstore.History, error) {
	f.calls = append(f.calls, "get")
	if f.failAt == "get" {
		return nil, f.err
	}
	return []pstore.History{{Timestamp: 1700000000, EventName: "kernel_panic", Message: "panic"}}, nil
}

type pstoreImportBucket struct {
	mockBucket
	store  *pstoreImportFake
	events []eventstore.Event
}

func (b *pstoreImportBucket) Find(_ context.Context, ev eventstore.Event) (*eventstore.Event, error) {
	b.store.calls = append(b.store.calls, "find")
	b.events = append(b.events, ev)
	if b.store.failAt == "find" {
		return nil, b.store.err
	}
	return nil, nil
}

func (b *pstoreImportBucket) Insert(_ context.Context, ev eventstore.Event) error {
	b.store.calls = append(b.store.calls, "insert")
	b.events = append(b.events, ev)
	if b.store.failAt == "insert" {
		return b.store.err
	}
	return nil
}

func TestNewComponent_PstoreImportErrors(t *testing.T) {
	tests := []struct {
		name      string
		wantCalls []string
	}{
		{name: "scan", wantCalls: []string{"scan"}},
		{name: "get", wantCalls: []string{"scan", "get"}},
		{name: "find", wantCalls: []string{"scan", "get", "find"}},
		{name: "insert", wantCalls: []string{"scan", "get", "find", "insert"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockey.PatchConvey("propagate pstore import failure", t, func() {
				wantErr := errors.New("pstore import failed")
				store := &pstoreImportFake{failAt: tt.name, err: wantErr}
				bucket := &pstoreImportBucket{store: store}
				mockey.Mock(kmsg.NewSyncer).To(func(context.Context, kmsg.MatchFunc, eventstore.Bucket, ...kmsg.OpOption) (*kmsg.Syncer, error) {
					return nil, nil
				}).Build()
				mockey.Mock(pstore.New).To(func(string, *sql.DB, *sql.DB, string, time.Duration) (pstore.Store, error) {
					return store, nil
				}).Build()

				comp, err := newComponent(&components.GPUdInstance{
					RootCtx:    context.Background(),
					EventStore: &mockEventStore{bucket: bucket},
				}, t.TempDir())

				assert.Nil(t, comp)
				assert.ErrorIs(t, err, wantErr)
				require.NotNil(t, store.ctx)
				assert.ErrorIs(t, store.ctx.Err(), context.Canceled)
				assert.Equal(t, tt.wantCalls, store.calls)
				wantEvent := eventstore.Event{
					Component: Name,
					Time:      time.Unix(1700000000, 0),
					Name:      "kernel_panic",
					Type:      string(apiv1.EventTypeWarning),
					Message:   "panic",
				}
				switch tt.name {
				case "find":
					assert.Equal(t, []eventstore.Event{wantEvent}, bucket.events)
				case "insert":
					assert.Equal(t, []eventstore.Event{wantEvent, wantEvent}, bucket.events)
				default:
					assert.Empty(t, bucket.events)
				}
			})
		})
	}
}

func TestNewComponent_KmsgSyncerInitializationError(t *testing.T) {
	mockey.PatchConvey("kmsg initialization error cancels the component context", t, func() {
		wantErr := errors.New("kmsg initialization failed")
		bucket := &mockBucket{}
		var capturedCtx context.Context
		var capturedBucket eventstore.Bucket
		mockey.Mock(os.Geteuid).Return(0).Build()
		mockey.Mock(kmsg.NewSyncer).To(func(ctx context.Context, _ kmsg.MatchFunc, gotBucket eventstore.Bucket, _ ...kmsg.OpOption) (*kmsg.Syncer, error) {
			capturedCtx = ctx
			capturedBucket = gotBucket
			return nil, wantErr
		}).Build()

		comp, err := newComponent(&components.GPUdInstance{
			RootCtx:    context.Background(),
			EventStore: &mockEventStore{bucket: bucket},
		}, t.TempDir())

		assert.Nil(t, comp)
		assert.ErrorIs(t, err, wantErr)
		require.NotNil(t, capturedCtx, "kmsg.NewSyncer must be called")
		assert.Same(t, bucket, capturedBucket)
		assert.ErrorIs(t, capturedCtx.Err(), context.Canceled)
	})
}

func TestNewComponent_PstoreInitializationClosedDB(t *testing.T) {
	mockey.PatchConvey("pstore initialization propagates a closed database error", t, func() {
		mockey.Mock(kmsg.NewSyncer).To(func(context.Context, kmsg.MatchFunc, eventstore.Bucket, ...kmsg.OpOption) (*kmsg.Syncer, error) {
			return nil, nil
		}).Build()

		dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
		defer cleanup()
		require.NoError(t, dbRW.Close())

		comp, err := newComponent(&components.GPUdInstance{
			RootCtx:    context.Background(),
			DBRW:       dbRW,
			DBRO:       dbRO,
			EventStore: &mockEventStore{bucket: &mockBucket{}},
		}, t.TempDir())
		assert.Nil(t, comp)
		require.Error(t, err)
		assert.ErrorContains(t, err, "sql: database is closed")
	})
}

func TestNewComponent_PstoreInitialization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Create a temporary directory for the test database
	tmpDir, err := os.MkdirTemp("", "gpud_pstore_test_*")
	require.NoError(t, err)
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	dbPath := filepath.Join(tmpDir, "test.db")

	// Initialize the database
	db, err := sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, db.Close())
	}()

	// Initialize event store
	eventStore, err := eventstore.New(db, db, 24*time.Hour)
	require.NoError(t, err)

	// Create a test pstore directory with the testdata
	testPstoreDir := filepath.Join(tmpDir, "pstore")
	err = os.MkdirAll(testPstoreDir, 0o750)
	require.NoError(t, err)

	// Copy testdata to the test pstore directory
	testdataDir := "../../pkg/pstore/testdata"
	err = copyTestdata(testdataDir, testPstoreDir)
	require.NoError(t, err)

	// Also copy files from subdirectory to root since pstore only scans root level files
	subDirPath := filepath.Join(testdataDir, "7530486857247")
	subDirEntries, err := os.ReadDir(subDirPath)
	if err == nil {
		for _, entry := range subDirEntries {
			if !entry.IsDir() {
				srcFile := filepath.Join(subDirPath, entry.Name())
				dstFile := filepath.Join(testPstoreDir, entry.Name())
				//nolint:gosec // srcFile is produced from controlled testdata paths.
				content, err := os.ReadFile(srcFile)
				if err == nil {
					require.NoError(t, os.WriteFile(dstFile, content, 0o600))
				}
			}
		}
	}

	// Mock gpudInstance with event store
	gpudInstance := &components.GPUdInstance{
		RootCtx:    ctx,
		DBRW:       db,
		DBRO:       db,
		EventStore: eventStore,
	}

	// Create the component using newComponent with pstore directory
	comp, err := newComponent(gpudInstance, testPstoreDir)
	require.NoError(t, err)
	require.NotNil(t, comp)

	// Cast to the internal component struct to access pstoreStore
	internalComp := comp.(*component)
	assert.NotNil(t, internalComp.pstoreStore)

	// Test that events were scanned and retrieved
	events, err := internalComp.pstoreStore.Get(ctx, time.Now().Add(-3*24*time.Hour))
	require.NoError(t, err)

	// Should have found events from testdata
	assert.Greater(t, len(events), 0, "Expected to find pstore events from testdata")

	// Verify event conversion and persistence to event store
	// Get events from the event store
	bucket, err := eventStore.Bucket("os")
	require.NoError(t, err)
	defer bucket.Close()

	since := time.Now().Add(-24 * time.Hour)
	storeEvents, err := bucket.Get(ctx, since)
	require.NoError(t, err)

	// Should have persisted events to the event store
	assert.Greater(t, len(storeEvents), 0, "Expected events to be persisted to event store")

	// Verify event structure
	for _, storeEvent := range storeEvents {
		// Note: Component field might be empty when retrieved from bucket since it's implicit
		assert.Equal(t, string(apiv1.EventTypeWarning), storeEvent.Type)
		assert.Equal(t, "kernel_panic", storeEvent.Name)
		assert.Contains(t, storeEvent.Message, "Kernel panic detected")
		assert.False(t, storeEvent.Time.IsZero())
	}
}

func TestNewComponent_PstoreDisabled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Create a temporary directory for the test database
	tmpDir, err := os.MkdirTemp("", "gpud_pstore_test_*")
	require.NoError(t, err)
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	dbPath := filepath.Join(tmpDir, "test.db")

	// Initialize the database
	db, err := sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	// Mock gpudInstance without EventStore to disable pstore (pstore is only initialized when EventStore != nil)
	gpudInstance := &components.GPUdInstance{
		RootCtx:    ctx,
		DBRW:       db,
		DBRO:       db,
		EventStore: nil, // This disables pstore initialization
	}

	// Create the component
	comp, err := newComponent(gpudInstance, "/some/pstore/dir")
	require.NoError(t, err)
	require.NotNil(t, comp)

	// Cast to the internal component struct to check pstoreStore
	internalComp := comp.(*component)
	// pstore should be nil when EventStore is nil
	assert.Nil(t, internalComp.pstoreStore)
}

func TestNewComponent_PstoreDirectoryDoesNotExist(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Create a temporary directory for the test database
	tmpDir, err := os.MkdirTemp("", "gpud_pstore_test_*")
	require.NoError(t, err)
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	dbPath := filepath.Join(tmpDir, "test.db")

	// Initialize the database
	db, err := sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	// Initialize event store
	eventStore, err := eventstore.New(db, db, 24*time.Hour)
	require.NoError(t, err)

	// Mock gpudInstance with event store
	gpudInstance := &components.GPUdInstance{
		RootCtx:    ctx,
		DBRW:       db,
		DBRO:       db,
		EventStore: eventStore,
	}

	// Create the component with non-existent pstore directory
	nonExistentDir := filepath.Join(tmpDir, "nonexistent_pstore")
	comp, err := newComponent(gpudInstance, nonExistentDir)

	// Should NOT return error - component should handle non-existent pstore directory gracefully
	require.NoError(t, err)
	require.NotNil(t, comp)

	// Cast to the internal component struct to check pstoreStore
	internalComp := comp.(*component)
	// pstore should be nil when directory doesn't exist
	assert.Nil(t, internalComp.pstoreStore)
}

func TestNewComponent_PstoreIsFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Create a temporary directory for the test database
	tmpDir, err := os.MkdirTemp("", "gpud_pstore_test_*")
	require.NoError(t, err)
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	dbPath := filepath.Join(tmpDir, "test.db")

	// Initialize the database
	db, err := sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	// Initialize event store
	eventStore, err := eventstore.New(db, db, 24*time.Hour)
	require.NoError(t, err)

	// Mock gpudInstance with event store
	gpudInstance := &components.GPUdInstance{
		RootCtx:    ctx,
		DBRW:       db,
		DBRO:       db,
		EventStore: eventStore,
	}

	// Create a file instead of directory
	pstoreFile := filepath.Join(tmpDir, "pstore_as_file")
	err = os.WriteFile(pstoreFile, []byte("not a directory"), 0o600)
	require.NoError(t, err)

	// Create the component with pstore path pointing to a file
	comp, err := newComponent(gpudInstance, pstoreFile)

	// Should NOT return error - component should handle this case gracefully
	require.NoError(t, err)
	require.NotNil(t, comp)

	// Cast to the internal component struct to check pstoreStore
	internalComp := comp.(*component)
	// pstore should be nil when path is a file instead of directory
	assert.Nil(t, internalComp.pstoreStore)
}

func TestNewComponent_PstoreEventConversionAndInsertion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Create a temporary directory for the test database
	tmpDir, err := os.MkdirTemp("", "gpud_pstore_test_*")
	require.NoError(t, err)
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	dbPath := filepath.Join(tmpDir, "test.db")

	// Initialize the database
	db, err := sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	// Initialize event store
	eventStore, err := eventstore.New(db, db, 24*time.Hour)
	require.NoError(t, err)

	// Create a test pstore directory with the testdata
	testPstoreDir := filepath.Join(tmpDir, "pstore")
	err = os.MkdirAll(testPstoreDir, 0o750)
	require.NoError(t, err)

	// Copy testdata to the test pstore directory
	testdataDir := "../../pkg/pstore/testdata"
	err = copyTestdata(testdataDir, testPstoreDir)
	require.NoError(t, err)

	// Also copy files from subdirectory to root since pstore only scans root level files
	subDirPath := filepath.Join(testdataDir, "7530486857247")
	subDirEntries, err := os.ReadDir(subDirPath)
	if err == nil {
		for _, entry := range subDirEntries {
			if !entry.IsDir() {
				srcFile := filepath.Join(subDirPath, entry.Name())
				dstFile := filepath.Join(testPstoreDir, entry.Name())
				//nolint:gosec // srcFile is produced from controlled testdata paths.
				content, err := os.ReadFile(srcFile)
				if err == nil {
					require.NoError(t, os.WriteFile(dstFile, content, 0o600))
				}
			}
		}
	}

	// Mock gpudInstance with event store
	gpudInstance := &components.GPUdInstance{
		RootCtx:    ctx,
		DBRW:       db,
		DBRO:       db,
		EventStore: eventStore,
	}

	// Create the component using newComponent with pstore directory
	comp, err := newComponent(gpudInstance, testPstoreDir)
	require.NoError(t, err)
	require.NotNil(t, comp)

	// Cast to the internal component struct to access pstoreStore
	internalComp := comp.(*component)
	assert.NotNil(t, internalComp.pstoreStore)

	// Test that events were scanned and retrieved
	events, err := internalComp.pstoreStore.Get(ctx, time.Now().Add(-3*24*time.Hour))
	require.NoError(t, err)
	assert.Greater(t, len(events), 0, "Expected to find pstore events from testdata")

	// Verify event conversion - each pstore event should be converted correctly
	for _, pstoreEvent := range events {
		// Verify the converted event structure would match expected format
		assert.Equal(t, "kernel_panic", pstoreEvent.EventName)
		assert.Contains(t, pstoreEvent.Message, "Kernel panic detected")
		assert.NotZero(t, pstoreEvent.Timestamp)
	}

	// Get events from the event store to verify insertion
	bucket, err := eventStore.Bucket("os")
	require.NoError(t, err)
	defer bucket.Close()

	since := time.Now().Add(-24 * time.Hour)
	storeEvents, err := bucket.Get(ctx, since)
	require.NoError(t, err)

	// Verify correct event properties after insertion
	assert.Greater(t, len(storeEvents), 0, "Expected events to be persisted to event store")
	for _, storeEvent := range storeEvents {
		assert.Equal(t, string(apiv1.EventTypeWarning), storeEvent.Type)
		assert.Equal(t, "kernel_panic", storeEvent.Name)
		assert.Contains(t, storeEvent.Message, "Kernel panic detected")
		assert.False(t, storeEvent.Time.IsZero())
	}
}

func TestNewComponent_PstoreEventDuplication(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Create a temporary directory for the test database
	tmpDir, err := os.MkdirTemp("", "gpud_pstore_test_*")
	require.NoError(t, err)
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	dbPath := filepath.Join(tmpDir, "test.db")

	// Initialize the database
	db, err := sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	// Initialize event store
	eventStore, err := eventstore.New(db, db, 24*time.Hour)
	require.NoError(t, err)

	// Create a test pstore directory with the testdata
	testPstoreDir := filepath.Join(tmpDir, "pstore")
	err = os.MkdirAll(testPstoreDir, 0o750)
	require.NoError(t, err)

	// Copy testdata to the test pstore directory
	testdataDir := "../../pkg/pstore/testdata"
	err = copyTestdata(testdataDir, testPstoreDir)
	require.NoError(t, err)

	// Also copy files from subdirectory to root since pstore only scans root level files
	subDirPath := filepath.Join(testdataDir, "7530486857247")
	subDirEntries, err := os.ReadDir(subDirPath)
	if err == nil {
		for _, entry := range subDirEntries {
			if !entry.IsDir() {
				srcFile := filepath.Join(subDirPath, entry.Name())
				dstFile := filepath.Join(testPstoreDir, entry.Name())
				//nolint:gosec // srcFile is produced from controlled testdata paths.
				content, err := os.ReadFile(srcFile)
				if err == nil {
					require.NoError(t, os.WriteFile(dstFile, content, 0o600))
				}
			}
		}
	}

	// Mock gpudInstance with event store
	gpudInstance := &components.GPUdInstance{
		RootCtx:    ctx,
		DBRW:       db,
		DBRO:       db,
		EventStore: eventStore,
	}

	// Create the first component instance
	comp1, err := newComponent(gpudInstance, testPstoreDir)
	require.NoError(t, err)
	require.NotNil(t, comp1)

	// Get initial event count
	bucket, err := eventStore.Bucket("os")
	require.NoError(t, err)
	defer bucket.Close()

	since := time.Now().Add(-24 * time.Hour)
	storeEvents1, err := bucket.Get(ctx, since)
	require.NoError(t, err)
	initialEventCount := len(storeEvents1)

	// Create a second component instance with the same pstore directory
	// This simulates restarting the component
	comp2, err := newComponent(gpudInstance, testPstoreDir)
	require.NoError(t, err)
	require.NotNil(t, comp2)

	// Get event count after second initialization
	storeEvents2, err := bucket.Get(ctx, since)
	require.NoError(t, err)
	afterEventCount := len(storeEvents2)

	// Events should not be duplicated - the Find check should prevent re-insertion
	assert.Equal(t, initialEventCount, afterEventCount, "Events should not be duplicated on re-initialization")
}

// copyTestdata recursively copies files from source to destination
func copyTestdata(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())

		if entry.IsDir() {
			if err := os.MkdirAll(dstPath, 0o750); err != nil {
				return err
			}
			if err := copyTestdata(srcPath, dstPath); err != nil {
				return err
			}
		} else {
			//nolint:gosec // srcPath is derived from controlled testdata roots.
			srcFile, err := os.ReadFile(srcPath)
			if err != nil {
				return err
			}
			if err := os.WriteFile(dstPath, srcFile, 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}
