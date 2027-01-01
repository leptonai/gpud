// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package host

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/sqlite"
)

type countingEventStore struct {
	eventstore.Store
	mu           sync.Mutex
	bucketCalls  int
	disableCalls int
}

func (c *countingEventStore) Bucket(name string, opts ...eventstore.OpOption) (eventstore.Bucket, error) {
	op := &eventstore.Op{}
	for _, opt := range opts {
		opt(op)
	}

	c.mu.Lock()
	c.bucketCalls++
	field := reflect.ValueOf(op).Elem().FieldByName("disablePurge")
	if field.IsValid() && field.Kind() == reflect.Bool && field.Bool() {
		c.disableCalls++
	}
	c.mu.Unlock()
	return c.Store.Bucket(name, opts...)
}

func (c *countingEventStore) bucketCallCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bucketCalls
}

func (c *countingEventStore) disableCallCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.disableCalls
}

func newTestRebootStore(es eventstore.Store) *rebootEventStore {
	return &rebootEventStore{
		getBootID:  func() string { return "" },
		retention:  eventstore.DefaultRetention,
		eventStore: es,
	}
}

func wrapBootTimeProvider(provider func() time.Time) func() time.Time {
	return func() time.Time {
		if provider == nil {
			return time.Time{}
		}
		return provider()
	}
}

type failingRebootStore struct {
	eventstore.Store
	bucket      *failingRebootBucket
	err         error
	bucketCalls int
	bucketName  string
}

func (s *failingRebootStore) Bucket(name string, _ ...eventstore.OpOption) (eventstore.Bucket, error) {
	s.bucketCalls++
	s.bucketName = name
	if s.err != nil {
		return nil, s.err
	}
	return s.bucket, nil
}

type failingRebootBucket struct {
	eventstore.Bucket
	getErr      error
	insertErr   error
	getCalls    int
	insertCalls int
}

func (b *failingRebootBucket) Get(context.Context, time.Time) (eventstore.Events, error) {
	b.getCalls++
	return nil, b.getErr
}

func (b *failingRebootBucket) Insert(context.Context, eventstore.Event) error {
	b.insertCalls++
	return b.insertErr
}

func TestRebootEventStoreErrors(t *testing.T) {
	sentinel := errors.New("event store failure")
	tests := []struct {
		name        string
		read        bool
		failure     string
		getCalls    int
		insertCalls int
	}{
		{name: "record bucket failure", failure: "bucket"},
		{name: "read bucket failure", read: true, failure: "bucket"},
		{name: "record history lookup failure", failure: "get", getCalls: 1},
		{name: "record insert failure", failure: "insert", getCalls: 1, insertCalls: 1},
		{name: "read get failure", read: true, failure: "get", getCalls: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bucket := &failingRebootBucket{}
			store := &failingRebootStore{bucket: bucket}
			switch tt.failure {
			case "bucket":
				store.err = sentinel
			case "insert":
				bucket.insertErr = sentinel
			case "get":
				bucket.getErr = sentinel
			}
			rebootStore := newTestRebootStore(store)
			ctx := context.Background()
			now := time.Now().UTC()
			if tt.read {
				events, err := getEvents(ctx, rebootStore, time.Time{})
				require.ErrorIs(t, err, sentinel)
				assert.Nil(t, events)
			} else {
				err := recordEvent(ctx, rebootStore, now, func() time.Time { return now })
				require.ErrorIs(t, err, sentinel)
			}
			assert.Equal(t, 1, store.bucketCalls)
			assert.Equal(t, EventBucketName, store.bucketName)
			assert.Equal(t, tt.getCalls, bucket.getCalls)
			assert.Equal(t, tt.insertCalls, bucket.insertCalls)
		})
	}
}

func TestRecordEventOlderThanLatest(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)
	rebootStore := newTestRebootStore(store)
	defer func() { assert.NoError(t, rebootStore.Close()) }()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	olderBootTime := now.Add(-5 * time.Minute)
	laterBootTime := now.Add(-2 * time.Minute)
	laterEvent := eventstore.Event{
		Time:    laterBootTime,
		Name:    EventNameReboot,
		Type:    string(apiv1.EventTypeWarning),
		Message: fmt.Sprintf("system reboot detected %v", laterBootTime),
	}

	bucket, err := store.Bucket(EventBucketName)
	require.NoError(t, err)
	err = bucket.Insert(ctx, laterEvent)
	bucket.Close()
	require.NoError(t, err)

	err = recordEvent(ctx, rebootStore, now, func() time.Time { return olderBootTime })
	require.NoError(t, err)

	bucket, err = store.Bucket(EventBucketName)
	require.NoError(t, err)
	defer bucket.Close()
	events, err := bucket.Get(ctx, time.Time{})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.True(t, laterEvent.Time.Equal(events[0].Time))
	assert.Equal(t, laterEvent.Name, events[0].Name)
	assert.Equal(t, laterEvent.Type, events[0].Type)
	assert.Equal(t, laterEvent.Message, events[0].Message)
}

func TestRebootEventStoreBucketCaching(t *testing.T) {
	t.Parallel()

	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	baseStore, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	counting := &countingEventStore{Store: baseStore}
	rs := newTestRebootStore(counting)
	t.Cleanup(func() {
		_ = rs.Close()
	})

	ctx := context.Background()
	now := time.Now().UTC()

	require.NoError(t, recordEvent(ctx, rs, now, func() time.Time {
		return now
	}))

	require.NoError(t, recordEvent(ctx, rs, now.Add(time.Second), func() time.Time {
		return now.Add(time.Second)
	}))

	assert.Equal(t, 1, counting.bucketCallCount(), "Bucket should be called once for write path")

	events, err := getEvents(ctx, rs, time.Time{})
	require.NoError(t, err)
	assert.NotEmpty(t, events)

	assert.Equal(t, 1, counting.bucketCallCount(), "Read path should reuse cached bucket from write path")

	events, err = getEvents(ctx, rs, time.Time{})
	require.NoError(t, err)
	assert.NotEmpty(t, events)

	assert.Equal(t, 1, counting.bucketCallCount(), "Subsequent reads should reuse cached bucket")
	assert.Equal(t, 0, counting.disableCallCount(), "No disable purge bucket should be created")
}

func TestRebootEventStoreBucketCachingReadFirst(t *testing.T) {
	t.Parallel()

	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	baseStore, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	counting := &countingEventStore{Store: baseStore}
	rs := newTestRebootStore(counting)
	t.Cleanup(func() { _ = rs.Close() })

	ctx := context.Background()

	events, err := getEvents(ctx, rs, time.Time{})
	require.NoError(t, err)
	assert.Empty(t, events)
	assert.Equal(t, 1, counting.bucketCallCount(), "First read should create bucket")
	assert.Equal(t, 0, counting.disableCallCount(), "No disable purge bucket should be created")

	now := time.Now().UTC()
	require.NoError(t, recordEvent(ctx, rs, now, func() time.Time {
		return now
	}))

	assert.Equal(t, 1, counting.bucketCallCount(), "Write should reuse cached bucket from read")
	assert.Equal(t, 0, counting.disableCallCount(), "No disable purge bucket should be created")

	require.NoError(t, recordEvent(ctx, rs, now.Add(time.Second), func() time.Time {
		return now.Add(time.Second)
	}))

	assert.Equal(t, 1, counting.bucketCallCount(), "Subsequent writes reuse cached bucket")
	assert.Equal(t, 0, counting.disableCallCount(), "No disable purge bucket should be created")
}

func TestRecordEvent(t *testing.T) {
	t.Parallel()

	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Create event store and bucket
	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)
	rebootStore := newTestRebootStore(store)

	// Test with a recent reboot time
	t.Run("recent reboot should record event", func(t *testing.T) {
		recentTime := time.Now().Add(-1 * time.Hour)
		mockBootTime := func() time.Time {
			return recentTime
		}

		err = recordEvent(ctx, rebootStore, recentTime, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		defer bucket.Close()

		events, err := bucket.Get(ctx, recentTime.Add(-1*time.Minute))
		assert.NoError(t, err)
		assert.Len(t, events, 1)
		assert.Equal(t, EventNameReboot, events[0].Name)
		assert.Equal(t, string(apiv1.EventTypeWarning), events[0].Type)
		assert.Equal(t, recentTime.Unix(), events[0].Time.Unix())
	})

	// Test with an old reboot time (beyond retention)
	t.Run("old reboot should not record event", func(t *testing.T) {
		oldTime := time.Now().Add(-2 * eventstore.DefaultRetention)
		mockBootTime := func() time.Time {
			return oldTime
		}

		now := time.Now()
		err = recordEvent(ctx, rebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		defer bucket.Close()

		// There should still only be 1 event (from the previous test)
		events, err := bucket.Get(ctx, time.Time{})
		assert.NoError(t, err)
		assert.Len(t, events, 1)
	})

	// Test with duplicate event (same timestamp)
	t.Run("duplicate event should not be recorded", func(t *testing.T) {
		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		defer bucket.Close()

		// Get the existing event
		events, err := bucket.Get(ctx, time.Time{})
		assert.NoError(t, err)
		require.Len(t, events, 1)

		existingTime := events[0].Time

		// Use a fresh store to isolate this test
		dbRW2, dbRO2, cleanup2 := sqlite.OpenTestDB(t)
		defer cleanup2()
		isolatedStore, err := eventstore.New(dbRW2, dbRO2, eventstore.DefaultRetention)
		require.NoError(t, err)
		isolatedRebootStore := newTestRebootStore(isolatedStore)

		isolatedBucket, err := isolatedStore.Bucket("os")
		require.NoError(t, err)
		err = isolatedBucket.Insert(ctx, eventstore.Event{
			Time:    existingTime,
			Name:    EventNameReboot,
			Type:    string(apiv1.EventTypeWarning),
			Message: fmt.Sprintf("system reboot detected %v", existingTime),
		})
		require.NoError(t, err)
		isolatedBucket.Close()

		// Try to record with same timestamp
		mockBootTime := func() time.Time {
			return existingTime
		}

		now := time.Now()
		err = recordEvent(ctx, isolatedRebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		// Should still be only 1 event
		isolatedBucket, err = isolatedStore.Bucket("os")
		require.NoError(t, err)
		events, err = isolatedBucket.Get(ctx, time.Time{})
		assert.NoError(t, err)
		assert.Len(t, events, 1)
	})

	// Test with duplicate event with timestamp that's a few seconds different
	t.Run("event with timestamp less than a minute different should not be recorded", func(t *testing.T) {
		// Use a fresh store to isolate this test
		dbRW2, dbRO2, cleanup2 := sqlite.OpenTestDB(t)
		defer cleanup2()
		isolatedStore, err := eventstore.New(dbRW2, dbRO2, eventstore.DefaultRetention)
		require.NoError(t, err)
		isolatedRebootStore := newTestRebootStore(isolatedStore)

		baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

		// Insert first event
		isolatedBucket, err := isolatedStore.Bucket("os")
		require.NoError(t, err)
		err = isolatedBucket.Insert(ctx, eventstore.Event{
			Time:    baseTime,
			Name:    EventNameReboot,
			Type:    string(apiv1.EventTypeWarning),
			Message: fmt.Sprintf("system reboot detected %v", baseTime),
		})
		require.NoError(t, err)
		isolatedBucket.Close()

		// Now try to record one 30 seconds later
		slightlyDifferentTime := baseTime.Add(30 * time.Second)
		mockBootTime := func() time.Time {
			return slightlyDifferentTime
		}

		now := time.Now()
		err = recordEvent(ctx, isolatedRebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		// Should still be only 1 event
		isolatedBucket, err = isolatedStore.Bucket("os")
		require.NoError(t, err)
		events, err := isolatedBucket.Get(ctx, time.Time{})
		assert.NoError(t, err)
		assert.Len(t, events, 1)
	})

	// Test with non-duplicate event with timestamp more than a minute different
	t.Run("event with timestamp more than a minute different should be recorded", func(t *testing.T) {
		// Create a separate database for this test
		dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		// Create event store and bucket for this test
		store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
		require.NoError(t, err)
		rebootStoreLocal := newTestRebootStore(store)

		// Fixed test time to keep comparisons deterministic
		now := time.Date(2025, 5, 21, 15, 0, 0, 0, time.UTC)

		// First event - should be recorded (at 1:00 PM)
		baseTime := time.Date(2025, 5, 21, 13, 0, 0, 0, time.UTC)
		mockBootTime := func() time.Time {
			return baseTime
		}

		err = recordEvent(ctx, rebootStoreLocal, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		// Check first event was recorded
		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		events, err := bucket.Get(ctx, time.Time{})
		require.NoError(t, err)
		require.Len(t, events, 1, "Should have exactly 1 event to start")
		bucket.Close()

		// Second event - should also be recorded (at 1:02 PM, more than a minute after first)
		laterTime := time.Date(2025, 5, 21, 13, 2, 0, 0, time.UTC)
		mockBootTime2 := func() time.Time {
			return laterTime
		}

		err = recordEvent(ctx, rebootStoreLocal, now, wrapBootTimeProvider(mockBootTime2))
		assert.NoError(t, err)

		// Verify both events were recorded
		bucket, err = store.Bucket("os")
		require.NoError(t, err)
		defer bucket.Close()

		events, err = bucket.Get(ctx, time.Time{})
		require.NoError(t, err)
		assert.Len(t, events, 2, "Should have recorded both events")
	})
}

// Test to specifically test the scenario from the image where we have duplicate reboot events
func TestDuplicateRebootEvents(t *testing.T) {
	t.Parallel()

	t.Run("prevent duplicate timestamp reboot events", func(t *testing.T) {
		// Create a separate database for this test
		dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		// Create event store and bucket for this test
		store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
		require.NoError(t, err)
		rebootStore := newTestRebootStore(store)

		baseTime := time.Date(2025, 5, 21, 14, 56, 59, 0, time.UTC)
		now := time.Date(2025, 5, 21, 15, 0, 0, 0, time.UTC)

		// First event - should be recorded
		mockBootTime := func() time.Time {
			return baseTime
		}
		err = recordEvent(ctx, rebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		// Try to record same event again - should be skipped
		err = recordEvent(ctx, rebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		// Check we only have one event
		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		defer bucket.Close()

		events, err := bucket.Get(ctx, time.Time{})
		assert.NoError(t, err)
		assert.Len(t, events, 1)
	})

	t.Run("handle multiple reboot events with image timestamps", func(t *testing.T) {
		// Create a separate database for this test
		dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		// Create event store and bucket for this test
		store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
		require.NoError(t, err)
		rebootStore := newTestRebootStore(store)

		timestamps := []time.Time{
			time.Date(2025, 5, 21, 5, 26, 28, 0, time.UTC),
			time.Date(2025, 5, 21, 14, 18, 59, 0, time.UTC),
			time.Date(2025, 5, 21, 14, 56, 59, 0, time.UTC),

			// Try recording the same timestamps again (simulating duplicate detection)
			time.Date(2025, 5, 21, 5, 26, 28, 0, time.UTC),
			time.Date(2025, 5, 21, 14, 18, 59, 0, time.UTC),
			time.Date(2025, 5, 21, 14, 56, 59, 0, time.UTC),
		}

		now := time.Date(2025, 5, 21, 15, 0, 0, 0, time.UTC)

		// Record each timestamp sequentially
		for _, ts := range timestamps {
			finalTs := ts // Capture for closure
			mockBootTime := func() time.Time {
				return finalTs
			}

			err = recordEvent(ctx, rebootStore, now, wrapBootTimeProvider(mockBootTime))
			assert.NoError(t, err)
		}

		// Verify we have only 3 events (not 6)
		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		defer bucket.Close()

		events, err := bucket.Get(ctx, time.Time{})
		assert.NoError(t, err)
		assert.Len(t, events, 3, "Should have 3 events, one for each unique timestamp")

		// Verify the events have the correct timestamps
		timeSet := make(map[int64]bool)
		for _, event := range events {
			timeSet[event.Time.Unix()] = true
		}

		// Check all three unique timestamps are present
		expectedTimestamps := []time.Time{
			time.Date(2025, 5, 21, 5, 26, 28, 0, time.UTC),
			time.Date(2025, 5, 21, 14, 18, 59, 0, time.UTC),
			time.Date(2025, 5, 21, 14, 56, 59, 0, time.UTC),
		}
		for _, ts := range expectedTimestamps {
			assert.True(t, timeSet[ts.Unix()], "Missing timestamp %v", ts)
		}
	})

	t.Run("timestamps just under one minute apart should be considered duplicates", func(t *testing.T) {
		// Create a separate database for this test
		dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		// Create event store and bucket for this test
		store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
		require.NoError(t, err)
		rebootStore := newTestRebootStore(store)

		baseTime := time.Date(2025, 5, 21, 15, 0, 0, 0, time.UTC)
		now := time.Date(2025, 5, 21, 15, 10, 0, 0, time.UTC)

		// Record first event
		mockBootTime := func() time.Time {
			return baseTime
		}
		err = recordEvent(ctx, rebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		// Try to record event 30 seconds later
		almostOneMinuteLater := baseTime.Add(30 * time.Second)
		mockBootTime = func() time.Time {
			return almostOneMinuteLater
		}
		err = recordEvent(ctx, rebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		// Check we only have one event
		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		defer bucket.Close()

		events, err := bucket.Get(ctx, time.Time{})
		assert.NoError(t, err)
		assert.Len(t, events, 1, "Events under 1 minute apart should be considered duplicates")
	})

	t.Run("timestamps over one minute apart should be recorded as separate events", func(t *testing.T) {
		// Create a separate database for this test
		dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		// Create event store and bucket for this test
		store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
		require.NoError(t, err)
		rebootStore := newTestRebootStore(store)

		baseTime := time.Date(2025, 5, 21, 16, 0, 0, 0, time.UTC)
		now := time.Date(2025, 5, 21, 16, 10, 0, 0, time.UTC)

		// Record first event
		mockBootTime := func() time.Time {
			return baseTime
		}
		err = recordEvent(ctx, rebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		// Try to record event 61 seconds later
		overOneMinuteLater := baseTime.Add(61 * time.Second)
		mockBootTime = func() time.Time {
			return overOneMinuteLater
		}
		err = recordEvent(ctx, rebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		// Check we have two events
		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		defer bucket.Close()

		events, err := bucket.Get(ctx, time.Time{})
		assert.NoError(t, err)
		assert.Len(t, events, 2, "Events over 1 minute apart should be recorded separately")
	})
}

func TestGetEvents(t *testing.T) {
	t.Parallel()

	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Create event store
	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)
	rebootStore := newTestRebootStore(store)

	// Create a bucket and insert some test events
	bucket, err := store.Bucket(EventBucketName)
	require.NoError(t, err)

	now := time.Now()
	events := []struct {
		time    time.Time
		name    string
		message string
	}{
		{now.Add(-5 * time.Hour), EventNameReboot, "system reboot detected 5h ago"},
		{now.Add(-3 * time.Hour), EventNameReboot, "system reboot detected 3h ago"},
		{now.Add(-1 * time.Hour), EventNameReboot, "system reboot detected 1h ago"},
	}

	for _, e := range events {
		err = bucket.Insert(ctx, eventstore.Event{
			Time:    e.time,
			Name:    e.name,
			Type:    string(apiv1.EventTypeWarning),
			Message: e.message,
		})
		require.NoError(t, err)
	}
	bucket.Close()

	// Test getting all events
	t.Run("get all events", func(t *testing.T) {
		retrievedEvents, err := getEvents(ctx, rebootStore, time.Time{})
		assert.NoError(t, err)
		assert.Len(t, retrievedEvents, len(events))
	})

	// Test getting events since a specific time
	t.Run("get events since specific time", func(t *testing.T) {
		retrievedEvents, err := getEvents(ctx, rebootStore, now.Add(-2*time.Hour))
		assert.NoError(t, err)
		assert.Len(t, retrievedEvents, 1)
		assert.Equal(t, events[2].time.Unix(), retrievedEvents[0].Time.Unix())
	})
}

func TestRecordEventEdgeCases(t *testing.T) {
	t.Parallel()

	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Create event store
	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)
	rebootStore := newTestRebootStore(store)

	// Test with zero value time
	t.Run("zero time value", func(t *testing.T) {
		mockBootTime := func() time.Time {
			return time.Time{}
		}

		now := time.Now()
		err = recordEvent(ctx, rebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.NoError(t, err)

		// Since time.Time{} is way in the past, it should be filtered by retention period
		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		defer bucket.Close()

		events, err := bucket.Get(ctx, time.Time{})
		assert.NoError(t, err)
		assert.Len(t, events, 0)
	})

	// Test with canceled context
	t.Run("canceled context", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel() // Cancel immediately

		recentTime := time.Now().Add(-1 * time.Hour)
		mockBootTime := func() time.Time {
			return recentTime
		}

		err = recordEvent(canceledCtx, rebootStore, recentTime, wrapBootTimeProvider(mockBootTime))
		assert.Error(t, err)
	})
}

func TestOSEventStore(t *testing.T) {
	t.Parallel()

	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Create event store
	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	// Test creating new event recorder
	t.Run("create new event recorder", func(t *testing.T) {
		recorder := NewRebootEventStore(store)
		assert.NotNil(t, recorder)
	})

	// Test RecordReboot method
	t.Run("record reboot through event store", func(t *testing.T) {
		// Clean up any existing events
		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		_, err = bucket.Purge(ctx, time.Now().Unix())
		require.NoError(t, err)
		bucket.Close()

		recentTime := time.Now().Add(-1 * time.Hour)

		recorder := newTestRebootStore(store)
		recorder.getBootTime = func() time.Time { return recentTime }

		err = recorder.RecordReboot(ctx)
		assert.NoError(t, err)

		// Verify event was recorded
		bucket, err = store.Bucket("os")
		require.NoError(t, err)
		defer bucket.Close()

		events, err := bucket.Get(ctx, recentTime.Add(-1*time.Minute))
		assert.NoError(t, err)
		assert.Len(t, events, 1)
		assert.Equal(t, EventNameReboot, events[0].Name)
	})

	// Test GetRebootEvents method
	t.Run("get reboot events through event store", func(t *testing.T) {
		// Clean up any existing events
		bucket, err := store.Bucket("os")
		require.NoError(t, err)
		_, err = bucket.Purge(ctx, time.Now().Unix())
		require.NoError(t, err)
		bucket.Close()

		recorder := &rebootEventStore{
			getBootTime: func() time.Time {
				return time.Now()
			},
			eventStore: store,
		}

		// Insert some test events
		bucket, err = store.Bucket("os")
		require.NoError(t, err)

		now := time.Now()
		testEvents := eventstore.Events{
			{
				Time:    now.Add(-2 * time.Hour),
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "test event 1",
			},
			{
				Time:    now.Add(-1 * time.Hour),
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "test event 2",
			},
		}

		for _, event := range testEvents {
			err = bucket.Insert(ctx, event)
			require.NoError(t, err)
		}
		bucket.Close()

		// Test getting all events
		events, err := recorder.GetRebootEvents(ctx, time.Time{})
		assert.NoError(t, err)
		assert.Len(t, events, len(testEvents))

		// Test getting events since specific time
		events, err = recorder.GetRebootEvents(ctx, now.Add(-10*time.Hour))
		assert.NoError(t, err)
		assert.Len(t, events, 2)
	})
}

func TestEventStoreInterface(t *testing.T) {
	t.Parallel()

	// Verify that osEventStore implements EventStore interface
	var _ RebootEventStore = &rebootEventStore{}
}

func TestRecordEventWithContextTimeout(t *testing.T) {
	t.Parallel()

	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)
	rebootStore := newTestRebootStore(store)

	// Test with context timeout
	t.Run("context timeout", func(t *testing.T) {
		timeoutCtx, cancel := context.WithTimeout(ctx, 1*time.Nanosecond)
		defer cancel()

		// Wait for context to timeout
		time.Sleep(2 * time.Nanosecond)

		recentTime := time.Now().Add(-1 * time.Hour)
		mockBootTime := func() time.Time {
			return recentTime
		}

		now := time.Now()
		err = recordEvent(timeoutCtx, rebootStore, now, wrapBootTimeProvider(mockBootTime))
		assert.Error(t, err)
	})
}

func TestGetEventsWithEmptyBucket(t *testing.T) {
	t.Parallel()

	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)
	rebootStore := newTestRebootStore(store)

	// Test getting events from empty bucket
	t.Run("empty bucket", func(t *testing.T) {
		events, err := getEvents(ctx, rebootStore, time.Time{})
		assert.NoError(t, err)
		assert.Empty(t, events)
	})
}

func TestGetRebootEventsFiltering(t *testing.T) {
	t.Parallel()

	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	recorder := NewRebootEventStore(store)

	now := time.Now()
	baseTime := now.Add(-4 * time.Hour)

	// Test that GetRebootEvents only returns reboot events from the os bucket
	t.Run("get only reboot events from os bucket", func(t *testing.T) {
		// Clean up any existing events
		osBucket, err := store.Bucket(EventBucketName)
		require.NoError(t, err)
		_, err = osBucket.Purge(ctx, time.Now().Unix())
		require.NoError(t, err)
		osBucket.Close()

		// Insert mixed events in the main "os" bucket
		osBucket, err = store.Bucket(EventBucketName)
		require.NoError(t, err)

		events := []eventstore.Event{
			{
				Time:    baseTime.Add(-2 * time.Hour),
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "system reboot detected",
			},
			{
				Time:    baseTime.Add(-1 * time.Hour),
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "system reboot detected",
			},
			{
				Time:    baseTime.Add(-3 * time.Hour),
				Name:    "kmsg_error", // This should be filtered out
				Type:    string(apiv1.EventTypeFatal),
				Message: "kernel message error",
			},
			{
				Time:    baseTime.Add(-30 * time.Minute),
				Name:    "os_warning", // This should be filtered out
				Type:    string(apiv1.EventTypeWarning),
				Message: "OS warning",
			},
		}

		for _, event := range events {
			err = osBucket.Insert(ctx, event)
			require.NoError(t, err)
		}
		osBucket.Close()

		// Get events - should only return reboot events
		retrievedEvents, err := recorder.GetRebootEvents(ctx, baseTime.Add(-5*time.Hour))
		assert.NoError(t, err)
		assert.Len(t, retrievedEvents, 2, "Should have 2 reboot events only")

		// Verify events are sorted by timestamp (descending)
		for i := 1; i < len(retrievedEvents); i++ {
			assert.True(t, retrievedEvents[i-1].Time.After(retrievedEvents[i].Time) || retrievedEvents[i-1].Time.Equal(retrievedEvents[i].Time),
				"Events should be sorted by timestamp descending")
		}

		// Verify all returned events are reboot events
		for _, event := range retrievedEvents {
			assert.Equal(t, EventNameReboot, event.Name, "All returned events should be reboot events")
		}
	})

	// Test filtering by time range
	t.Run("get events filtered by time range", func(t *testing.T) {
		// Clean up any existing events
		osBucket, err := store.Bucket(EventBucketName)
		require.NoError(t, err)
		_, err = osBucket.Purge(ctx, time.Now().Unix())
		require.NoError(t, err)
		osBucket.Close()

		// Insert multiple reboot events with different timestamps
		osBucket, err = store.Bucket(EventBucketName)
		require.NoError(t, err)

		rebootEvents := []eventstore.Event{
			{
				Time:    baseTime.Add(-5 * time.Hour), // too old, should be filtered out
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "old reboot",
			},
			{
				Time:    baseTime.Add(-2 * time.Hour), // within range
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "recent reboot 1",
			},
			{
				Time:    baseTime.Add(-1 * time.Hour), // within range
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "recent reboot 2",
			},
		}

		for _, event := range rebootEvents {
			err = osBucket.Insert(ctx, event)
			require.NoError(t, err)
		}
		osBucket.Close()

		// Get events since 3 hours ago - should only get 2 recent events
		events, err := recorder.GetRebootEvents(ctx, baseTime.Add(-3*time.Hour))
		assert.NoError(t, err)
		assert.Len(t, events, 2, "Should have 2 recent reboot events")

		// Verify all events are within the time range
		sinceTime := baseTime.Add(-3 * time.Hour)
		for _, event := range events {
			assert.True(t, event.Time.After(sinceTime) || event.Time.Equal(sinceTime),
				"All events should be after the since time")
			assert.Equal(t, EventNameReboot, event.Name)
		}
	})

	// Test with events outside the time range in os bucket
	t.Run("get events with time filtering in os bucket", func(t *testing.T) {
		// Clean up any existing events
		osBucket, err := store.Bucket(EventBucketName)
		require.NoError(t, err)
		_, err = osBucket.Purge(ctx, time.Now().Unix())
		require.NoError(t, err)
		osBucket.Close()

		// Insert mixed reboot and non-reboot events in os bucket
		osBucket, err = store.Bucket(EventBucketName)
		require.NoError(t, err)

		events := []eventstore.Event{
			{
				Time:    baseTime,
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "system reboot detected",
			},
			{
				Time:    baseTime.Add(-30 * time.Minute),
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "another reboot",
			},
			{
				Time:    baseTime.Add(-5 * time.Hour),
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "old reboot",
			},
			{
				Time:    baseTime.Add(-1 * time.Hour),
				Name:    "kmsg_error", // Non-reboot event, should be filtered
				Type:    string(apiv1.EventTypeFatal),
				Message: "kernel message error",
			},
		}

		for _, event := range events {
			err = osBucket.Insert(ctx, event)
			require.NoError(t, err)
		}
		osBucket.Close()

		// Get events since 2 hours ago
		sinceTime := baseTime.Add(-2 * time.Hour)
		retrievedEvents, err := recorder.GetRebootEvents(ctx, sinceTime)
		assert.NoError(t, err)
		assert.Len(t, retrievedEvents, 2, "Should have only reboot events within the time range")

		// Verify only reboot events within range are returned
		for _, event := range retrievedEvents {
			assert.True(t, event.Time.After(sinceTime) || event.Time.Equal(sinceTime),
				"All events should be after the since time")
			assert.Equal(t, EventNameReboot, event.Name, "All events should be reboot events")
		}
	})

	// Test with empty os bucket
	t.Run("get events with empty os bucket", func(t *testing.T) {
		// Clean up any existing events
		osBucket, err := store.Bucket(EventBucketName)
		require.NoError(t, err)
		_, err = osBucket.Purge(ctx, time.Now().Unix())
		require.NoError(t, err)
		osBucket.Close()

		// Get events from empty bucket
		events, err := recorder.GetRebootEvents(ctx, baseTime.Add(-1*time.Hour))
		assert.NoError(t, err)
		assert.Len(t, events, 0, "Should have no events from empty bucket")
	})

	// Test filtering of non-reboot events from os bucket
	t.Run("filter non-reboot events from os bucket", func(t *testing.T) {
		// Clean up any existing events
		osBucket, err := store.Bucket(EventBucketName)
		require.NoError(t, err)
		_, err = osBucket.Purge(ctx, time.Now().Unix())
		require.NoError(t, err)
		osBucket.Close()

		// Insert mixed events in the main "os" bucket
		osBucket, err = store.Bucket(EventBucketName)
		require.NoError(t, err)

		events := []eventstore.Event{
			{
				Time:    baseTime,
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "system reboot detected",
			},
			{
				Time:    baseTime.Add(-1 * time.Hour),
				Name:    "kmsg_error", // This should be filtered out
				Type:    string(apiv1.EventTypeFatal),
				Message: "kernel message error",
			},
			{
				Time:    baseTime.Add(-30 * time.Minute),
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: "another reboot",
			},
			{
				Time:    baseTime.Add(-45 * time.Minute),
				Name:    "os_warning", // This should be filtered out
				Type:    string(apiv1.EventTypeWarning),
				Message: "OS warning",
			},
		}

		for _, event := range events {
			err = osBucket.Insert(ctx, event)
			require.NoError(t, err)
		}
		osBucket.Close()

		// Get events
		retrievedEvents, err := recorder.GetRebootEvents(ctx, baseTime.Add(-2*time.Hour))
		assert.NoError(t, err)
		assert.Len(t, retrievedEvents, 2, "Should have only 2 reboot events")

		// Verify only reboot events are returned
		for _, event := range retrievedEvents {
			assert.Equal(t, EventNameReboot, event.Name, "All events should be reboot events")
		}
	})

	// Test proper sorting of reboot events
	t.Run("proper sorting of reboot events", func(t *testing.T) {
		// Clean up any existing events
		osBucket, err := store.Bucket(EventBucketName)
		require.NoError(t, err)
		_, err = osBucket.Purge(ctx, time.Now().Unix())
		require.NoError(t, err)
		osBucket.Close()

		// Insert reboot events with specific timestamps
		osBucket, err = store.Bucket(EventBucketName)
		require.NoError(t, err)

		rebootTimes := []time.Time{
			baseTime.Add(-3 * time.Hour), // oldest
			baseTime.Add(-1 * time.Hour), // newest
			baseTime.Add(-2 * time.Hour), // middle
		}

		for i, timestamp := range rebootTimes {
			err = osBucket.Insert(ctx, eventstore.Event{
				Time:    timestamp,
				Name:    EventNameReboot,
				Type:    string(apiv1.EventTypeWarning),
				Message: fmt.Sprintf("reboot %d", i),
			})
			require.NoError(t, err)
		}
		osBucket.Close()

		// Get all events
		events, err := recorder.GetRebootEvents(ctx, baseTime.Add(-4*time.Hour))
		assert.NoError(t, err)
		assert.Len(t, events, 3, "Should have all 3 reboot events")

		// Verify correct sorting (descending order by timestamp)
		expectedOrder := []time.Time{
			baseTime.Add(-1 * time.Hour), // newest
			baseTime.Add(-2 * time.Hour), // middle
			baseTime.Add(-3 * time.Hour), // oldest
		}

		for i, expectedTime := range expectedOrder {
			assert.Equal(t, expectedTime.Unix(), events[i].Time.Unix(),
				"Event %d should have timestamp %v, got %v", i, expectedTime, events[i].Time)
			assert.Equal(t, EventNameReboot, events[i].Name, "All events should be reboot events")
		}
	})
}

func TestRecordBootWithOtherOSEvents(t *testing.T) {
	ctx := t.Context()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	store, err := eventstore.New(dbRW, dbRO, 0)
	require.NoError(t, err)
	recorder := newTestRebootStore(store)
	t.Cleanup(func() { require.NoError(t, recorder.Close()) })
	bucket, err := recorder.getBucket()
	require.NoError(t, err)

	boot := time.Now().UTC().Truncate(time.Second)
	previous := boot.Add(-time.Hour)
	record := func(ts time.Time) {
		t.Helper()
		require.NoError(t, recordEvent(ctx, recorder, boot.Add(time.Minute), func() time.Time { return ts }))
	}
	record(previous)
	for _, ts := range []time.Time{boot.Add(-10 * time.Second), boot.Add(10 * time.Second)} {
		require.NoError(t, bucket.Insert(ctx, eventstore.Event{Time: ts, Name: "kernel_panic"}))
	}
	// A malformed diagnostic from another producer must not block boot history.
	_, err = dbRW.ExecContext(ctx, "UPDATE "+bucket.Name()+" SET extra_info = ? WHERE name = ?", "invalid", "kernel_panic")
	require.NoError(t, err)
	record(boot)
	record(boot.Add(20 * time.Second))    // Same boot with clock jitter.
	record(previous.Add(2 * time.Minute)) // Older than a recorded boot.

	boots, err := recorder.GetRebootEvents(ctx, previous.Add(-time.Second))
	require.NoError(t, err)
	require.Len(t, boots, 2)
	assert.True(t, boots[0].Time.Equal(boot))
	assert.True(t, boots[1].Time.Equal(previous))
}

func TestRecordBootWithConfiguredRetention(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name      string
		retention time.Duration
		bootAge   time.Duration
		want      int
	}{
		{"within fourteen days", 14 * day, 5 * day, 1},
		{"outside one day", day, 2 * day, 0},
		{"at cutoff", 5 * day, 5 * day, 0},
		{"purging disabled", 0, 5 * day, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
			t.Cleanup(cleanup)
			store, err := eventstore.New(dbRW, dbRO, tc.retention)
			require.NoError(t, err)
			recorder := NewRebootEventStoreWithRetention(store, tc.retention).(*rebootEventStore)
			t.Cleanup(func() { require.NoError(t, recorder.Close()) })
			require.NoError(t, recordEvent(t.Context(), recorder, now, func() time.Time { return now.Add(-tc.bootAge) }))
			require.NoError(t, recordEvent(t.Context(), recorder, now, func() time.Time { return time.Time{} }))
			events, err := recorder.GetRebootEvents(t.Context(), time.Time{}.Add(-time.Minute))
			require.NoError(t, err)
			assert.Len(t, events, tc.want)
		})
	}
}

func TestRecordBootIdentity(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name, firstID, nextID string
		elapsed               time.Duration
		want                  int
	}{
		{"different boots close together", "first", "second", 20 * time.Second, 2},
		{"same boot after clock adjustment", "first", "first", 2 * time.Minute, 1},
		{"upgrading from a timestamp-only record", "", "first", 20 * time.Second, 1},
		{"missing current ID", "first", "", 20 * time.Second, 1},
		{"older observation", "first", "second", -2 * time.Minute, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
			t.Cleanup(cleanup)
			store, err := eventstore.New(dbRW, dbRO, 0)
			require.NoError(t, err)
			record := func(ts time.Time, id string) {
				t.Helper()
				recorder := newTestRebootStore(store)
				recorder.getBootID = func() string { return id }
				recorder.getBootTime = func() time.Time { return ts }
				require.NoError(t, recorder.RecordReboot(t.Context()))
				require.NoError(t, recorder.Close())
			}
			first := now.Add(-time.Hour)
			record(first, tc.firstID)
			record(first.Add(tc.elapsed), tc.nextID)
			recorder := newTestRebootStore(store)
			t.Cleanup(func() { require.NoError(t, recorder.Close()) })
			events, err := recorder.GetRebootEvents(t.Context(), time.Time{})
			require.NoError(t, err)
			require.Len(t, events, tc.want)
			assert.Equal(t, first.Unix(), events[len(events)-1].Time.Unix())
		})
	}
}

func TestReadRebootHistoryWithoutHostProbe(t *testing.T) {
	original := ensureHostInfo
	t.Cleanup(func() { ensureHostInfo = original })
	ensureHostInfo = func() { t.Fatal("reading stored reboot history probed the local host") }

	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	store, err := eventstore.New(dbRW, dbRO, 0)
	require.NoError(t, err)
	reader := NewRebootEventStore(store)
	_, err = reader.GetRebootEvents(t.Context(), time.Time{})
	require.NoError(t, err)
}

func TestRebootHistoryWithBasicBucket(t *testing.T) {
	ctx := t.Context()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)
	store, err := eventstore.New(dbRW, dbRO, 0)
	require.NoError(t, err)
	bucket, err := store.Bucket(EventBucketName)
	require.NoError(t, err)
	t.Cleanup(bucket.Close)
	now := time.Now().UTC().Truncate(time.Second)
	for i, name := range []string{EventNameReboot, EventNameReboot, "kernel_panic"} {
		require.NoError(t, bucket.Insert(ctx, eventstore.Event{Time: now.Add(time.Duration(i) * time.Second), Name: name}))
	}
	// Expose only the methods required by eventstore.Bucket.
	basic := struct{ eventstore.Bucket }{bucket}
	for _, limit := range []int{0, 1} {
		want, err := rebootEventsSince(ctx, bucket, time.Time{}, limit)
		require.NoError(t, err)
		got, err := rebootEventsSince(ctx, basic, time.Time{}, limit)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = rebootEventsSince(canceled, basic, time.Time{}, 0)
	require.ErrorIs(t, err, context.Canceled)
}
