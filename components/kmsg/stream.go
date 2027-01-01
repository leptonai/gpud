// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package kmsg shares kernel observations among GPUd components.
package kmsg

import (
	"context"
	"slices"
	"sync"
	"syscall"

	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/log"
)

// Observer delivers kernel records. The completion callback runs after delivery stops.
type Observer func(context.Context, func(context.Context, rawkmsg.Message), func()) (func(), error)

// Stream shares one incremental kernel reader among active subscribers.
type Stream struct {
	ctx    context.Context
	mu     sync.Mutex
	active *liveReader
}

type liveReader struct {
	closeSource func()
	subs        []*subscriber
	done        chan struct{}
}

type subscriber struct {
	queue chan queuedRecord
	sent  uint64 // Only the follower writes this counter.
}

type queuedRecord struct {
	record rawkmsg.Message
	number uint64
}

// New creates a stream that opens its reader on the first subscription.
func New(ctx context.Context) *Stream { return &Stream{ctx: ctx} }

// Subscribe reads retained records first, then delivers each new record in
// kernel order. A slow subscriber keeps the newest records without delaying its peers.
func (s *Stream) Subscribe(ctx context.Context, consume func(context.Context, rawkmsg.Message), onDone func()) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkKernelPath(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stopRoot := context.AfterFunc(s.ctx, cancel)
	sub := &subscriber{queue: make(chan queuedRecord, kmsgsource.DefaultStreamCapacity)}
	reader, replay, snapshotTail, err := s.register(ctx, sub)
	if err != nil {
		stopRoot()
		cancel()
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if onDone != nil {
			defer onDone()
		}
		defer stopRoot()
		defer s.remove(reader, sub)
		defer cancel()
		var previous rawkmsg.Message
		deliver := func(record rawkmsg.Message) {
			if previous.BootID != "" && previous.BootID == record.BootID && record.SequenceNumber > previous.SequenceNumber && record.SequenceNumber-previous.SequenceNumber > 1 {
				log.Logger.Warnw("kernel sequence gap for subscriber", "bootID", record.BootID, "previous", previous.SequenceNumber, "next", record.SequenceNumber)
			}
			previous = record
			consume(ctx, record)
		}
		for _, record := range replay {
			if ctx.Err() != nil {
				return
			}
			deliver(record)
		}
		replay = nil
		var lastNumber uint64
		live := func(item queuedRecord) {
			lost := item.number - lastNumber - 1
			lastNumber = item.number
			record := item.record
			if snapshotTail != nil && record.BootID == snapshotTail.bootID {
				seq := int64(record.SequenceNumber)
				if seq <= snapshotTail.sequence {
					return
				}
				// Any evicted records covered by the snapshot were already delivered.
				lost = min(lost, uint64(seq-snapshotTail.sequence-1))
			}
			snapshotTail = nil
			if lost > 0 {
				log.Logger.Warnw("kernel subscriber queue overrun", "dropped", lost, "bootID", record.BootID)
			}
			deliver(record)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case record := <-sub.queue:
				live(record)
			case <-reader.done:
				// The producer finished sending before closing done.
				for len(sub.queue) > 0 && ctx.Err() == nil {
					live(<-sub.queue)
				}
				return
			}
		}
	}()
	return func() { cancel(); <-done }, nil
}

func (s *Stream) register(ctx context.Context, sub *subscriber) (*liveReader, []rawkmsg.Message, *recordID, error) {
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, nil, nil, err
	}
	r := s.active
	if r == nil {
		source, err := kmsgsource.OpenFollower()
		if err != nil {
			s.mu.Unlock()
			return nil, nil, nil, err
		}
		r = &liveReader{subs: []*subscriber{sub}, done: make(chan struct{})}
		r.closeSource = sync.OnceFunc(func() {
			if err := source.Close(); err != nil {
				log.Logger.Errorw("closing kernel follower", "error", err)
			}
		})
		s.active = r
		s.mu.Unlock()
		go s.follow(r, source.Follow)
		return r, nil, nil, nil
	}

	// Register before reading a snapshot so live delivery covers the handoff.
	r.subs = append(slices.Clone(r.subs), sub)
	s.mu.Unlock()
	rows, err := kmsgsource.ReadAll(ctx)
	if err != nil {
		if ctx.Err() != nil || (len(rows) == 0 && err != syscall.EPIPE) {
			s.remove(r, sub)
			if ctx.Err() != nil {
				return nil, nil, nil, ctx.Err()
			}
			return nil, nil, nil, err
		}
		log.Logger.Warnw("incomplete kernel history for joining subscriber", "error", err)
	}
	if len(rows) == 0 {
		return r, nil, nil, nil
	}
	replay := make([]rawkmsg.Message, len(rows))
	for i, row := range rows {
		replay[i] = rawMessage(row)
	}
	last := rows[len(rows)-1]
	tail := &recordID{bootID: last.BootID, sequence: last.Sequence}
	return r, replay, tail, nil
}

func (s *Stream) follow(r *liveReader, read func(func(kmsgsource.Message), func(error)) error) {
	defer close(r.done)
	defer r.closeSource()
	err := read(func(m kmsgsource.Message) {
		record := rawMessage(m)
		s.mu.Lock()
		subs := r.subs
		s.mu.Unlock()
		for _, sub := range subs {
			sub.sent++
			item := queuedRecord{record: record, number: sub.sent}
			select {
			case sub.queue <- item:
				continue
			default:
			}
			// Only this follower writes the queue. If the consumer raced us
			// to the oldest record, the replacement still has room.
			select {
			case <-sub.queue:
			default:
			}
			sub.queue <- item
		}
	}, func(err error) { log.Logger.Warnw("kernel records lost to a kernel ring overrun", "error", err) })
	s.mu.Lock()
	active := s.active == r
	if active {
		s.active = nil
	}
	s.mu.Unlock()
	if active && err != nil {
		log.Logger.Errorw("kernel follower stopped", "error", err)
	}
}

func (s *Stream) remove(r *liveReader, sub *subscriber) {
	s.mu.Lock()
	i := slices.Index(r.subs, sub)
	r.subs = slices.Delete(slices.Clone(r.subs), i, i+1)
	last := len(r.subs) == 0
	if last && s.active == r {
		s.active = nil
	}
	s.mu.Unlock()
	if last {
		r.closeSource()
		<-r.done
	}
}

func rawMessage(m kmsgsource.Message) rawkmsg.Message {
	return rawkmsg.Message{BootID: m.BootID, SequenceNumber: int(m.Sequence), Priority: m.Priority, Timestamp: metav1.NewTime(m.Timestamp.UTC()), Message: m.Body}
}
