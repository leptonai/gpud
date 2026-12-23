package nvlink

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

func TestUpdateCurrentStateRestoresPostRxDetectFailureFromCurrentBoot(t *testing.T) {
	now := time.Date(2026, 7, 15, 3, 0, 0, 0, time.UTC)
	bootTime := now.Add(-24 * time.Hour)
	bucket := &memoryEventBucket{events: eventstore.Events{
		{Time: bootTime.Add(-time.Hour), Name: EventNamePostRxDetectFailure, Message: "old boot"},
		{Time: bootTime.Add(time.Hour), Name: EventNamePostRxDetectFailure, Message: postRxDetectFailureMessage + " (boot ID: boot-1)"},
	}}
	c := &component{
		ctx:             context.Background(),
		getTimeNowFunc:  func() time.Time { return now },
		getBootTimeFunc: func() time.Time { return bootTime },
		eventBucket:     bucket,
	}

	require.NoError(t, c.updateCurrentState())

	state := c.LastHealthStates()[0]
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	assert.Equal(t, postRxDetectFailureMessage, state.Reason)
	assert.Equal(t, bootTime.Add(time.Hour), state.Time.Time)
}

func TestUpdateCurrentStateIgnoresPreviousBoot(t *testing.T) {
	now := time.Date(2026, 7, 15, 3, 0, 0, 0, time.UTC)
	bootTime := now.Add(-24 * time.Hour)
	bucket := &memoryEventBucket{events: eventstore.Events{
		{Time: bootTime.Add(-time.Hour), Name: EventNamePostRxDetectFailure, Message: postRxDetectFailureMessage},
		{Time: bootTime.Add(time.Hour), Name: "unrelated-event", Message: "ignored"},
	}}
	c := &component{
		ctx:             context.Background(),
		getTimeNowFunc:  func() time.Time { return now },
		getBootTimeFunc: func() time.Time { return bootTime },
		eventBucket:     bucket,
	}

	require.NoError(t, c.updateCurrentState())
	assert.Equal(t, apiv1.HealthStateTypeHealthy, c.LastHealthStates()[0].Health)
}

func TestUpdateCurrentStateHandlesUnavailableState(t *testing.T) {
	now := time.Date(2026, 7, 15, 3, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		bucket   eventstore.Bucket
		bootTime time.Time
		wantErr  string
	}{
		{
			name:     "event bucket is disabled",
			bootTime: now.Add(-time.Hour),
		},
		{
			name:     "boot time is invalid",
			bucket:   &memoryEventBucket{},
			bootTime: time.Time{},
		},
		{
			name:     "boot time is in the future",
			bucket:   &memoryEventBucket{},
			bootTime: now.Add(time.Hour),
		},
		{
			name:     "event query fails",
			bucket:   &memoryEventBucket{getErr: errors.New("query failed")},
			bootTime: now.Add(-time.Hour),
			wantErr:  "query failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &component{
				ctx:             context.Background(),
				getTimeNowFunc:  func() time.Time { return now },
				getBootTimeFunc: func() time.Time { return tt.bootTime },
				eventBucket:     tt.bucket,
			}

			err := c.updateCurrentState()
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestBlockedNVMLCheckBecomesUnhealthyWithoutReplacement(t *testing.T) {
	now := time.Date(2026, 7, 15, 3, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(now.UnixNano())
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCheck := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseCheck()
	componentAny := MockNVLinkComponent(
		context.Background(),
		func() map[string]device.Device { return map[string]device.Device{"gpu-0": nil} },
		func(_ string, _ device.Device) (NVLink, error) {
			close(entered)
			<-release
			return NVLink{}, nil
		},
	)
	c := mustComponent(t, componentAny)
	c.getTimeNowFunc = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	done := make(chan struct{})
	go func() {
		_ = c.Check()
		close(done)
	}()
	<-entered
	clock.Store(now.Add(defaultCheckStaleAfter).UnixNano())

	state := c.LastHealthStates()[0]
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	assert.Contains(t, state.Reason, "has not completed")
	require.NotNil(t, state.SuggestedActions)
	assert.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, state.SuggestedActions.RepairActions)
	c.lastMu.RLock()
	assert.Len(t, c.checksInFlight, 1)
	c.lastMu.RUnlock()

	releaseCheck()
	<-done
	assert.Equal(t, apiv1.HealthStateTypeHealthy, c.LastHealthStates()[0].Health)
}

func TestRecordRackLinkEventPreservesExistingFailure(t *testing.T) {
	result := &checkResult{health: apiv1.HealthStateTypeUnhealthy, reason: "prior failure"}

	result.recordRackLinkEvent(true)

	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.health)
	assert.Equal(t, postRxDetectFailureMessage+"; prior failure", result.reason)
	assert.True(t, result.ExternalFabric)
	assert.NotNil(t, result.suggestedActions)
}

func TestFinishCheckErrorInvalidatesEvaluation(t *testing.T) {
	now := time.Date(2026, 7, 15, 3, 0, 0, 0, time.UTC)
	sentinel := errors.New("collection failed")
	result := &checkResult{ts: now.Add(-time.Minute), Evaluation: apiv1.Evaluated(), err: sentinel}
	c := &component{getTimeNowFunc: func() time.Time { return now }}
	c.beginCheck(result)
	require.Contains(t, c.checksInFlight, result)

	c.finishCheck(result)

	assert.Equal(t, apiv1.NotEvaluated(apiv1.NotEvaluatedCollection), result.Evaluation)
	assert.ErrorIs(t, result.err, sentinel)
	assert.Same(t, result, c.lastCheckResult)
	assert.Equal(t, now, c.lastCheckCompletedAt)
	assert.NotContains(t, c.checksInFlight, result)
}

func TestWatchdogTracksOnlyCurrentlyRunningChecks(t *testing.T) {
	now := time.Date(2026, 7, 15, 3, 0, 0, 0, time.UTC)
	c := &component{getTimeNowFunc: func() time.Time { return now }}
	completed := &checkResult{ts: now.Add(-3 * time.Minute), health: apiv1.HealthStateTypeHealthy}
	running := &checkResult{ts: now.Add(-time.Minute), health: apiv1.HealthStateTypeHealthy}
	c.beginCheck(completed)
	c.beginCheck(running)
	c.finishCheck(completed)

	assert.Equal(t, apiv1.HealthStateTypeHealthy, c.LastHealthStates()[0].Health)

	c.finishCheck(running)
}

func TestStaleCompletedHealthStateFailsAfterMonitoringStarts(t *testing.T) {
	now := time.Date(2026, 7, 15, 3, 0, 0, 0, time.UTC)
	c := &component{
		getTimeNowFunc: func() time.Time { return now },
		lastCheckResult: &checkResult{
			ts:     now.Add(-3 * time.Minute),
			health: apiv1.HealthStateTypeHealthy,
		},
		monitoringStartedAt:  now.Add(-4 * time.Minute),
		lastCheckCompletedAt: now.Add(-defaultCheckStaleAfter),
	}

	state := c.LastHealthStates()[0]
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	assert.Contains(t, state.Reason, "has not refreshed")
}

func TestHealthStateFailsWhenNoCheckCompletesAfterMonitoringStarts(t *testing.T) {
	now := time.Date(2026, 7, 15, 3, 0, 0, 0, time.UTC)
	c := &component{
		getTimeNowFunc:      func() time.Time { return now },
		monitoringStartedAt: now.Add(-defaultCheckStaleAfter),
	}

	state := c.LastHealthStates()[0]
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	assert.Contains(t, state.Reason, "has not refreshed")
}

func TestCheckDetectsAndDeduplicatesPostRxDetectFailureForOneShotScan(t *testing.T) {
	getNVLinkCalled := false
	c := mustComponent(t, MockNVLinkComponent(
		context.Background(),
		func() map[string]device.Device { return map[string]device.Device{"gpu-0": nil} },
		func(_ string, _ device.Device) (NVLink, error) {
			getNVLinkCalled = true
			return NVLink{}, nil
		},
	))
	baseTime := time.Date(2026, 2, 3, 3, 0, 0, 0, time.UTC)
	reportedKmsgs := []kmsg.Message{
		{Timestamp: metav1.NewTime(baseTime), Message: "[6619715.535712] NVRM: knvlinkUpdatePostRxDetectLinkMask_IMPL: Failed to update Rx Detect Link mask!"},
		{Timestamp: metav1.NewTime(baseTime.Add(18 * time.Microsecond)), Message: "[6619715.535730] NVRM: knvlinkDiscoverPostRxDetLinks_GH100: Getting peer0's postRxDetLinkMask failed!"},
		{Timestamp: metav1.NewTime(baseTime.Add(4*time.Second + 2771*time.Microsecond)), Message: "[6619719.538483] NVRM: knvlinkUpdatePostRxDetectLinkMask_IMPL: Failed to update Rx Detect Link mask!"},
		{Timestamp: metav1.NewTime(baseTime.Add(4*time.Second + 2787*time.Microsecond)), Message: "[6619719.538499] NVRM: knvlinkDiscoverPostRxDetLinks_GH100: Getting peer0's postRxDetLinkMask failed!"},
		{Timestamp: metav1.NewTime(baseTime.Add(8*time.Second + 3808*time.Microsecond)), Message: "[6619723.539520] NVRM: knvlinkUpdatePostRxDetectLinkMask_IMPL: Failed to update Rx Detect Link mask!"},
		{Timestamp: metav1.NewTime(baseTime.Add(8*time.Second + 3827*time.Microsecond)), Message: "[6619723.539539] NVRM: knvlinkDiscoverPostRxDetLinks_GH100: Getting peer0's postRxDetLinkMask failed!"},
	}
	for _, message := range reportedKmsgs {
		eventName, eventMessage := Match(message.Message)
		assert.Equal(t, EventNamePostRxDetectFailure, eventName, message.Message)
		assert.Equal(t, postRxDetectFailureMessage, eventMessage, message.Message)
	}
	c.readAllKmsg = func(context.Context) ([]kmsg.Message, error) {
		return reportedKmsgs, nil
	}

	result := c.Check()
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.HealthStateType())
	assert.Contains(t, result.Summary(), "scanned kmsg(s)")
	assert.Contains(t, result.Summary(), postRxDetectFailureMessage)
	assert.Equal(t, "matched 1 kmsg(s)", result.String())
	assert.False(t, getNVLinkCalled, "kmsg failure should short-circuit NVML probing")
	state := result.HealthStates()[0]
	require.NotNil(t, state.SuggestedActions)
	assert.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, state.SuggestedActions.RepairActions)

	reportedKmsgs = append(reportedKmsgs, kmsg.Message{
		Timestamp: metav1.NewTime(baseTime.Add(defaultKmsgEventDedupWindow)),
		Message:   "NVRM: knvlinkUpdatePostRxDetectLinkMask_IMPL: Failed to update Rx Detect Link mask!",
	})
	assert.Equal(t, "matched 2 kmsg(s)", c.Check().String(), "a later dedup window should report the failure again")
	c.readAllKmsg = func(context.Context) ([]kmsg.Message, error) {
		return reportedKmsgs, errors.New("partial read")
	}
	state = c.Check().HealthStates()[0]
	require.Contains(t, state.Error, "partial read")
	require.Contains(t, state.Reason, postRxDetectFailureMessage)
	require.NotNil(t, state.SuggestedActions)
	require.Contains(t, state.SuggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
}

func TestCheckHandlesOneShotKmsgReadResult(t *testing.T) {
	tests := []struct {
		name       string
		readAll    func(context.Context) ([]kmsg.Message, error)
		wantHealth apiv1.HealthStateType
		wantReason string
		wantString string
	}{
		{
			name: "read failure",
			readAll: func(context.Context) ([]kmsg.Message, error) {
				return nil, errors.New("read failed")
			},
			wantHealth: apiv1.HealthStateTypeUnhealthy,
			wantReason: "failed to read kmsg",
			wantString: "no data",
		},
		{
			name: "no matching message",
			readAll: func(context.Context) ([]kmsg.Message, error) {
				return []kmsg.Message{{Message: "unrelated kernel message"}}, nil
			},
			wantHealth: apiv1.HealthStateTypeHealthy,
			wantReason: reasonNoThresholdConfigured,
			wantString: "matched 0 kmsg(s)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := mustComponent(t, MockNVLinkComponent(
				context.Background(),
				func() map[string]device.Device { return map[string]device.Device{} },
				nil,
			))
			c.readAllKmsg = tt.readAll

			result := c.Check()
			assert.Equal(t, tt.wantHealth, result.HealthStateType())
			assert.Contains(t, result.Summary(), tt.wantReason)
			assert.Equal(t, tt.wantString, result.String())
		})
	}
}

func TestCheckPartialKmsgReadWithoutMatchingEvent(t *testing.T) {
	readErr := errors.New("partial kmsg read")
	getNVLinkCalled := false
	c := mustComponent(t, MockNVLinkComponent(
		context.Background(),
		func() map[string]device.Device { return map[string]device.Device{"gpu-0": nil} },
		func(_ string, _ device.Device) (NVLink, error) {
			getNVLinkCalled = true
			return NVLink{}, nil
		},
	))
	c.readAllKmsg = func(context.Context) ([]kmsg.Message, error) {
		return []kmsg.Message{{Message: "unrelated kernel message"}}, readErr
	}

	result := c.Check()
	assert.Equal(t, "matched 0 kmsg(s)", result.String())
	assert.Contains(t, result.HealthStates()[0].Error, readErr.Error())
	assert.False(t, getNVLinkCalled, "partial read should short-circuit NVML probing")
}

type memoryEventBucket struct {
	mu     sync.Mutex
	events eventstore.Events
	getErr error
	closed atomic.Bool
}

func (b *memoryEventBucket) Name() string { return Name }

func (b *memoryEventBucket) Insert(_ context.Context, event eventstore.Event) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, event)
	return nil
}

func (b *memoryEventBucket) Find(_ context.Context, _ eventstore.Event) (*eventstore.Event, error) {
	return nil, nil
}

func (b *memoryEventBucket) Get(_ context.Context, since time.Time) (eventstore.Events, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.getErr != nil {
		return nil, b.getErr
	}
	var events eventstore.Events
	for _, event := range b.events {
		if event.Time.After(since) {
			events = append(events, event)
		}
	}
	return events, nil
}

func (b *memoryEventBucket) Latest(_ context.Context) (*eventstore.Event, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.events) == 0 {
		return nil, nil
	}
	event := b.events[len(b.events)-1]
	return &event, nil
}

func (b *memoryEventBucket) Purge(_ context.Context, beforeTimestamp int64) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	kept := b.events[:0]
	for _, event := range b.events {
		if event.Time.Unix() >= beforeTimestamp {
			kept = append(kept, event)
		}
	}
	purged := len(b.events) - len(kept)
	b.events = kept
	return purged, nil
}

func (b *memoryEventBucket) Close() { b.closed.Store(true) }

var _ eventstore.Bucket = (*memoryEventBucket)(nil)

type memoryEventStore struct {
	bucket eventstore.Bucket
	err    error
}

func (s *memoryEventStore) Bucket(_ string, _ ...eventstore.OpOption) (eventstore.Bucket, error) {
	return s.bucket, s.err
}

var _ eventstore.Store = (*memoryEventStore)(nil)
