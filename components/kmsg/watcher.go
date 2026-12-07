package kmsg

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/dsx-ai-factory/health-validation/collect/observation"

	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/log"
)

type watcher struct {
	messages <-chan rawkmsg.Message
	stop     func()
	started  atomic.Bool
}

// NewWatcher adapts a sensor subscription to GPUd's existing kernel watcher.
func NewWatcher(ctx context.Context, subscribe Observer, opts ...rawkmsg.OpOption) (rawkmsg.Watcher, error) {
	messages := make(chan rawkmsg.Message, 2048)
	closeMessages := sync.OnceFunc(func() { close(messages) })
	accept := rawkmsg.NewMessageFilter(opts...)
	stop, err := subscribe(ctx, func(ctx context.Context, batch *observation.ObservationBatch) {
		records, err := Messages(batch)
		if err != nil {
			log.Logger.Errorw("kernel observation conversion failed", "error", err)
		}
		for _, record := range records {
			if !accept(record) {
				continue
			}
			select {
			case messages <- record:
			case <-ctx.Done():
				return
			}
		}
	}, closeMessages)
	if err != nil {
		return nil, err
	}
	return &watcher{messages: messages, stop: sync.OnceFunc(func() { stop(); closeMessages() })}, nil
}

func (w *watcher) Watch() (<-chan rawkmsg.Message, error) {
	if !w.started.CompareAndSwap(false, true) {
		return nil, rawkmsg.ErrWatcherAlreadyStarted
	}
	return w.messages, nil
}

func (w *watcher) Close() error {
	w.stop()
	return nil
}
