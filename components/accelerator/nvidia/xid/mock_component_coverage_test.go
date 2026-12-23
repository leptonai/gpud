package xid

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

type configurableNVML struct {
	*mockNVMLInstance
	nvmlExists  bool
	productName string
	initErr     error
}

func (m *configurableNVML) NVMLExists() bool    { return m.nvmlExists }
func (m *configurableNVML) ProductName() string { return m.productName }
func (m *configurableNVML) InitError() error    { return m.initErr }

func mustComponent(t *testing.T, comp components.Component) *component {
	t.Helper()

	c, ok := comp.(*component)
	require.True(t, ok)
	return c
}

func mustCheckResult(t *testing.T, result components.CheckResult) *checkResult {
	t.Helper()

	cr, ok := result.(*checkResult)
	require.True(t, ok)
	return cr
}

type stubEventBucket struct {
	getErr    error
	getEvents eventstore.Events
	insertErr error
	findErr   error
	findEvent *eventstore.Event
}

func (s *stubEventBucket) Name() string                                       { return "stub" }
func (s *stubEventBucket) Insert(_ context.Context, _ eventstore.Event) error { return s.insertErr }
func (s *stubEventBucket) Find(_ context.Context, _ eventstore.Event) (*eventstore.Event, error) {
	return s.findEvent, s.findErr
}
func (s *stubEventBucket) Get(_ context.Context, _ time.Time) (eventstore.Events, error) {
	return s.getEvents, s.getErr
}
func (s *stubEventBucket) Latest(_ context.Context) (*eventstore.Event, error) { return nil, nil }
func (s *stubEventBucket) Purge(_ context.Context, _ int64) (int, error) {
	return 0, nil
}
func (s *stubEventBucket) Close() {}

type retryEventBucket struct {
	*stubEventBucket
	firstErr error
	getCalls int
}

type refreshErrorBucket struct {
	eventstore.Bucket
	reads   chan struct{}
	inserts chan eventstore.Event
}

func (b *refreshErrorBucket) Get(_ context.Context, _ time.Time) (eventstore.Events, error) {
	select {
	case b.reads <- struct{}{}:
	default:
	}
	return nil, errors.New("refresh read failed")
}

func (b *refreshErrorBucket) Insert(ctx context.Context, event eventstore.Event) error {
	if err := b.Bucket.Insert(ctx, event); err != nil {
		return err
	}
	select {
	case b.inserts <- event:
	default:
	}
	return nil
}

func TestStartContinuesAfterStateRefreshError(t *testing.T) {
	for _, tc := range []struct {
		name             string
		period           time.Duration
		triggerWithEvent bool
	}{
		{name: "ticker refresh", period: 10 * time.Millisecond},
		{name: "extra event refresh", period: time.Hour, triggerWithEvent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestComponentWithNVSentinel(t, nil)
			underlying := c.eventBucket
			bucket := &refreshErrorBucket{
				Bucket:  underlying,
				reads:   make(chan struct{}, 1),
				inserts: make(chan eventstore.Event, 2),
			}
			c.eventBucket = bucket
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.start(nil, tc.period)
			}()
			t.Cleanup(func() {
				c.cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("event loop did not stop")
				}
			})

			sendEvent := func(event eventstore.Event) {
				t.Helper()
				select {
				case c.extraEventCh <- pendingEvent{event: &event}:
				case <-done:
					t.Fatalf("event loop stopped before accepting %q", event.Name)
				case <-time.After(5 * time.Second):
					t.Fatalf("timed out sending event %q", event.Name)
				}
			}

			now := time.Now().UTC()
			if tc.triggerWithEvent {
				first := eventstore.Event{Time: now, Name: "refresh-trigger", Message: "first event"}
				sendEvent(first)
				select {
				case inserted := <-bucket.inserts:
					require.Equal(t, first.Name, inserted.Name)
				case <-time.After(5 * time.Second):
					t.Fatal("first event was not inserted")
				}
			}
			select {
			case <-bucket.reads:
			case <-time.After(5 * time.Second):
				t.Fatal("state refresh did not read the bucket")
			}

			sentinel := eventstore.Event{Time: now, Name: "after-refresh-error", Message: "later event"}
			sendEvent(sentinel)
			select {
			case inserted := <-bucket.inserts:
				require.Equal(t, sentinel.Name, inserted.Name)
				require.Equal(t, sentinel.Message, inserted.Message)
			case <-time.After(5 * time.Second):
				t.Fatal("later event was not inserted after the refresh error")
			}
			events, err := underlying.Get(context.Background(), now.Add(-time.Hour))
			require.NoError(t, err)
			found := false
			for _, event := range events {
				if event.Name == sentinel.Name && event.Message == sentinel.Message {
					found = true
				}
			}
			assert.True(t, found, "later event must be persisted")
		})
	}
}

func (s *retryEventBucket) Get(ctx context.Context, since time.Time) (eventstore.Events, error) {
	s.getCalls++
	if s.getCalls == 1 {
		return nil, s.firstErr
	}
	return s.stubEventBucket.Get(ctx, since)
}

type stubEventStore struct {
	bucket eventstore.Bucket
	err    error
}

func (s *stubEventStore) Bucket(_ string, _ ...eventstore.OpOption) (eventstore.Bucket, error) {
	return s.bucket, s.err
}

type stubRebootStore struct {
	events eventstore.Events
	err    error
}

func (s *stubRebootStore) RecordReboot(_ context.Context) error { return nil }
func (s *stubRebootStore) GetRebootEvents(_ context.Context, _ time.Time) (eventstore.Events, error) {
	return s.events, s.err
}

type stubWatcher struct {
	watchErr error
	ch       chan kmsg.Message
	closeErr error
}

func (s *stubWatcher) Watch() (<-chan kmsg.Message, error) {
	if s.watchErr != nil {
		return nil, s.watchErr
	}
	if s.ch == nil {
		s.ch = make(chan kmsg.Message, 1)
	}
	return s.ch, nil
}

func (s *stubWatcher) Close() error { return s.closeErr }

func TestCheckResult_Coverage_WithMockey(t *testing.T) {
	var nilCR *checkResult
	assert.Equal(t, Name, nilCR.ComponentName())
	assert.Equal(t, apiv1.HealthStateType(""), nilCR.HealthStateType())
	hs := nilCR.HealthStates()
	require.Len(t, hs, 1)
	assert.Equal(t, Name, hs[0].Component)
	assert.Equal(t, "no data yet", hs[0].Reason)

	cr := &checkResult{
		ts:     time.Now().UTC(),
		err:    errors.New("test-error"),
		health: apiv1.HealthStateTypeUnhealthy,
		reason: "reason",
	}
	assert.Equal(t, Name, cr.ComponentName())
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.HealthStateType())
	hs2 := cr.HealthStates()
	require.Len(t, hs2, 1)
	assert.Equal(t, "test-error", hs2[0].Error)
	assert.Equal(t, "reason", hs2[0].Reason)
}

func TestNew_Branches_WithMockey(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mockey.PatchConvey("New returns event bucket error", t, func() {
		gpudInstance := &components.GPUdInstance{
			RootCtx:    ctx,
			EventStore: &stubEventStore{err: errors.New("bucket failed")},
		}
		comp, err := New(gpudInstance)
		require.Error(t, err)
		assert.Nil(t, comp)
		assert.Contains(t, err.Error(), "bucket failed")
	})

	mockey.PatchConvey("New returns watcher error when running as root", t, func() {
		mockey.Mock(os.Geteuid).To(func() int { return 0 }).Build()
		mockey.Mock(kmsg.NewWatcher).To(func(...kmsg.OpOption) (kmsg.Watcher, error) {
			return nil, errors.New("watcher failed")
		}).Build()

		gpudInstance := &components.GPUdInstance{
			RootCtx:    ctx,
			EventStore: &stubEventStore{bucket: &stubEventBucket{}},
		}
		comp, err := New(gpudInstance)
		require.Error(t, err)
		assert.Nil(t, comp)
		assert.Contains(t, err.Error(), "watcher failed")
	})
}

func TestComponent_Start_Events_Close_Coverage_WithMockey(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	t.Run("Start exits on context canceled update", func(t *testing.T) {
		c := &component{ctx: ctx}
		mockey.PatchConvey("start exits when update returns context.Canceled", t, func() {
			mockey.Mock((*component).updateCurrentState).To(func(_ *component) error {
				return context.Canceled
			}).Build()

			err := c.Start()
			require.NoError(t, err)
		})
	})

	t.Run("Start returns watcher watch error", func(t *testing.T) {
		c := &component{
			ctx:         ctx,
			kmsgWatcher: &stubWatcher{watchErr: errors.New("watch failed")},
		}
		mockey.PatchConvey("start returns watch error after successful state update", t, func() {
			mockey.Mock((*component).updateCurrentState).To(func(_ *component) error {
				return nil
			}).Build()

			err := c.Start()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "watch failed")
		})
	})

	t.Run("Events returns bucket get error", func(t *testing.T) {
		c := &component{
			eventBucket: &stubEventBucket{getErr: errors.New("get failed")},
			devices:     map[string]device.Device{},
		}
		events, err := c.Events(ctx, time.Now().Add(-time.Hour))
		require.Error(t, err)
		assert.Nil(t, events)
		assert.Contains(t, err.Error(), "get failed")
	})

	t.Run("Close handles watcher close error", func(t *testing.T) {
		c := &component{
			cancel:      func() {},
			kmsgWatcher: &stubWatcher{closeErr: errors.New("close failed")},
			eventBucket: &stubEventBucket{},
		}
		err := c.Close()
		require.NoError(t, err)
	})
}

func TestComponent_start_Branches_WithMockey(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	extraCh := make(chan pendingEvent, 2)
	kmsgCh := make(chan kmsg.Message, 2)

	c := &component{
		ctx:          ctx,
		extraEventCh: extraCh,
		eventBucket:  &stubEventBucket{insertErr: errors.New("insert failed")},
		nvmlInstance: &mockNVMLInstance{devices: map[string]device.Device{}},
		devices:      map[string]device.Device{},
	}

	mockey.PatchConvey("start handles nil extra events and non-xid messages", t, func() {
		mockey.Mock((*component).updateCurrentState).To(func(_ *component) error { return nil }).Build()

		done := make(chan struct{})
		go func() {
			c.start(kmsgCh, 5*time.Millisecond)
			close(done)
		}()

		extraCh <- pendingEvent{}
		extraCh <- pendingEvent{event: &eventstore.Event{Name: "test", Time: time.Now()}}
		kmsgCh <- kmsg.Message{
			Timestamp: metav1.Now(),
			Message:   "this is not an xid message",
		}
		time.Sleep(20 * time.Millisecond)
		cancel()

		select {
		case <-done:
		case <-time.After(1 * time.Second):
			t.Fatal("component.start did not exit on context cancel")
		}
	})
}

func TestComponent_UpdateCurrentState_RebootErrorBranch_WithMockey(t *testing.T) {
	now := time.Now().UTC()
	c := &component{
		ctx: context.Background(),
		rebootEventStore: &stubRebootStore{
			err: errors.New("reboot events failed"),
		},
		eventBucket: &stubEventBucket{
			getEvents: eventstore.Events{
				{
					Time:    now,
					Name:    EventNameErrorXid,
					Type:    string(apiv1.EventTypeWarning),
					Message: "warn",
				},
			},
		},
		getTimeNowFunc: func() time.Time { return now },
		getThresholdFunc: func() Thresholds {
			return Thresholds{}
		},
		devices: map[string]device.Device{},
	}

	err := c.updateCurrentState()
	require.NoError(t, err)
	states := c.LastHealthStates()
	require.Len(t, states, 1)
	assert.Contains(t, states[0].Error, "failed to get reboot events")
}

func TestCheck_EarlyBranches_WithMockey(t *testing.T) {
	now := time.Now().UTC()
	newNVML := func(exists bool, product string, initErr error) *configurableNVML {
		return &configurableNVML{
			mockNVMLInstance: &mockNVMLInstance{
				devices: map[string]device.Device{},
			},
			nvmlExists:  exists,
			productName: product,
			initErr:     initErr,
		}
	}

	t.Run("nvml not loaded", func(t *testing.T) {
		c := &component{
			ctx:          context.Background(),
			nvmlInstance: newNVML(false, "GPU", nil),
			getTimeNowFunc: func() time.Time {
				return now
			},
		}
		cr := mustCheckResult(t, c.Check())
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)
		assert.Contains(t, cr.reason, "NVML library is not loaded")
	})

	t.Run("nvml init error", func(t *testing.T) {
		c := &component{
			ctx:          context.Background(),
			nvmlInstance: newNVML(true, "GPU", errors.New("init failed")),
			getTimeNowFunc: func() time.Time {
				return now
			},
		}
		cr := mustCheckResult(t, c.Check())
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.health)
		assert.Contains(t, cr.reason, "NVML initialization error")
		require.NotNil(t, cr.suggestedActions)
		assert.Contains(t, cr.suggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
	})

	t.Run("missing product name", func(t *testing.T) {
		c := &component{
			ctx:          context.Background(),
			nvmlInstance: newNVML(true, "", nil),
			getTimeNowFunc: func() time.Time {
				return now
			},
		}
		cr := mustCheckResult(t, c.Check())
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)
		assert.Contains(t, cr.reason, "missing product name")
	})

	t.Run("read kmsg with no xid match", func(t *testing.T) {
		c := &component{
			ctx:          context.Background(),
			nvmlInstance: newNVML(true, "GPU", nil),
			readAllKmsg: func(context.Context) ([]kmsg.Message, error) {
				return []kmsg.Message{
					{
						Timestamp: metav1.Now(),
						Message:   "this line has no xid content",
					},
				}, nil
			},
			getTimeNowFunc: func() time.Time {
				return now
			},
		}
		cr := mustCheckResult(t, c.Check())
		assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)
		assert.Equal(t, "matched 0 xid errors from 1 kmsg(s)", cr.reason)
	})
}

func TestStart_RetryContextDoneBranch_WithMockey(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	c := &component{ctx: ctx}

	mockey.PatchConvey("start retries until context is canceled", t, func() {
		mockey.Mock((*component).updateCurrentState).To(func(_ *component) error {
			return errors.New("retry state")
		}).Build()

		errCh := make(chan error, 1)
		go func() {
			errCh <- c.Start()
		}()

		time.Sleep(30 * time.Millisecond)
		cancel()

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("Start did not exit after context cancellation")
		}
	})
}

func TestStart_RetriesBucketReadFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	readErr := errors.New("transient bucket read failure")
	watchErr := errors.New("watch failed after retry")
	bucket := &retryEventBucket{stubEventBucket: &stubEventBucket{}, firstErr: readErr}
	c := &component{
		ctx:              ctx,
		eventBucket:      bucket,
		rebootEventStore: &stubRebootStore{},
		getTimeNowFunc:   time.Now,
		kmsgWatcher:      &stubWatcher{watchErr: watchErr},
	}

	err := c.Start()
	require.ErrorIs(t, err, watchErr)
	assert.NotErrorIs(t, err, readErr)
	assert.Equal(t, 2, bucket.getCalls)
}

func TestStart_KmsgEventBranches_WithMockey(t *testing.T) {
	run := func(t *testing.T, c *component, msg kmsg.Message) {
		t.Helper()

		kmsgCh := make(chan kmsg.Message, 1)
		done := make(chan struct{})
		go func() {
			c.start(kmsgCh, time.Hour)
			close(done)
		}()

		kmsgCh <- msg
		time.Sleep(40 * time.Millisecond)
		c.cancel()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("component.start did not exit")
		}
	}

	xidMsg := kmsg.Message{
		Timestamp: metav1.Now(),
		Message:   "NVRM: Xid (PCI:0000:01:00): 31, pid=123",
	}

	t.Run("find error branch", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := &component{
			ctx:          ctx,
			cancel:       cancel,
			nvmlInstance: createMockNVMLInstance(),
			devices:      map[string]device.Device{},
			eventBucket: &stubEventBucket{
				findErr: errors.New("find failed"),
			},
			extraEventCh: make(chan pendingEvent, 1),
		}
		run(t, c, xidMsg)
	})

	t.Run("same event branch", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := &component{
			ctx:          ctx,
			cancel:       cancel,
			nvmlInstance: createMockNVMLInstance(),
			devices:      map[string]device.Device{},
			eventBucket: &stubEventBucket{
				findEvent: &eventstore.Event{Name: EventNameErrorXid},
			},
			extraEventCh: make(chan pendingEvent, 1),
		}
		run(t, c, xidMsg)
	})

	t.Run("insert error branch", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := &component{
			ctx:          ctx,
			cancel:       cancel,
			nvmlInstance: createMockNVMLInstance(),
			devices:      map[string]device.Device{},
			eventBucket: &stubEventBucket{
				insertErr: errors.New("insert failed"),
			},
			extraEventCh: make(chan pendingEvent, 1),
		}
		run(t, c, xidMsg)
	})

	t.Run("post-insert state update error branch", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := &component{
			ctx:          ctx,
			cancel:       cancel,
			nvmlInstance: createMockNVMLInstance(),
			devices:      map[string]device.Device{},
			eventBucket:  &stubEventBucket{},
			extraEventCh: make(chan pendingEvent, 1),
		}

		mockey.PatchConvey("updateCurrentState returns error after insert", t, func() {
			mockey.Mock((*component).updateCurrentState).To(func(_ *component) error {
				return errors.New("update failed")
			}).Build()
			run(t, c, xidMsg)
		})
	})
}

func TestNew_ReadAllKmsgSetOnLinuxRoot_WithMockey(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("this branch is only reachable on linux")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mockey.PatchConvey("new sets readAllKmsg when running as root on linux", t, func() {
		mockey.Mock(os.Geteuid).To(func() int { return 0 }).Build()
		wantMessages := []kmsg.Message{{Message: "distinctive kernel message"}}
		wantErr := errors.New("reader failed")
		var gotCtx context.Context
		var gotOptions []kmsg.OpOption
		mockey.Mock(kmsg.ReadAllWithOptions).To(func(ctx context.Context, opts ...kmsg.OpOption) ([]kmsg.Message, error) {
			gotCtx = ctx
			gotOptions = opts
			return wantMessages, wantErr
		}).Build()

		comp, err := New(&components.GPUdInstance{
			RootCtx: ctx,
		})
		require.NoError(t, err)
		require.NotNil(t, comp)

		c := mustComponent(t, comp)
		defer func() { assert.NoError(t, c.Close()) }()
		require.NotNil(t, c.readAllKmsg)
		messages, readErr := c.readAllKmsg(ctx)
		assert.Same(t, ctx, gotCtx)
		assert.Len(t, gotOptions, 1)
		assert.Equal(t, wantMessages, messages)
		assert.Same(t, wantErr, readErr)
	})
}

type purgeErrorBucket struct {
	*stubEventBucket
	err      error
	calls    int
	cutoff   int64
	getCalls int
}

func (b *purgeErrorBucket) Purge(_ context.Context, cutoff int64) (int, error) {
	b.calls++
	b.cutoff = cutoff
	return 0, b.err
}

func (b *purgeErrorBucket) Get(ctx context.Context, since time.Time) (eventstore.Events, error) {
	b.getCalls++
	return b.stubEventBucket.Get(ctx, since)
}

func TestSetHealthy_PurgeError(t *testing.T) {
	now := time.Unix(1700000000, 123).UTC()
	wantErr := errors.New("purge failed")
	bucket := &purgeErrorBucket{stubEventBucket: &stubEventBucket{}, err: wantErr}
	c := &component{
		ctx: context.Background(), eventBucket: bucket,
		rebootEventStore: &stubRebootStore{}, getTimeNowFunc: func() time.Time { return now },
	}

	err := c.SetHealthy()
	require.ErrorIs(t, err, wantErr)
	assert.Equal(t, 1, bucket.calls)
	assert.Equal(t, now.Unix(), bucket.cutoff)
	assert.Zero(t, bucket.getCalls, "state refresh must not query the bucket")
}

func TestSetHealthy_RefreshError(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	wantErr := errors.New("bucket read failed")
	c := &component{
		ctx: context.Background(), eventBucket: &stubEventBucket{getErr: wantErr},
		rebootEventStore: &stubRebootStore{}, getTimeNowFunc: func() time.Time { return now },
	}

	err := c.SetHealthy()
	require.ErrorIs(t, err, wantErr)
	assert.Equal(t, apiv1.NotEvaluated(apiv1.NotEvaluatedCollection), c.currState.Evaluation)
}
