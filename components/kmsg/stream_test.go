package kmsg

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

type kernelFixture struct {
	mu      sync.Mutex
	records []kmsgsource.Message
	err     error
	reads   atomic.Int32
	closes  atomic.Int32
}

func (s *kernelFixture) read(context.Context) ([]kmsgsource.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads.Add(1)
	return append([]kmsgsource.Message(nil), s.records...), s.err
}
func (s *kernelFixture) instance(t *testing.T) *Stream {
	t.Helper()
	sensor, err := newStreamSensor(s.read)
	require.NoError(t, err)
	return &Stream{ctx: t.Context(), cycle: &sensorCycle{sensor: sensor, close: func() error { s.closes.Add(1); return nil }}}
}
func receiveKernel(t *testing.T, ch <-chan rawkmsg.Message) rawkmsg.Message {
	t.Helper()
	select {
	case record := <-ch:
		return record
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for component observation")
		return rawkmsg.Message{}
	}
}
func kernelConsumer(t *testing.T, ch chan<- rawkmsg.Message) func(context.Context, *observation.ObservationBatch) {
	return func(ctx context.Context, batch *observation.ObservationBatch) {
		records, err := Messages(batch)
		assert.NoError(t, err)
		for _, r := range records {
			select {
			case ch <- r:
			case <-ctx.Done():
				return
			}
		}
	}
}

func TestSubscribeIndependentComponents(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	source := &kernelFixture{records: []kmsgsource.Message{kernelTestRecord(0, "same"), kernelTestRecord(1, "same")}}
	g := source.instance(t)
	slow, fast := make(chan rawkmsg.Message, 1), make(chan rawkmsg.Message, 8)
	stopSlow, err := g.Subscribe(t.Context(), kernelConsumer(t, slow), nil)
	require.NoError(t, err)
	t.Cleanup(stopSlow)
	stopFast, err := g.Subscribe(t.Context(), kernelConsumer(t, fast), nil)
	require.NoError(t, err)
	t.Cleanup(stopFast)
	// Content dedup belongs to component policy: collection preserves both bodies.
	assert.Equal(t, 0, receiveKernel(t, fast).SequenceNumber)
	assert.Equal(t, 1, receiveKernel(t, fast).SequenceNumber)
	require.Eventually(t, func() bool { return len(slow) == 1 }, 5*time.Second, time.Millisecond)
	source.mu.Lock()
	source.records = append(source.records, kernelTestRecord(2, "new"))
	source.mu.Unlock()
	assert.Equal(t, 2, receiveKernel(t, fast).SequenceNumber)
	// The slow callback is blocked on delivery; cancellation must release it.
	done := make(chan struct{})
	go func() { stopSlow(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop blocked on component delivery")
	}
	assert.Zero(t, source.closes.Load())
	late := make(chan rawkmsg.Message, 8)
	stopLate, err := g.Subscribe(t.Context(), kernelConsumer(t, late), nil)
	require.NoError(t, err)
	t.Cleanup(stopLate)
	for i := range 3 {
		assert.Equal(t, i, receiveKernel(t, late).SequenceNumber)
	}
	stopFast()
	assert.Zero(t, source.closes.Load())
	stopLate()
	assert.EqualValues(t, 1, source.closes.Load())
	stopLate()
	assert.EqualValues(t, 1, source.closes.Load())
	require.Nil(t, g.cycle)
}

func TestSubscribeSharesPartialFailures(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	source := &kernelFixture{records: []kmsgsource.Message{kernelTestRecord(9, "retained")}, err: errors.New("read failed")}
	g := source.instance(t)
	// Block the first callback until both subscriptions have acquired the source.
	release := make(chan struct{})
	received := make(chan rawkmsg.Message, 2)
	consume := func(ctx context.Context, batch *observation.ObservationBatch) {
		select {
		case <-release:
		case <-ctx.Done():
			return
		}
		records, err := Messages(batch)
		assert.ErrorContains(t, err, "read failed")
		if assert.Len(t, records, 1) {
			received <- records[0]
		}
	}
	stop1, err := g.Subscribe(t.Context(), consume, nil)
	require.NoError(t, err)
	t.Cleanup(stop1)
	stop2, err := g.Subscribe(t.Context(), consume, nil)
	require.NoError(t, err)
	t.Cleanup(stop2)
	close(release)
	for range 2 {
		assert.Equal(t, "retained", receiveKernel(t, received).Message)
	}
	stop1()
	stop2()
	assert.EqualValues(t, 1, source.reads.Load())
	assert.EqualValues(t, 1, source.closes.Load())
	require.Nil(t, g.cycle)
}

func TestKernelSensorSerializesMeasurement(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	source := &kernelFixture{records: []kmsgsource.Message{kernelTestRecord(1, "shared")}}
	g := source.instance(t)
	_, err := g.cycle.measure(t.Context())
	require.NoError(t, err)
	g.cycle.next = time.Now().Add(time.Hour)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			batch, err := g.cycle.measure(t.Context())
			assert.NoError(t, err)
			assert.Len(t, batch.Observations, 2)
		})
	}
	wg.Wait()
	assert.EqualValues(t, 1, source.reads.Load())
}

func TestSubscribeOpenFailureAndCancellation(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("source errors leave no active subscription", t, func() {
		failure := errors.New("cannot open kernel stream")
		mockey.Mock(kmsgsource.NewStream).To(func(int) (*kmsgsource.Stream, error) { return nil, failure }).Build()
		g := New(t.Context())
		stop, err := g.Subscribe(t.Context(), nil, nil)
		require.ErrorIs(t, err, failure)
		assert.Nil(t, stop)
		assert.Zero(t, g.users)
		assert.Nil(t, g.cycle)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = g.Subscribe(ctx, nil, nil)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestFreshKernelObservationsPreservesPairsAndBootIdentity(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	source := &kernelFixture{records: []kmsgsource.Message{kernelTestRecord(0, "first"), kernelTestRecord(1, "next")}}
	sensor, err := newSensor(source.read)
	require.NoError(t, err)
	batch, err := Measure(t.Context(), sensor)
	require.NoError(t, err)
	seen := make(map[string]int64)
	first := freshKernelObservations(batch, seen)
	assert.Len(t, first.Observations, len(batch.Observations))
	assert.Empty(t, freshKernelObservations(batch, seen).Observations)
	next := kernelTestRecord(0, "new boot")
	next.BootID = "boot-b"
	source.records = []kmsgsource.Message{next}
	batch, err = Measure(t.Context(), sensor)
	require.NoError(t, err)
	assert.NotEmpty(t, freshKernelObservations(batch, seen).Observations)
}

func TestSubscribeContinuesAfterOverrun(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	source := &kernelFixture{records: []kmsgsource.Message{kernelTestRecord(4, "retained")}, err: syscall.EPIPE}
	g := source.instance(t)
	first, second := make(chan rawkmsg.Message, 8), make(chan rawkmsg.Message, 8)
	stop1, err := g.Subscribe(t.Context(), kernelConsumer(t, first), nil)
	require.NoError(t, err)
	t.Cleanup(stop1)
	stop2, err := g.Subscribe(t.Context(), kernelConsumer(t, second), nil)
	require.NoError(t, err)
	t.Cleanup(stop2)
	assert.Equal(t, 4, receiveKernel(t, first).SequenceNumber)
	assert.Equal(t, 4, receiveKernel(t, second).SequenceNumber)
	// The library retains EPIPE for every reader, including on subsequent reads.
	source.mu.Lock()
	source.records = append(source.records, kernelTestRecord(5, "NVRM: Xid (PCI:0000:01:00): 79, GPU has fallen off the bus"))
	source.mu.Unlock()
	assert.Equal(t, 5, receiveKernel(t, first).SequenceNumber)
	assert.Equal(t, 5, receiveKernel(t, second).SequenceNumber)
	assert.Zero(t, source.closes.Load())
	// Multiple polls of the sticky error must not replay records.
	reads := source.reads.Load()
	require.Eventually(t, func() bool { return source.reads.Load() >= reads+2 }, 5*time.Second, time.Millisecond)
	assert.Empty(t, first)
	assert.Empty(t, second)
	stop1()
	assert.Zero(t, source.closes.Load())
	source.mu.Lock()
	source.records = append(source.records, kernelTestRecord(6, "after peer stopped"))
	source.mu.Unlock()
	assert.Equal(t, 6, receiveKernel(t, second).SequenceNumber)
	stop2()
	assert.EqualValues(t, 1, source.closes.Load())
}

func TestKernelOverrunDoesNotHideTerminalOrParseFailure(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	for _, failure := range []error{errors.Join(syscall.EPIPE, syscall.EIO), errors.Join(syscall.EPIPE, io.EOF), errors.Join(syscall.EPIPE, kmsgsource.ErrMalformedRecord)} {
		source := &kernelFixture{records: []kmsgsource.Message{kernelTestRecord(4, "retained")}, err: syscall.EPIPE}
		g := source.instance(t)
		_, err := g.cycle.measure(t.Context())
		require.NoError(t, err)
		source.err = failure
		g.cycle.next = time.Time{}
		batch, err := g.cycle.measure(t.Context())
		require.Error(t, err)
		records, err := Messages(batch)
		require.Error(t, err)
		require.Len(t, records, 1, "terminal failure must retain partial records")
		reads := source.reads.Load()
		g.cycle.next = time.Time{}
		_, err = g.cycle.measure(t.Context())
		require.Error(t, err)
		assert.Equal(t, reads, source.reads.Load(), "terminal failure must stop collection")
	}
	source := &kernelFixture{records: []kmsgsource.Message{{Body: "missing kernel identity"}}, err: syscall.EPIPE}
	_, err := source.instance(t).cycle.measure(t.Context())
	require.Error(t, err, "invalid source records must not be hidden by EPIPE")
}

func TestMalformedXidDoesNotStopOtherKernelConsumers(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	source := &kernelFixture{records: []kmsgsource.Message{kernelTestRecord(4, "NVRM: Xid (PCI:0000:01:00): invalid")}}
	g := source.instance(t)
	batch, err := g.cycle.measure(t.Context())
	require.NoError(t, err)
	records, err := Messages(batch)
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Len(t, batch.Observations, 2, "the shared sensor emits only raw message and priority")
	assert.Equal(t, source.records[0].Body, records[0].Message, "component parsing must not alter shared records")
	source.records = append(source.records, kernelTestRecord(5, "other component event"))
	g.cycle.next = time.Time{}
	batch, err = g.cycle.measure(t.Context())
	require.NoError(t, err)
	records, err = Messages(batch)
	require.NoError(t, err)
	require.Len(t, records, 2)
}

func TestSubscribeWaitsForCompletionCallback(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	source := &kernelFixture{records: []kmsgsource.Message{kernelTestRecord(1, "last record")}}
	stream := source.instance(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	consuming := make(chan struct{})
	completed := make(chan struct{})
	release := make(chan struct{})
	var completions atomic.Int32
	stop, err := stream.Subscribe(ctx, func(ctx context.Context, _ *observation.ObservationBatch) {
		close(consuming)
		<-ctx.Done()
	}, func() {
		completions.Add(1)
		close(completed)
		<-release
	})
	require.NoError(t, err)
	// Unblock completion before cleanup waits on the subscription.
	t.Cleanup(stop)
	t.Cleanup(func() { close(release) })
	select {
	case <-consuming:
	case <-time.After(time.Second):
		t.Fatal("subscription never delivered")
	}
	cancel()
	select {
	case <-completed:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not notify the component")
	}
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stop returned before the completion callback")
	case <-time.After(20 * time.Millisecond):
	}
	assert.EqualValues(t, 1, completions.Load())
	assert.EqualValues(t, 1, source.closes.Load())
}

func TestStreamOwnerCancelsBlockedSubscriber(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	root, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := &kernelFixture{records: []kmsgsource.Message{kernelTestRecord(1, "record")}}
	stream := source.instance(t)
	stream.ctx = root
	entered, done := make(chan struct{}), make(chan struct{})
	stop, err := stream.Subscribe(t.Context(), func(ctx context.Context, _ *observation.ObservationBatch) {
		close(entered)
		<-ctx.Done()
	}, func() { close(done) })
	require.NoError(t, err)
	t.Cleanup(stop)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber never received a record")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon shutdown left a subscriber blocked")
	}
	require.EqualValues(t, 1, source.closes.Load())
	_, err = stream.Subscribe(t.Context(), nil, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestUnchangedOverrunWindowIsReusable(t *testing.T) {
	source := &kernelFixture{records: []kmsgsource.Message{kernelTestRecord(1, "retained")}}
	cycle := source.instance(t).cycle
	first, err := cycle.measure(t.Context())
	require.NoError(t, err)
	require.Len(t, first.Observations, 2)
	source.err = syscall.EPIPE
	cycle.next = time.Time{}
	unchanged, err := cycle.measure(t.Context())
	require.NoError(t, err)
	require.True(t, cycle.overrunReported)
	require.Same(t, first, unchanged)
	source.err = errors.Join(syscall.EPIPE, io.EOF)
	cycle.next = time.Time{}
	last, err := cycle.measure(t.Context())
	require.Error(t, err)
	messages, err := Messages(last)
	require.Error(t, err)
	require.Len(t, messages, 1)
	require.Equal(t, "retained", messages[0].Message)
}
