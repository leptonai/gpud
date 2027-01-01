// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"context"
	"errors"
	"testing"
	"time"

	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

func TestKernelSensorDeliveryAndClose(t *testing.T) {
	var consume func(context.Context, rawkmsg.Message)
	stops := 0
	w, err := NewWatcher(t.Context(), func(_ context.Context, callback func(context.Context, rawkmsg.Message), _ func()) (func(), error) {
		consume = callback
		return func() { stops++ }, nil
	})
	require.NoError(t, err)
	require.Nil(t, consume, "an unstarted watcher must not subscribe")
	messages, err := w.Watch()
	require.NoError(t, err)
	_, err = w.Watch()
	require.ErrorIs(t, err, rawkmsg.ErrWatcherAlreadyStarted)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	at := time.Unix(1700000000, 0).UTC()
	const line = "nvidia-nvswitch0: SXid (PCI:0000:05:00.0): 28006, Non-fatal, Link 25"
	records := []kmsgsource.Message{
		{BootID: "boot", Sequence: 71, Timestamp: at, Priority: 3, Body: line},
		{BootID: "boot", Sequence: 72, Timestamp: at, Priority: 6, Body: "ordinary kernel record"},
	}
	for range 2 {
		for _, row := range records {
			consume(t.Context(), rawMessage(row))
		}
	}
	require.Len(t, messages, 2, "replayed observations must not duplicate queued events")
	first := <-messages
	assert.Equal(t, line, first.Message)
	assert.Equal(t, 71, first.SequenceNumber)
	assert.Equal(t, 3, first.Priority)
	assert.Equal(t, at, first.Timestamp.Time)

	assert.Equal(t, "ordinary kernel record", (<-messages).Message)
	require.NoError(t, w.Close())
	require.NoError(t, w.Close())
	assert.Equal(t, 1, stops)
	_, open := <-messages
	assert.False(t, open)
}

func TestKernelSensorSubscriptionFailure(t *testing.T) {
	failure := errors.New("cannot open kernel source")
	w, err := NewWatcher(t.Context(), func(context.Context, func(context.Context, rawkmsg.Message), func()) (func(), error) {
		return nil, failure
	})
	require.NoError(t, err)
	_, err = w.Watch()
	require.ErrorIs(t, err, failure)
	require.NoError(t, w.Close())
	_, err = w.Watch()
	require.ErrorIs(t, err, context.Canceled)
}

func TestKernelSensorCancellationUnblocksFullQueue(t *testing.T) {
	var consume func(context.Context, rawkmsg.Message)
	w, err := NewWatcher(t.Context(), func(_ context.Context, callback func(context.Context, rawkmsg.Message), _ func()) (func(), error) {
		consume = callback
		return func() {}, nil
	})
	require.NoError(t, err)
	require.Nil(t, consume, "an unstarted watcher must not subscribe")
	messages, err := w.Watch()
	require.NoError(t, err)
	records := make([]kmsgsource.Message, cap(messages)+1)
	for i := range records {
		records[i] = kmsgsource.Message{BootID: "boot", Sequence: int64(i), Timestamp: time.Unix(int64(1700000000+i*60), 0), Priority: 6, Body: "record"}
	}
	for _, row := range records[:cap(messages)] {
		consume(t.Context(), rawMessage(row))
	}
	require.Len(t, messages, cap(messages))
	last := rawMessage(records[cap(messages)])
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	go func() {
		consume(ctx, last)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled delivery blocked on a full component queue")
	}
	require.NoError(t, w.Close())
}

func TestCloseInterruptsPendingWatch(t *testing.T) {
	entered := make(chan struct{})
	w, err := NewWatcher(t.Context(), func(ctx context.Context, _ func(context.Context, rawkmsg.Message), _ func()) (func(), error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, err := w.Watch(); done <- err }()
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- w.Close() }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not cancel pending Watch")
	}
	require.NoError(t, <-closed)
}
