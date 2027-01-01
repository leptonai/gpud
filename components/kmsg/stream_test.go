// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
	"github.com/stretchr/testify/require"

	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/log"
)

func captureStreamLog(t *testing.T) (string, func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stream.log")
	cfg := log.DefaultLoggerConfig()
	cfg.OutputPaths = []string{path}
	old := log.Logger
	log.Logger = log.CreateLoggerWithConfig(cfg)
	return path, func() { log.Logger = old }
}

func TestIncrementalBurstSlowConsumerAndLateJoin(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("live delivery and snapshot catch-up", t, func() {
		logFile, restoreLogger := captureStreamLog(t)
		defer restoreLogger()
		const count = kmsgsource.DefaultStreamCapacity + 100
		caughtUp := make(chan struct{})
		finished := make(chan struct{})
		next := make(chan struct{})
		closed := make(chan struct{})
		row := func(i int) kmsgsource.Message { return kernelTestRecord(int64(i), fmt.Sprint(i)) }
		mockey.Mock(kmsgsource.OpenFollower).Return(&kmsgsource.Follower{}, nil).Build()
		mockey.Mock((*kmsgsource.Follower).Follow).To(func(_ *kmsgsource.Follower, emit func(kmsgsource.Message), report func(error)) error {
			for i := range count {
				if i == kmsgsource.DefaultStreamCapacity {
					<-caughtUp
				}
				emit(row(i))
			}
			report(syscall.EPIPE)
			close(finished)
			select {
			case <-next:
				emit(row(count))
				emit(row(count + 2))
			case <-closed:
				return nil
			}
			<-closed
			return nil
		}).Build()
		mockey.Mock((*kmsgsource.Follower).Close).To(func(*kmsgsource.Follower) error { close(closed); return nil }).Build()
		mockey.Mock(kmsgsource.ReadAll).Return([]kmsgsource.Message{row(count - 1), row(count)}, nil).Build()
		s := New(t.Context())
		got := make(chan int, count+2)
		consume := func(out chan<- int) func(context.Context, rawkmsg.Message) {
			return func(ctx context.Context, batch rawkmsg.Message) {
				select {
				case out <- batch.SequenceNumber:
				case <-ctx.Done():
				}
			}
		}
		stop, err := s.Subscribe(t.Context(), consume(got), nil)
		require.NoError(t, err)
		t.Cleanup(stop)
		read := func(in <-chan int, want int) {
			t.Helper()
			select {
			case n := <-in:
				require.Equal(t, want, n)
			case <-time.After(3 * time.Second):
				t.Fatalf("missing %d", want)
			}
		}
		for i := range count {
			read(got, i)
			if i == kmsgsource.DefaultStreamCapacity-1 {
				close(caughtUp)
			}
		}
		<-finished
		// Cancel from the first replay callback while another retained row is waiting.
		replayCtx, cancelReplay := context.WithCancel(t.Context())
		defer cancelReplay()
		replayDone := make(chan struct{})
		var replayed []int64
		stopReplay, err := s.Subscribe(replayCtx, func(_ context.Context, batch rawkmsg.Message) {
			replayed = append(replayed, int64(batch.SequenceNumber))
			cancelReplay()
		}, func() { close(replayDone) })
		require.NoError(t, err)
		select {
		case <-replayDone:
		case <-time.After(3 * time.Second):
			t.Fatal("canceled replay did not stop")
		}
		stopReplay()
		require.Equal(t, []int64{count - 1}, replayed)

		late := make(chan int, 4)
		stopLate, err := s.Subscribe(t.Context(), consume(late), nil)
		require.NoError(t, err)
		t.Cleanup(stopLate)
		read(late, count-1)
		read(late, count)
		close(next)
		read(got, count)
		read(got, count+2)
		read(late, count+2)
		stopLate()
		stop()
		data, err := os.ReadFile(logFile)
		require.NoError(t, err)
		require.Contains(t, string(data), "kernel records lost to a kernel ring overrun")
		require.Contains(t, string(data), "kernel sequence gap for subscriber")
	})
}

func TestFollowerCancellationAndCompletion(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("cancel interrupts delivery and waits for completion", t, func() {
		ctx, cancel := context.WithCancel(t.Context())
		closed := make(chan struct{})
		entered := make(chan struct{})
		resume := make(chan struct{})
		var completions atomic.Int32
		mockey.Mock(kmsgsource.OpenFollower).Return(&kmsgsource.Follower{}, nil).Build()
		mockey.Mock((*kmsgsource.Follower).Follow).To(func(_ *kmsgsource.Follower, emit func(kmsgsource.Message), _ func(error)) error {
			emit(kernelTestRecord(0, "event"))
			<-closed
			return io.EOF
		}).Build()
		mockey.Mock((*kmsgsource.Follower).Close).To(func(*kmsgsource.Follower) error { close(closed); return io.ErrClosedPipe }).Build()
		s := New(ctx)
		stop, err := s.Subscribe(t.Context(), func(ctx context.Context, _ rawkmsg.Message) { close(entered); <-ctx.Done() }, func() { completions.Add(1); <-resume })
		require.NoError(t, err)
		<-entered
		cancel()
		<-closed
		finished := make(chan struct{})
		go func() { stop(); close(finished) }()
		select {
		case <-finished:
			t.Fatal("stop raced completion")
		case <-time.After(10 * time.Millisecond):
		}
		close(resume)
		<-finished
		require.EqualValues(t, 1, completions.Load())
		_, err = s.Subscribe(t.Context(), nil, nil)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestOpenFollowerFailure(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("open failure leaves stream reusable", t, func() {
		failure := errors.New("cannot open")
		mockey.Mock(kmsgsource.OpenFollower).Return(nil, failure).Build()
		s := New(t.Context())
		stop, err := s.Subscribe(t.Context(), nil, nil)
		require.ErrorIs(t, err, failure)
		require.Nil(t, stop)
		require.Nil(t, s.active)
	})
}

func TestLateJoinSnapshotErrors(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	row := kernelTestRecord(12, "retained")
	for _, tc := range []struct {
		name    string
		rows    []kmsgsource.Message
		err     error
		cancel  bool
		wantErr error
	}{
		{"read failure", nil, syscall.EIO, false, syscall.EIO},
		{"empty after overrun", nil, syscall.EPIPE, false, nil},
		{"partial snapshot", []kmsgsource.Message{row}, syscall.EIO, false, nil},
		{"canceled partial snapshot", []kmsgsource.Message{row}, syscall.EIO, true, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockey.PatchConvey(tc.name, t, func() {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				mockey.Mock(kmsgsource.ReadAll).To(func(context.Context) ([]kmsgsource.Message, error) {
					if tc.cancel {
						cancel()
					}
					return tc.rows, tc.err
				}).Build()
				s := New(t.Context())
				peer := &subscriber{}
				r := &liveReader{subs: []*subscriber{peer}}
				s.active = r
				sub := &subscriber{}
				_, replay, tail, err := s.register(ctx, sub)
				require.ErrorIs(t, err, tc.wantErr)
				if tc.wantErr != nil {
					require.Equal(t, []*subscriber{peer}, r.subs)
					return
				}
				require.Equal(t, []*subscriber{peer, sub}, r.subs)
				require.Len(t, replay, len(tc.rows))
				if len(tc.rows) == 0 {
					require.Nil(t, tail)
				} else {
					require.Equal(t, &recordID{bootID: row.BootID, sequence: row.Sequence}, tail)
				}
			})
		})
	}
}

func TestSubscriberDrainsRecordsWhenFollowerEnds(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("the final records are delivered before completion", t, func() {
		const count = 64
		started := make(chan struct{})
		sourceClosed := make(chan struct{})
		mockey.Mock(kmsgsource.OpenFollower).Return(&kmsgsource.Follower{}, nil).Build()
		mockey.Mock((*kmsgsource.Follower).Follow).To(func(_ *kmsgsource.Follower, emit func(kmsgsource.Message), _ func(error)) error {
			for i := range count {
				emit(kernelTestRecord(int64(i), "event"))
				if i == 0 {
					<-started
				}
			}
			return io.EOF
		}).Build()
		mockey.Mock((*kmsgsource.Follower).Close).To(func(*kmsgsource.Follower) error { close(sourceClosed); return nil }).Build()
		s := New(t.Context())
		done := make(chan struct{})
		var received []int64
		stop, err := s.Subscribe(t.Context(), func(ctx context.Context, batch rawkmsg.Message) {
			if len(received) == 0 {
				close(started)
				select {
				case <-sourceClosed:
				case <-ctx.Done():
					return
				}
			}
			received = append(received, int64(batch.SequenceNumber))
		}, func() { close(done) })
		require.NoError(t, err)
		defer stop()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("follower completion timed out")
		}
		require.Len(t, received, count)
		for i, seq := range received {
			require.Equal(t, int64(i), seq)
		}
	})
}

func TestSubscribeRejectsCanceledContextAndUnsupportedPath(t *testing.T) {
	s := New(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.Subscribe(ctx, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	_, _, _, err = s.register(ctx, &subscriber{})
	require.ErrorIs(t, err, context.Canceled)
	t.Setenv("KMSG_FILE_PATH", "/tmp/unsupported-kmsg")
	_, err = s.Subscribe(t.Context(), nil, nil)
	require.ErrorContains(t, err, "unsupported")
	require.Nil(t, s.active)
}

// The stream converts each line once, independently of subscriber count.
func BenchmarkIncrementalKernelRecord(b *testing.B) {
	record := kernelTestRecord(4097, "ordinary kernel message")
	b.ReportAllocs()
	for b.Loop() {
		m := rawMessage(record)
		if m.SequenceNumber != 4097 {
			b.Fatal(m)
		}
	}
}

func TestSlowSubscriberCannotStopPeersOrBlockShutdown(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("one idle and one draining subscriber", t, func() {
		logFile, restoreLogger := captureStreamLog(t)
		defer restoreLogger()
		feed := make(chan kmsgsource.Message)
		mockey.Mock(kmsgsource.ReadAll).Return([]kmsgsource.Message(nil), nil).Build()
		closed := make(chan struct{})
		mockey.Mock(kmsgsource.OpenFollower).Return(&kmsgsource.Follower{}, nil).Build()
		mockey.Mock((*kmsgsource.Follower).Follow).To(func(_ *kmsgsource.Follower, emit func(kmsgsource.Message), _ func(error)) error {
			for {
				select {
				case record := <-feed:
					emit(record)
				case <-closed:
					return nil
				}
			}
		}).Build()
		mockey.Mock((*kmsgsource.Follower).Close).To(func(*kmsgsource.Follower) error { close(closed); return nil }).Build()
		s := New(t.Context())
		entered := make(chan struct{})
		resume := make(chan struct{})
		retained := make(chan int, kmsgsource.DefaultStreamCapacity)
		stopSlow, err := s.Subscribe(t.Context(), func(ctx context.Context, r rawkmsg.Message) {
			if r.SequenceNumber == 0 {
				close(entered)
				select {
				case <-resume:
				case <-ctx.Done():
				}
				return
			}
			retained <- r.SequenceNumber
		}, nil)
		require.NoError(t, err)
		defer stopSlow()
		got := make(chan int, 1)
		stopFast, err := s.Subscribe(t.Context(), func(ctx context.Context, r rawkmsg.Message) {
			select {
			case got <- r.SequenceNumber:
			case <-ctx.Done():
			}
		}, nil)
		require.NoError(t, err)
		defer stopFast()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for i := range kmsgsource.DefaultStreamCapacity + 3 {
			select {
			case feed <- kernelTestRecord(int64(i), "record"):
			case <-timer.C:
				t.Fatal("slow subscriber stalled the follower")
			}
			select {
			case seq := <-got:
				require.Equal(t, i, seq)
			case <-timer.C:
				t.Fatal("slow subscriber stalled its peer")
			}
			if i == 0 {
				<-entered
			}
		}
		close(resume)
		for want := 3; want < kmsgsource.DefaultStreamCapacity+3; want++ {
			select {
			case seq := <-retained:
				require.Equal(t, want, seq)
			case <-timer.C:
				t.Fatalf("missing retained record %d", want)
			}
		}
		stopSlow()
		data, err := os.ReadFile(logFile)
		require.NoError(t, err)
		require.Contains(t, string(data), "kernel subscriber queue overrun")
	})
}

func TestSnapshotCoversQueueEvictions(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("evicted live copies do not count as lost records", t, func() {
		path, restoreLogger := captureStreamLog(t)
		defer restoreLogger()
		const size = kmsgsource.DefaultStreamCapacity + 200
		rows := make([]kmsgsource.Message, size+1)
		for i := range rows {
			rows[i] = kernelTestRecord(int64(i), "event")
		}
		snapshotStarted := make(chan struct{})
		sent := make(chan struct{})
		closed := make(chan struct{})
		consumed := make(chan struct{})
		mockey.Mock(kmsgsource.OpenFollower).Return(&kmsgsource.Follower{}, nil).Build()
		mockey.Mock((*kmsgsource.Follower).Close).To(func(*kmsgsource.Follower) error { close(closed); return nil }).Build()
		mockey.Mock((*kmsgsource.Follower).Follow).To(func(_ *kmsgsource.Follower, emit func(kmsgsource.Message), _ func(error)) error {
			select {
			case <-snapshotStarted:
			case <-closed:
				return nil
			}
			for _, row := range rows {
				emit(row)
				select {
				case <-consumed:
				case <-closed:
					return nil
				}
			}
			close(sent)
			<-closed
			return nil
		}).Build()
		mockey.Mock(kmsgsource.ReadAll).To(func(ctx context.Context) ([]kmsgsource.Message, error) {
			close(snapshotStarted)
			select {
			case <-sent:
				return rows[:size], nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}).Build()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		s := New(ctx)
		stopFast, err := s.Subscribe(ctx, func(ctx context.Context, _ rawkmsg.Message) {
			select {
			case consumed <- struct{}{}:
			case <-ctx.Done():
			}
		}, nil)
		require.NoError(t, err)
		defer stopFast()
		got := make(chan int, len(rows))
		stopLate, err := s.Subscribe(ctx, func(_ context.Context, record rawkmsg.Message) { got <- record.SequenceNumber }, nil)
		require.NoError(t, err)
		defer stopLate()
		for i := range rows {
			select {
			case seq := <-got:
				require.Equal(t, i, seq)
			case <-ctx.Done():
				t.Fatalf("missing record %d", i)
			}
		}
		stopLate()
		stopFast()
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NotContains(t, string(data), "kernel subscriber queue overrun")
		require.NotContains(t, string(data), "kernel sequence gap")
	})
}
