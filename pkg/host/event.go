// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package host

import (
	"context"
	"fmt"
	"sync"
	"time"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/log"
)

const (
	EventBucketName = "os"
	EventNameReboot = "reboot"
)

// RebootEventStore is the interface for the reboot event store.
// It is used to record and query reboot events.
type RebootEventStore interface {
	// RecordReboot records a reboot event, with the event name [EventNameReboot],
	// in the bucket [EventBucketName].
	RecordReboot(ctx context.Context) error

	// GetRebootEvents returns only reboot events after since, newest first.
	GetRebootEvents(ctx context.Context, since time.Time) (eventstore.Events, error)
}

var _ RebootEventStore = &rebootEventStore{}

type rebootEventStore struct {
	getBootTime func() time.Time
	getBootID   func() string
	eventStore  eventstore.Store
	retention   time.Duration

	recordMu    sync.Mutex
	bucketMu    sync.Mutex
	eventBucket eventstore.Bucket
}

func NewRebootEventStore(eventStore eventstore.Store) RebootEventStore {
	return NewRebootEventStoreWithRetention(eventStore, eventstore.DefaultRetention)
}

// NewRebootEventStoreWithRetention skips boot observations older than or equal
// to retention. A nonpositive retention disables this age check.
func NewRebootEventStoreWithRetention(eventStore eventstore.Store, retention time.Duration) RebootEventStore {
	return &rebootEventStore{
		getBootTime: BootTime,
		getBootID:   BootID,
		eventStore:  eventStore,
		retention:   retention,
	}
}

func (s *rebootEventStore) RecordReboot(ctx context.Context) error {
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	return recordEvent(ctx, s, time.Now().UTC(), s.getBootTime)
}

func (s *rebootEventStore) GetRebootEvents(ctx context.Context, since time.Time) (eventstore.Events, error) {
	return getEvents(ctx, s, since)
}

func (s *rebootEventStore) getBucket() (eventstore.Bucket, error) {
	s.bucketMu.Lock()
	defer s.bucketMu.Unlock()

	if s.eventBucket != nil {
		return s.eventBucket, nil
	}
	bucket, err := s.eventStore.Bucket(EventBucketName)
	if err != nil {
		return nil, err
	}
	s.eventBucket = bucket
	return bucket, nil
}

func (s *rebootEventStore) Close() error {
	s.bucketMu.Lock()
	defer s.bucketMu.Unlock()

	if s.eventBucket != nil {
		s.eventBucket.Close()
		s.eventBucket = nil
	}
	return nil
}

func recordEvent(ctx context.Context, store *rebootEventStore, now time.Time, getLastRebootTime func() time.Time) error {
	currentBootTime := getLastRebootTime()

	if currentBootTime.IsZero() {
		return nil
	}
	if store.retention > 0 && now.Sub(currentBootTime) >= store.retention {
		log.Logger.Debugw("skipping reboot event", "time_since", now.Sub(currentBootTime), "retention", store.retention)
		return nil
	}

	bucket, err := store.getBucket()
	if err != nil {
		return err
	}

	boots, err := rebootEventsSince(ctx, bucket, time.Time{}, 1)
	if err != nil {
		return err
	}
	bootID := store.getBootID()
	if len(boots) > 0 {
		latest := boots[0]
		if !currentBootTime.After(latest.Time) {
			return nil
		}
		previousID := latest.ExtraInfo[eventstore.BootIDKey]
		if bootID != "" && previousID != "" {
			if bootID == previousID {
				return nil
			}
		} else if currentBootTime.Sub(latest.Time) < time.Minute {
			// Older records and platforms without a boot ID use timestamp proximity.
			return nil
		}
	}

	curRebootEvent := eventstore.Event{
		Time:    currentBootTime,
		Name:    EventNameReboot,
		Type:    string(apiv1.EventTypeWarning),
		Message: fmt.Sprintf("system reboot detected %v", currentBootTime),
	}
	if bootID != "" {
		curRebootEvent.ExtraInfo = map[string]string{eventstore.BootIDKey: bootID}
	}
	return bucket.Insert(ctx, curRebootEvent)
}

func getEvents(ctx context.Context, store *rebootEventStore, since time.Time) (eventstore.Events, error) {
	rebootBucket, err := store.getBucket()
	if err != nil {
		return nil, err
	}
	return rebootEventsSince(ctx, rebootBucket, since, 0)
}

func rebootEventsSince(ctx context.Context, bucket eventstore.Bucket, since time.Time, limit int) (eventstore.Events, error) {
	// SQLite can use its name index and avoid decoding unrelated OS diagnostics.
	if reader, ok := bucket.(interface {
		GetByName(context.Context, time.Time, string, int) (eventstore.Events, error)
	}); ok {
		return reader.GetByName(ctx, since, EventNameReboot, limit)
	}
	allOSEvents, err := bucket.Get(ctx, since)
	if err != nil {
		return nil, err
	}

	var all eventstore.Events
	for _, ev := range allOSEvents {
		if ev.Name != EventNameReboot {
			continue
		}
		all = append(all, ev)
		if limit > 0 && len(all) == limit {
			break
		}
	}

	return all, nil
}
