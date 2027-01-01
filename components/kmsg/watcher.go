// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"context"
	"sync"

	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

type watcher struct {
	ctx       context.Context
	cancel    context.CancelFunc
	subscribe Observer
	opts      []rawkmsg.OpOption
	mu        sync.Mutex
	stop      func()
	closed    bool
}

// NewWatcher creates a kernel watcher that subscribes when Watch starts.
func NewWatcher(ctx context.Context, subscribe Observer, opts ...rawkmsg.OpOption) (rawkmsg.Watcher, error) {
	ctx, cancel := context.WithCancel(ctx)
	return &watcher{ctx: ctx, cancel: cancel, subscribe: subscribe, opts: opts}, nil
}

func (w *watcher) Watch() (<-chan rawkmsg.Message, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, context.Canceled
	}
	if w.stop != nil {
		return nil, rawkmsg.ErrWatcherAlreadyStarted
	}
	messages := make(chan rawkmsg.Message, 2048)
	closeMessages := sync.OnceFunc(func() { close(messages) })
	accept := rawkmsg.NewMessageFilter(w.opts...)
	stop, err := w.subscribe(w.ctx, func(ctx context.Context, record rawkmsg.Message) {
		if accept(record) {
			select {
			case messages <- record:
			case <-ctx.Done():
			}
		}
	}, closeMessages)
	if err != nil {
		return nil, err
	}
	w.stop = func() { stop(); closeMessages() }
	return messages, nil
}

func (w *watcher) Close() error {
	// A late subscription may still be reading retained kernel history.
	w.cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed && w.stop != nil {
		w.stop()
	}
	w.closed = true
	return nil
}
