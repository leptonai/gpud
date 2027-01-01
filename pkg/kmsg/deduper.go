// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"fmt"
	"time"

	cache "github.com/patrickmn/go-cache"

	"github.com/leptonai/gpud/pkg/eventstore"
)

const (
	// round down to the nearest minute
	defaultCacheKeyTruncateSeconds = 60
	defaultCacheExpiration         = 15 * time.Minute
	defaultCachePurgeInterval      = 30 * time.Minute
)

type Op struct {
	newWatcher              func(...OpOption) (Watcher, error)
	cacheKeyTruncateSeconds int
	disableDedup            bool
	eventDedupWindowFunc    EventDedupWindowFunc
	exactDedupMatch         func(Message) bool
}

type OpOption func(*Op)

type EventDedupWindowFunc func(eventstore.Event) (time.Duration, bool)

func (op *Op) applyOpts(opts []OpOption) {
	for _, opt := range opts {
		opt(op)
	}
}

func WithCacheKeyTruncateSeconds(seconds int) OpOption {
	return func(op *Op) {
		if seconds > 0 {
			op.cacheKeyTruncateSeconds = seconds
		}
	}
}

func withDisableDedup() OpOption {
	return func(op *Op) {
		op.disableDedup = true
	}
}

// WithEventDedupWindowFunc applies an event-specific dedup window in the syncer.
// When the callback returns a positive window, pkg/kmsg deduplicates matching
// events from their first occurrence instead of using epoch-aligned buckets.
func WithEventDedupWindowFunc(fn EventDedupWindowFunc) OpOption {
	return func(op *Op) {
		op.eventDedupWindowFunc = fn
	}
}

// WithExactDedupMatch preserves distinct occurrences of state transitions that
// may repeat within a time window. Matching messages use their kernel timestamp
// and sequence number instead of a rounded timestamp for deduplication.
func WithExactDedupMatch(match func(Message) bool) OpOption {
	return func(op *Op) {
		op.exactDedupMatch = match
	}
}

func (m Message) cacheKey() string {
	return m.cacheKeyWithTruncateSeconds(defaultCacheKeyTruncateSeconds)
}

func (m Message) cacheKeyWithTruncateSeconds(truncateSeconds int) string {
	if truncateSeconds <= 0 {
		truncateSeconds = defaultCacheKeyTruncateSeconds
	}

	unixSeconds := m.Timestamp.Unix()

	// round down to the nearest minute (or configured window)
	truncated := unixSeconds - (unixSeconds % int64(truncateSeconds))

	return fmt.Sprintf("%d-%s", truncated, m.Message)
}

// caches the log lines and its frequencies
type deduper struct {
	cache                   *cache.Cache
	cacheKeyTruncateSeconds int
	exactDedupMatch         func(Message) bool
}

type windowEntry struct {
	firstSeen   time.Time
	occurrences int
}

func newDeduper(cacheExpiration time.Duration, cachePurgeInterval time.Duration, opts ...OpOption) *deduper {
	op := &Op{
		cacheKeyTruncateSeconds: defaultCacheKeyTruncateSeconds,
	}
	op.applyOpts(opts)
	if op.disableDedup {
		return nil
	}
	if op.cacheKeyTruncateSeconds <= 0 {
		op.cacheKeyTruncateSeconds = defaultCacheKeyTruncateSeconds
	}

	return &deduper{
		cache:                   cache.New(cacheExpiration, cachePurgeInterval),
		cacheKeyTruncateSeconds: op.cacheKeyTruncateSeconds,
		exactDedupMatch:         op.exactDedupMatch,
	}
}

// addCache returns the current count of occurrences of the log line, found in the cache.
// Returns 1 if the log line was not in the cache thus first occurrence.
// Returns 2 if the log line was in the cache once before, thus second occurrence.
func (d *deduper) addCache(m Message) int {
	return d.addCacheWithWindow(m, d.cacheKeyTruncateSeconds, cache.DefaultExpiration)
}

// addCacheWithWindow is like addCache but uses a custom truncation window and
// per-item cache TTL. This allows the caller to use a different dedup granularity
// for specific event types (e.g. 24 hours for ACCESS_REG) while sharing the same
// underlying cache instance.
func (d *deduper) addCacheWithWindow(m Message, truncateSeconds int, expiration time.Duration) int {
	k := m.cacheKeyWithTruncateSeconds(truncateSeconds)
	if d.exactDedupMatch != nil && d.exactDedupMatch(m) {
		k = fmt.Sprintf("exact-%s-%d-%d-%s", m.BootID, m.Timestamp.UnixNano(), m.SequenceNumber, m.Message)
	}

	var freq int
	cur, found := d.cache.Get(k)
	if !found {
		freq = 1
	} else {
		v, _ := cur.(int)
		freq = v + 1
	}

	d.cache.Set(k, freq, expiration)
	return freq
}

func (d *deduper) addCacheWithinWindow(m Message, window time.Duration) int {
	k := "window-" + m.Message
	cur, found := d.cache.Get(k)
	if found {
		entry, ok := cur.(windowEntry)
		if ok && m.Timestamp.Time.Before(entry.firstSeen.Add(window)) {
			entry.occurrences++
			d.cache.Set(k, entry, window)
			return entry.occurrences
		}
	}

	d.cache.Set(k, windowEntry{firstSeen: m.Timestamp.Time, occurrences: 1}, window)
	return 1
}
