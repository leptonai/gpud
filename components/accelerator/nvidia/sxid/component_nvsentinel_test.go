package sxid

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/eventstore"
	pkghost "github.com/leptonai/gpud/pkg/host"
	"github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/nvsentinel"
	"github.com/leptonai/gpud/pkg/nvsentinel/nvsentineltest"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func newNVSentinelSXidEvent(sxid string) nvsentinel.HealthEvent {
	return nvsentinel.HealthEvent{
		Agent:          "syslog-health-monitor",
		ComponentClass: "GPU", // NVSentinel labels its SXid syslog check "GPU"
		CheckName:      "SysLogsSXIDError",
		IsFatal:        true,
		Message:        "SXid " + sxid + " detected",
		Action:         nvsentinel.RecommendedActionRestartBM,
		ErrorCodes:     []string{sxid},
		Entities: []nvsentinel.Entity{
			{Type: "NVSWITCH", Value: "3"},
			{Type: "PCI", Value: "0000:05:00.0"},
			{Type: "NVLINK", Value: "32"},
		},
		NodeName:           "node-1",
		ID:                 "nvs-event-1",
		GeneratedTimestamp: time.Now().UTC(),
	}
}

func newTestComponentWithNVSentinel(t *testing.T, src nvsentinel.Source) *component {
	t.Helper()

	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)

	store, err := eventstore.New(dbRW, dbRO, GetLookbackPeriod())
	require.NoError(t, err)

	gpudInstance := &components.GPUdInstance{
		RootCtx:                    ctx,
		EventStore:                 store,
		RebootEventStore:           pkghost.NewRebootEventStore(store),
		NVSentinel:                 src,
		NVSentinelEventDedupWindow: 2 * time.Minute,
	}

	comp, err := New(gpudInstance)
	require.NoError(t, err)
	t.Cleanup(func() { _ = comp.Close() })

	c, ok := comp.(*component)
	require.True(t, ok)
	return c
}

type closedSubscriptionSource struct {
	*nvsentineltest.FakeSource
	ch <-chan nvsentinel.HealthEvent
}

func (s *closedSubscriptionSource) Subscribe() (<-chan nvsentinel.HealthEvent, func()) {
	return s.ch, func() {}
}

func TestNVSentinelSXidClosedSubscription(t *testing.T) {
	ev := newNVSentinelSXidEvent("12028")
	ch := make(chan nvsentinel.HealthEvent, 1)
	ch <- ev
	close(ch)
	src := &closedSubscriptionSource{FakeSource: nvsentineltest.NewFakeSource(), ch: ch}
	c := newTestComponentWithNVSentinel(t, src)

	var pending pendingEvent
	select {
	case pending = <-c.extraEventCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the buffered event")
	}
	require.NotNil(t, pending.event)
	require.NotNil(t, pending.nvsEvent)
	assert.Equal(t, ev, *pending.nvsEvent)
	assert.Equal(t, ev.ID, pending.event.ExtraInfo[EventKeyNVSentinelEventID])
	var detail sxidErrorEventDetail
	require.NoError(t, json.Unmarshal([]byte(pending.event.ExtraInfo[EventKeyErrorSXidData]), &detail))
	assert.Equal(t, uint64(12028), detail.SXid)
	assert.Equal(t, dataSourceNVSentinel, detail.DataSource)

	select {
	case extra := <-c.extraEventCh:
		t.Fatalf("unexpected additional event after subscription closed: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestMatchNVSentinelSXid(t *testing.T) {
	c := &component{}

	// The SXid syslog check matches by check name.
	num, _, switchPCI, ok := c.matchNVSentinelSXid(newNVSentinelSXidEvent("12028"))
	assert.True(t, ok)
	assert.Equal(t, 12028, num)
	assert.Equal(t, "0000:05:00.0", switchPCI)

	// The NVSWITCH component class also identifies SXid data points.
	ev := newNVSentinelSXidEvent("12028")
	ev.CheckName = "CustomSwitchCheck"
	ev.ComponentClass = "NVSWITCH"
	_, _, _, ok = c.matchNVSentinelSXid(ev)
	assert.True(t, ok)

	// The plain Xid check belongs to the xid component.
	ev = newNVSentinelSXidEvent("79")
	ev.CheckName = "SysLogsXIDError"
	ev.ComponentClass = "GPU"
	_, _, _, ok = c.matchNVSentinelSXid(ev)
	assert.False(t, ok)

	// A non-numeric error code carries no SXid data point.
	ev = newNVSentinelSXidEvent("not-a-number")
	_, _, _, ok = c.matchNVSentinelSXid(ev)
	assert.False(t, ok)
}

func TestNVSentinelSXidEventInserted(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	src.Send(newNVSentinelSXidEvent("12028"))

	ctx := context.Background()
	require.Eventually(t, func() bool {
		events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
		return err == nil && len(events) == 1
	}, 10*time.Second, 50*time.Millisecond)

	events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, events, 1)

	stored := events[0]
	assert.Equal(t, EventNameErrorSXid, stored.Name)
	assert.Equal(t, string(apiv1.EventTypeFatal), stored.Type)
	assert.Equal(t, "nvs-event-1", stored.ExtraInfo[EventKeyNVSentinelEventID])
	// The switch PCI identity is persisted for the stored-twin check.
	assert.Equal(t, "0000:05:00.0", stored.ExtraInfo[EventKeyNVSentinelSwitchPCI])

	var detail sxidErrorEventDetail
	require.NoError(t, json.Unmarshal([]byte(stored.ExtraInfo[EventKeyErrorSXidData]), &detail))
	assert.Equal(t, dataSourceNVSentinel, detail.DataSource)
	assert.Equal(t, uint64(12028), detail.SXid)
	// The NVSentinel recommended action wins over the catalog action.
	require.NotNil(t, detail.SuggestedActionsByGPUd)
	assert.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, detail.SuggestedActionsByGPUd.RepairActions)
}

func TestNVSentinelSXidTwinLookupFailureQueuesEvent(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	getCalled := make(chan struct{}, 1)
	c := &component{
		ctx:            context.Background(),
		eventBucket:    &mockEventBucket{getError: errors.New("lookup failed"), getCalled: getCalled},
		extraEventCh:   make(chan pendingEvent, 1),
		nvsSource:      src,
		nvsDedupWindow: 2 * time.Minute,
	}
	ev := newNVSentinelSXidEvent("12028")
	ev.Entities[1].Value = " PCI:0000:05:00.0 "

	c.onNVSentinelEvent(ev)

	require.Len(t, getCalled, 1)
	require.Len(t, c.extraEventCh, 1)
	pending := <-c.extraEventCh
	require.NotNil(t, pending.event)
	require.NotNil(t, pending.nvsEvent)
	assert.Equal(t, ev, *pending.nvsEvent)
	assert.Equal(t, EventNameErrorSXid, pending.event.Name)
	assert.Equal(t, string(apiv1.EventTypeFatal), pending.event.Type)
	assert.Equal(t, ev.ID, pending.event.ExtraInfo[EventKeyNVSentinelEventID])
	assert.Equal(t, "0000:05:00.0", pending.event.ExtraInfo[EventKeyNVSentinelSwitchPCI])

	var detail sxidErrorEventDetail
	require.NoError(t, json.Unmarshal([]byte(pending.event.ExtraInfo[EventKeyErrorSXidData]), &detail))
	assert.Equal(t, uint64(12028), detail.SXid)
	assert.Equal(t, dataSourceNVSentinel, detail.DataSource)
	assert.False(t, src.Covers(time.Hour, func(nvsentinel.HealthEvent) bool { return true }))
}

func TestNVSentinelSXidCancelledBeforeQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := nvsentineltest.NewFakeSource()
	getCalled := make(chan struct{}, 1)
	c := &component{
		ctx:            ctx,
		eventBucket:    &mockEventBucket{getCalled: getCalled},
		extraEventCh:   make(chan pendingEvent),
		nvsSource:      src,
		nvsDedupWindow: 2 * time.Minute,
	}

	c.onNVSentinelEvent(newNVSentinelSXidEvent("12028"))

	require.Len(t, getCalled, 1)
	select {
	case <-c.extraEventCh:
		t.Fatal("unexpected queued event after cancellation")
	default:
	}
	assert.False(t, src.Covers(time.Hour, func(nvsentinel.HealthEvent) bool { return true }))
}

func TestNVSentinelSXidKmsgSuppressedWhenCovered(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	// NVSentinel reports the incident first; the kmsg twin is suppressed.
	src.Send(newNVSentinelSXidEvent("12028"))

	ctx := context.Background()
	require.Eventually(t, func() bool {
		events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
		return err == nil && len(events) == 1
	}, 10*time.Second, 50*time.Millisecond)

	kmsgCh <- kmsg.Message{
		Timestamp: metav1.Now(),
		Message:   "nvidia-nvswitch3: SXid (PCI:0000:05:00.0): 12028, Non-fatal, Link 32 egress non-posted PRIV error (First)",
	}

	// The kmsg copy must not appear; only the NVSentinel copy stays stored.
	time.Sleep(time.Second)
	events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Len(t, events, 1)
}

func TestNVSentinelSXidKmsgKeptWithoutNVSentinel(t *testing.T) {
	// No NVSentinel source: the component behaves exactly as before.
	c := newTestComponentWithNVSentinel(t, nil)

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	kmsgCh <- kmsg.Message{
		Timestamp: metav1.Now(),
		Message:   "nvidia-nvswitch3: SXid (PCI:0000:05:00.0): 12028, Non-fatal, Link 32 egress non-posted PRIV error (First)",
	}

	ctx := context.Background()
	require.Eventually(t, func() bool {
		events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
		return err == nil && len(events) == 1
	}, 10*time.Second, 50*time.Millisecond)
}
func TestHasStoredSXidTwinJSONFormat(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	now := time.Now().UTC()
	payload := sxidErrorEventDetail{
		Time:       metav1.NewTime(now),
		DataSource: "gpud",
		DeviceUUID: "GPU-abc",
		SXid:       12028,
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)

	// The NVSentinel copy persists the switch PCI address under the
	// nvsentinel_switch_pci key; the GPU UUID is operator context only.
	require.NoError(t, c.eventBucket.Insert(context.Background(), eventstore.Event{
		Time: now,
		Name: EventNameErrorSXid,
		ExtraInfo: map[string]string{
			EventKeyErrorSXidData:       string(raw),
			EventKeyDeviceUUID:          "GPU-abc",
			EventKeyNVSentinelSwitchPCI: "0000:05:00.0",
		},
	}))

	// Same SXid on the same switch: twin found.
	assert.True(t, c.hasStoredSXidTwin(12028, "0000:05:00.0", now))

	// Different SXid: no twin.
	assert.False(t, c.hasStoredSXidTwin(12029, "0000:05:00.0", now))

	// Same SXid on a different switch: no twin — a distinct incident even
	// though both switches map to the same stored GPU UUID.
	assert.False(t, c.hasStoredSXidTwin(12028, "0000:07:00.0", now))

	// Empty switch PCI on the query: still a twin (the PCI comparison is
	// skipped when either side is empty — both detectors read the same
	// kernel report).
	assert.True(t, c.hasStoredSXidTwin(12028, "", now))
}

func TestHasStoredSXidTwinLegacyFormat(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	now := time.Now().UTC()
	// Legacy format stores the SXid number as a plain string in
	// EventKeyErrorSXidData and the switch PCI address ("PCI:...") in the
	// device_uuid key.
	require.NoError(t, c.eventBucket.Insert(context.Background(), eventstore.Event{
		Time: now,
		Name: EventNameErrorSXid,
		ExtraInfo: map[string]string{
			EventKeyErrorSXidData: "12028",
			EventKeyDeviceUUID:    "PCI:0000:05:00.0",
		},
	}))

	// The same switch, with or without the "PCI:" prefix: twin found.
	assert.True(t, c.hasStoredSXidTwin(12028, "0000:05:00.0", now))
	assert.True(t, c.hasStoredSXidTwin(12028, "PCI:0000:05:00.0", now))

	// The same SXid on a different switch: no twin.
	assert.False(t, c.hasStoredSXidTwin(12028, "0000:07:00.0", now))

	// Different SXid: no twin.
	assert.False(t, c.hasStoredSXidTwin(12029, "0000:05:00.0", now))

	// Empty switch PCI on the query: number-only fallback twin.
	assert.True(t, c.hasStoredSXidTwin(12028, "", now))
	assert.False(t, c.hasStoredSXidTwin(12029, "", now))
}

func TestHasStoredSXidTwinDifferentEventName(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	now := time.Now().UTC()
	// An event with a different name does not count as a twin.
	require.NoError(t, c.eventBucket.Insert(context.Background(), eventstore.Event{
		Time: now,
		Name: "some-other-event",
		ExtraInfo: map[string]string{
			EventKeyErrorSXidData: "12028",
		},
	}))

	assert.False(t, c.hasStoredSXidTwin(12028, "", now))
}

func TestHasStoredSXidTwinOutsideWindow(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	// An event far in the past is outside the dedup window.
	old := time.Now().UTC().Add(-3 * time.Hour)
	require.NoError(t, c.eventBucket.Insert(context.Background(), eventstore.Event{
		Time: old,
		Name: EventNameErrorSXid,
		ExtraInfo: map[string]string{
			EventKeyErrorSXidData: "12028",
		},
	}))

	assert.False(t, c.hasStoredSXidTwin(12028, "", time.Now().UTC()))
}

func TestHasStoredSXidTwinCorruptPayload(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	now := time.Now().UTC()
	// A corrupt JSON payload that is also not a plain number is skipped.
	require.NoError(t, c.eventBucket.Insert(context.Background(), eventstore.Event{
		Time: now,
		Name: EventNameErrorSXid,
		ExtraInfo: map[string]string{
			EventKeyErrorSXidData: "not-json-not-number",
		},
	}))

	assert.False(t, c.hasStoredSXidTwin(12028, "", now))
}

func TestNVSentinelSXidNonFatalEvent(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	ev := newNVSentinelSXidEvent("12028")
	ev.IsFatal = false
	src.Send(ev)

	ctx := context.Background()
	require.Eventually(t, func() bool {
		events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
		return err == nil && len(events) == 1
	}, 10*time.Second, 50*time.Millisecond)

	events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, events, 1)
	// Non-fatal events are stored as Critical, not Fatal.
	assert.Equal(t, string(apiv1.EventTypeCritical), events[0].Type)
}
func TestNVSentinelSXidNonMatchingEvent(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	// An Xid event (not SXid) is not matched by the sxid component.
	ev := newNVSentinelSXidEvent("79")
	ev.CheckName = "SysLogsXIDError"
	ev.ComponentClass = "GPU"
	src.Send(ev)

	time.Sleep(500 * time.Millisecond)
	events, err := c.eventBucket.Get(context.Background(), time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Empty(t, events)
}

func TestNVSentinelSXidEventBucketNil(t *testing.T) {
	// When eventBucket is nil, onNVSentinelEvent returns early without panic.
	c := &component{ctx: context.Background()}
	c.onNVSentinelEvent(newNVSentinelSXidEvent("12028"))
	// No panic, no crash.
}

func TestNVSentinelSXidCoversNilSource(t *testing.T) {
	// nvsentinelCoversSXid returns false when source is nil.
	c := &component{}
	assert.False(t, c.nvsentinelCoversSXid(nil))
}

func TestNVSentinelSXidCoversNilError(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)
	// nvsentinelCoversSXid returns false when sxidErr is nil.
	assert.False(t, c.nvsentinelCoversSXid(nil))
}
func TestNVSentinelSXidCoversMatchingEvent(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	// Report coverage for an SXid event the way a persisting component does.
	src.RecordCoverage(newNVSentinelSXidEvent("12028"))

	// The Covers check should find the matching event.
	sxidErr := &Error{SXid: 12028}
	assert.True(t, c.nvsentinelCoversSXid(sxidErr))

	// A different SXid number does not cover.
	sxidErr2 := &Error{SXid: 12029}
	assert.False(t, c.nvsentinelCoversSXid(sxidErr2))
}

func TestNVSentinelSXidEventSkippedWhenGPUdTwinStored(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	// GPUd's kmsg detection stores its copy first.
	kmsgCh <- kmsg.Message{
		Timestamp: metav1.Now(),
		Message:   "nvidia-nvswitch3: SXid (PCI:0000:05:00.0): 12028, Non-fatal, Link 32 egress non-posted PRIV error (First)",
	}

	ctx := context.Background()
	require.Eventually(t, func() bool {
		events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
		return err == nil && len(events) == 1
	}, 10*time.Second, 50*time.Millisecond)

	// The NVSentinel copy of the same incident is skipped.
	src.Send(newNVSentinelSXidEvent("12028"))
	time.Sleep(time.Second)

	events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Len(t, events, 1)
}

// TestNVSentinelSXidTwinCheckUsesSwitchPCI is a regression test for the
// stored-twin check: two NVSwitches reporting the same SXid are distinct
// incidents even when both NVSentinel events name the same GPU UUID. The
// second event must be stored, not skipped as a twin — skipping it would
// also record NVSentinel coverage for a data point that was never
// persisted, suppressing the second switch's native kmsg report.
func TestNVSentinelSXidTwinCheckUsesSwitchPCI(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	// Both switches report the same SXid and map to the same GPU; only
	// their PCI addresses differ.
	eventFor := func(pci string, id string) nvsentinel.HealthEvent {
		ev := newNVSentinelSXidEvent("12028")
		ev.ID = id
		ev.Entities = []nvsentinel.Entity{
			{Type: "GPU_UUID", Value: "GPU-shared"},
			{Type: "PCI", Value: pci},
		}
		return ev
	}

	src.Send(eventFor("0000:05:00.0", "nvs-event-switch-1"))
	src.Send(eventFor("0000:07:00.0", "nvs-event-switch-2"))

	ctx := context.Background()
	require.Eventually(t, func() bool {
		events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
		return err == nil && len(events) == 2
	}, 10*time.Second, 50*time.Millisecond)

	events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, events, 2)
	byID := map[string]eventstore.Event{}
	for _, e := range events {
		byID[e.ExtraInfo[EventKeyNVSentinelEventID]] = e
	}
	assert.Equal(t, "0000:05:00.0", byID["nvs-event-switch-1"].ExtraInfo[EventKeyNVSentinelSwitchPCI])
	assert.Equal(t, "0000:07:00.0", byID["nvs-event-switch-2"].ExtraInfo[EventKeyNVSentinelSwitchPCI])
}

// TestNVSentinelSXidTwinSameSwitchPCIStillSkips is the companion case: a
// redelivered NVSentinel event for the same switch stays a twin and is not
// stored twice.
func TestNVSentinelSXidTwinSameSwitchPCIStillSkips(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	src.Send(newNVSentinelSXidEvent("12028"))

	ctx := context.Background()
	require.Eventually(t, func() bool {
		events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
		return err == nil && len(events) == 1
	}, 10*time.Second, 50*time.Millisecond)

	// The platform connector retries the same event (new event ID, same
	// switch PCI): the stored copy is a twin, so the retry is skipped.
	dup := newNVSentinelSXidEvent("12028")
	dup.ID = "nvs-event-retry"
	src.Send(dup)
	time.Sleep(time.Second)

	events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Len(t, events, 1)
}

func TestNVSentinelSXidWatchNilSource(t *testing.T) {
	// watchNVSentinel with nil source returns immediately without panic.
	c := &component{ctx: context.Background()}
	c.watchNVSentinel()
}

func TestNVSentinelSXidDefaultDedupWindowFallback(t *testing.T) {
	// When NVSentinelEventDedupWindow is 0, the component falls back to
	// nvsentinel.DefaultEventDedupWindow.
	ctx := context.Background()
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	t.Cleanup(cleanup)

	store, err := eventstore.New(dbRW, dbRO, GetLookbackPeriod())
	require.NoError(t, err)

	src := nvsentineltest.NewFakeSource()
	gpudInstance := &components.GPUdInstance{
		RootCtx:                    ctx,
		EventStore:                 store,
		RebootEventStore:           pkghost.NewRebootEventStore(store),
		NVSentinel:                 src,
		NVSentinelEventDedupWindow: 0, // zero triggers the default fallback
	}

	comp, err := New(gpudInstance)
	require.NoError(t, err)
	t.Cleanup(func() { _ = comp.Close() })

	c, ok := comp.(*component)
	require.True(t, ok)
	assert.Equal(t, nvsentinel.DefaultEventDedupWindow, c.nvsDedupWindow)
}
func TestNVSentinelSXidHealthyEventSkipped(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	ev := newNVSentinelSXidEvent("12028")
	ev.IsFatal = false
	ev.IsHealthy = true
	src.Send(ev)

	// Healthy events are logged and skipped, never stored.
	time.Sleep(500 * time.Millisecond)
	events, err := c.eventBucket.Get(context.Background(), time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Empty(t, events)
}

func TestNVSentinelSXidCoversWithNonMatchingEventInSource(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	// An event that does not match the SXid predicate at all (wrong check name).
	ev := newNVSentinelSXidEvent("12028")
	ev.CheckName = "SysLogsXIDError"
	ev.ComponentClass = "GPU"
	src.RecordCoverage(ev)

	assert.False(t, c.nvsentinelCoversSXid(&Error{SXid: 12028}))
}

func TestHasStoredSXidTwinSkipsFutureEvents(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	now := time.Now().UTC()
	// An event timestamped in the future (beyond the dedup window) is not a twin.
	require.NoError(t, c.eventBucket.Insert(context.Background(), eventstore.Event{
		Time: now.Add(3 * time.Hour),
		Name: EventNameErrorSXid,
		ExtraInfo: map[string]string{
			EventKeyErrorSXidData: "12028",
		},
	}))

	assert.False(t, c.hasStoredSXidTwin(12028, "", now))
}

func TestNewNVSentinelWithoutEventStore(t *testing.T) {
	// NVSentinel set but EventStore nil: eventBucket is nil so the NVSentinel
	// wiring is skipped entirely.
	src := nvsentineltest.NewFakeSource()
	gpudInstance := &components.GPUdInstance{
		RootCtx:    context.Background(),
		NVSentinel: src,
	}

	comp, err := New(gpudInstance)
	require.NoError(t, err)
	t.Cleanup(func() { _ = comp.Close() })

	c, ok := comp.(*component)
	require.True(t, ok)
	assert.Nil(t, c.nvsSource)
}

// TestNVSentinelSXidEventsProcessedWithoutKmsgWatcher is a regression test for
// the Start gating: NVSentinel events must be stored even when the kmsg
// watcher is absent (non-root or /dev/kmsg unavailable). NVSentinel's syslog
// monitor may be the only kmsg reader on the node, so the event loop must run
// with just the NVSentinel source. Previously Start only ran the loop when
// kmsgWatcher was non-nil, silently dropping NVSentinel events into
// extraEventCh.
func TestNVSentinelSXidEventsProcessedWithoutKmsgWatcher(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	// No kmsgWatcher (zero value): this is the non-root / no-kmsg case.
	require.Nil(t, c.kmsgWatcher)
	require.NoError(t, c.Start())

	src.Send(newNVSentinelSXidEvent("12028"))

	ctx := context.Background()
	require.Eventually(t, func() bool {
		events, err := c.eventBucket.Get(ctx, time.Now().Add(-time.Hour))
		return err == nil && len(events) == 1
	}, 10*time.Second, 50*time.Millisecond)
}

func TestNormalizePCIAddress(t *testing.T) {
	assert.Equal(t, "0000:05:00.0", normalizePCIAddress("PCI:0000:05:00.0"))
	assert.Equal(t, "0000:05:00.0", normalizePCIAddress("0000:05:00.0"))
	assert.Equal(t, "0000:05:00.0", normalizePCIAddress("pci:0000:05:00.0"))
	assert.Equal(t, "0000:05:00.0", normalizePCIAddress("  PCI:0000:05:00.0  "))
	assert.Equal(t, "", normalizePCIAddress(""))
}

func TestNVSentinelSXidCoversCorrelatesPCI(t *testing.T) {
	// On a multi-switch node the SXid number alone does not identify the
	// incident: two NVSwitches can emit the same code within the dedup
	// window. Coverage correlates the switch PCI address.
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	// NVSentinel persisted an SXid 12028 from the switch at 0000:05:00.0.
	src.RecordCoverage(newNVSentinelSXidEvent("12028"))

	// Same switch (the native report carries the "PCI:" prefix): covered.
	assert.True(t, c.nvsentinelCoversSXid(&Error{SXid: 12028, DeviceUUID: "PCI:0000:05:00.0"}))
	// Same code on a different switch: NOT covered — a distinct incident.
	assert.False(t, c.nvsentinelCoversSXid(&Error{SXid: 12028, DeviceUUID: "PCI:0000:07:00.0"}))
	// A different code on the same switch: not covered.
	assert.False(t, c.nvsentinelCoversSXid(&Error{SXid: 12029, DeviceUUID: "PCI:0000:05:00.0"}))
	// A native report without a PCI address falls back to the
	// number-only match: both detectors read the same kernel report.
	assert.True(t, c.nvsentinelCoversSXid(&Error{SXid: 12028}))
}

func TestNVSentinelSXidCoversPCIFallbackWhenEventLacksPCI(t *testing.T) {
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	// An NVSentinel event without a PCI entity: number-only fallback.
	ev := newNVSentinelSXidEvent("12028")
	ev.Entities = nil
	src.RecordCoverage(ev)

	assert.True(t, c.nvsentinelCoversSXid(&Error{SXid: 12028, DeviceUUID: "PCI:0000:05:00.0"}))
	assert.False(t, c.nvsentinelCoversSXid(&Error{SXid: 12029, DeviceUUID: "PCI:0000:05:00.0"}))
}

func TestNVSentinelSXidHealthyEventDoesNotCover(t *testing.T) {
	// Regression: a healthy event stores no data point, so it must never
	// enter the coverage index and suppress a later native incident.
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	ev := newNVSentinelSXidEvent("12028")
	ev.IsFatal = false
	ev.IsHealthy = true
	src.Send(ev)

	// Give the forwarder a chance to process (and skip) the event.
	time.Sleep(500 * time.Millisecond)

	assert.False(t, c.nvsentinelCoversSXid(&Error{SXid: 12028, DeviceUUID: "PCI:0000:05:00.0"}))
	assert.False(t, src.Covers(time.Hour, func(ev nvsentinel.HealthEvent) bool {
		return ev.CheckName == "SysLogsSXIDError"
	}))
}

func TestNVSentinelSXidInsertFailureDoesNotCover(t *testing.T) {
	// Regression: when the event-store insert fails, the data point is not
	// durable, so the event must not cover and suppress a native incident.
	src := nvsentineltest.NewFakeSource()
	c := newTestComponentWithNVSentinel(t, src)

	// Force every insert to fail: no data point becomes durable.
	c.eventBucket = &mockEventBucket{insertErr: errors.New("insert failed")}

	kmsgCh := make(chan kmsg.Message, 1)
	go c.start(kmsgCh, time.Hour)

	src.Send(newNVSentinelSXidEvent("12028"))

	// Give the pipeline a chance to attempt (and fail) the insert.
	time.Sleep(500 * time.Millisecond)

	assert.False(t, c.nvsentinelCoversSXid(&Error{SXid: 12028, DeviceUUID: "PCI:0000:05:00.0"}))
	assert.False(t, src.Covers(time.Hour, func(ev nvsentinel.HealthEvent) bool {
		return ev.CheckName == "SysLogsSXIDError"
	}))
}

type predicateSXidSource struct {
	nvsentinel.Source
	event  nvsentinel.HealthEvent
	called bool
}

func (s *predicateSXidSource) Covers(_ time.Duration, match func(nvsentinel.HealthEvent) bool) bool {
	s.called = true
	return match(s.event)
}

func TestNVSentinelSXidCoversRejectsHealthyEvent(t *testing.T) {
	ev := newNVSentinelSXidEvent("12028")
	src := &predicateSXidSource{event: ev}
	c := &component{nvsSource: src}
	sxidErr := &Error{SXid: 12028, DeviceUUID: "PCI:0000:05:00.0"}

	// Confirm the event otherwise matches the native incident.
	require.True(t, c.nvsentinelCoversSXid(sxidErr))
	src.event.IsHealthy = true
	src.called = false
	assert.False(t, c.nvsentinelCoversSXid(sxidErr))
	assert.True(t, src.called, "the source must pass the healthy event to the predicate")
}
