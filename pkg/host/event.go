package host

import (
	"context"
	"fmt"
	"sort"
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

	// GetRebootEvents queries all "reboot" events and if any extra buckets are provided,
	// it will also query the events from the extra buckets, with the same since time.
	// The returned events do NOT include other events from the "os" component (e.g., kmsg watcher).
	// The returned events are in the descending order of timestamp (latest event first).
	GetRebootEvents(ctx context.Context, since time.Time) (eventstore.Events, error)
}

var _ RebootEventStore = &rebootEventStore{}

type rebootEventStore struct {
	getBootTime func() time.Time
	eventStore  eventstore.Store
	retention   time.Duration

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
		eventStore:  eventStore,
		retention:   retention,
	}
}

func (s *rebootEventStore) RecordReboot(ctx context.Context) error {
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

	curRebootEvent := eventstore.Event{
		Time:    currentBootTime,
		Name:    EventNameReboot,
		Type:    string(apiv1.EventTypeWarning),
		Message: fmt.Sprintf("system reboot detected %v", currentBootTime),
	}

	bucket, err := store.getBucket()
	if err != nil {
		return err
	}

	// to prevent duplicate events
	// in case boot time syscall returns an already recorded timestamp
	existing, err := bucket.Find(ctx, curRebootEvent)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}

	// The OS bucket also contains kernel messages. Only another boot can make
	// this observation stale or fall within the one-minute deduplication window.
	cutoff := currentBootTime.Add(-time.Minute)
	boots, err := store.GetRebootEvents(ctx, cutoff)
	if err != nil {
		return err
	}
	if len(boots) > 0 && boots[0].Time.After(cutoff) {
		return nil
	}

	return bucket.Insert(ctx, curRebootEvent)
}

func getEvents(ctx context.Context, store *rebootEventStore, since time.Time) (eventstore.Events, error) {
	rebootBucket, err := store.getBucket()
	if err != nil {
		return nil, err
	}
	// we used the same bucket "os" for both reboot and os events
	// until we migrate, we need manual filtering
	// otherwise, we will get non-reboot events from the "os" component kmsg watcher
	allOSEvents, err := rebootBucket.Get(ctx, since)
	if err != nil {
		return nil, err
	}

	all := make(eventstore.Events, 0, len(allOSEvents)/2)
	for _, ev := range allOSEvents {
		// The returned events should NOT include other events from the "os" component (e.g., kmsg watcher).
		if ev.Name != EventNameReboot {
			continue
		}
		all = append(all, ev)
	}

	// The returned events are in the descending order of timestamp (latest event first).
	sort.Slice(all, func(i, j int) bool {
		return all[i].Time.After(all[j].Time)
	})

	return all, nil
}
