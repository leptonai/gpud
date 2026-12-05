package xid

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/host"
	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

type unreadableRecoveryHistory struct{ eventstore.Bucket }

func (unreadableRecoveryHistory) Get(context.Context, time.Time) (eventstore.Events, error) {
	return nil, errors.New("history unavailable")
}

func TestRecoveryEventSurvivesReplayLookupFailure(t *testing.T) {
	c, _ := newTestComponentWithNVSentinel(t, nil)
	bucket := c.eventBucket
	c.eventBucket = unreadableRecoveryHistory{bucket}
	at := time.Now().UTC().Add(-time.Minute)
	input := make(chan rawkmsg.Message, 1)
	done := make(chan struct{})
	go func() { defer close(done); c.start(input, time.Hour) }()
	defer func() { c.cancel(); <-done }()
	input <- rawkmsg.Message{SequenceNumber: 1, Timestamp: metav1.NewTime(at), Message: recoveryLine("0000:01:00", "0x2 (OS Reboot)")}
	require.Eventually(t, func() bool {
		events, err := bucket.Get(t.Context(), at.Add(-time.Second))
		return err == nil && len(events) == 1 && events[0].ExtraInfo[eventKeyKmsgSequence] == "1"
	}, 2*time.Second, 10*time.Millisecond)
}

func TestKernelRecoverySequenceSurvivesScanAndStorage(t *testing.T) {
	for _, actions := range [][]int{{2, 0}, {2, 0, 2}, {2, 3}, {2, 4}} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("actions=%v/reverse=%t", actions, reverse), func(t *testing.T) {
				c, _ := newTestComponentWithNVSentinel(t, nil)
				c.nvmlInstance = createMockNVMLInstance()
				at := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
				messages := make([]rawkmsg.Message, len(actions))
				from := 0
				for i, to := range actions {
					messages[i] = rawkmsg.Message{
						BootID: "boot", SequenceNumber: i + 1, Timestamp: metav1.NewTime(at),
						Message: fmt.Sprintf("NVRM: Xid (PCI:0000:01:00): 154, GPU recovery action changed from 0x%x (previous) to 0x%x (next)", from, to),
					}
					from = to
				}
				if reverse {
					slices.Reverse(messages)
				}
				c.experimentalHealthValidation = true
				c.readAllKmsg = func(context.Context) ([]rawkmsg.Message, error) { return messages, nil }
				expected := apiv1.HealthStateTypeHealthy
				switch actions[len(actions)-1] {
				case 2:
					expected = apiv1.HealthStateTypeUnhealthy
				case 3:
					expected = apiv1.HealthStateTypeDegraded
				}
				assert.Equal(t, expected, c.Check().HealthStateType(), "scan must use kernel order")
				ch := make(chan rawkmsg.Message, len(messages))
				go c.start(ch, time.Hour)
				for _, message := range messages {
					ch <- message
				}
				stored := waitForRecoveryBatch(t, c, at.Add(-time.Second), len(messages))
				for _, event := range stored {
					assert.NotEmpty(t, event.ExtraInfo[eventKeyKmsgBootID])
					assert.NotEmpty(t, event.ExtraInfo[eventKeyKmsgSequence])
				}
				assert.Equal(t, expected, c.LastHealthStates()[0].Health, "persisted sequence must survive replay")
				if actions[len(actions)-1] == 0 {
					assert.Nil(t, c.LastHealthStates()[0].SuggestedActions)
					assert.Equal(t, "XIDComponent is healthy", c.LastHealthStates()[0].Reason)
				}
			})
		}
	}
}

func TestRecoveryAmbiguousOrderCannotInferAChain(t *testing.T) {
	for _, positions := range [][]string{{"", ""}, {"7", "7"}, {"7", ""}, {"7", "invalid"}} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("positions=%v/reverse=%t", positions, reverse), func(t *testing.T) {
				request := recoveryEvent(t, "0000:01:00", "0x4 (Drain and Reset)")
				none := recoveryEvent(t, "0000:01:00", "0x0 (None)")
				request.Time = time.Unix(1, 0)
				none.Time = request.Time
				events := eventstore.Events{request, none}
				for i, sequence := range positions {
					if sequence != "" {
						events[i].ExtraInfo[eventKeyKmsgSequence] = sequence
					}
				}
				if reverse {
					slices.Reverse(events)
				}
				state := evolveHealthyStateWithThresholds(events, nil, DefaultRebootThreshold, GetDefaultThresholds(), true)
				assert.Contains(t, state.Reason, "Drain and Reset", "a matching From/To pair does not prove chronology")
			})
		}
	}
}

func TestRecoverySequenceDoesNotCrossBoots(t *testing.T) {
	request := recoveryEvent(t, "0000:01:00", "0x2 (OS Reboot)")
	none := recoveryEvent(t, "0000:01:00", "0x0 (None)")
	request.Time, none.Time = time.Unix(1, 0), time.Unix(1, 0)
	request.ExtraInfo[eventKeyKmsgSequence], none.ExtraInfo[eventKeyKmsgSequence] = "1", "100"
	request.ExtraInfo["kmsg_boot_id"], none.ExtraInfo["kmsg_boot_id"] = "new-boot", "old-boot"
	for _, events := range []eventstore.Events{{request, none}, {none, request}} {
		state := evolveHealthyStateWithThresholds(events, nil, DefaultRebootThreshold, GetDefaultThresholds(), true)
		require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	}
}

func TestKernelRecoveryReplayAcrossCollectors(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", rollback), func(t *testing.T) {
			bootID := host.BootID()
			if bootID == "" {
				if rollback {
					t.Skip("native replay requires the current Linux boot ID")
				}
				bootID = "boot"
			}
			first, _ := newTestComponentWithNVSentinel(t, nil)
			first.experimentalHealthValidation = rollback
			at := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
			request := rawkmsg.Message{
				SequenceNumber: 1, Timestamp: metav1.NewTime(at),
				Message: recoveryLine("0000:01:00", "0x2 (OS Reboot)"),
			}
			if rollback {
				request.BootID = bootID
			}
			input := make(chan rawkmsg.Message, 1)
			go first.start(input, time.Hour)
			input <- request
			original := waitForRecoveryBatch(t, first, at.Add(-time.Second), 1)[0]

			next, _ := newTestComponentWithNVSentinel(t, nil)
			next.experimentalHealthValidation = !rollback
			require.NoError(t, next.eventBucket.Insert(t.Context(), original))
			replay := make(chan rawkmsg.Message, 2)
			go next.start(replay, time.Hour)
			request.BootID = bootID
			if rollback {
				request.BootID = ""
			}
			// The native watcher estimates boot time using integer seconds of uptime.
			request.Timestamp = metav1.NewTime(at.Add(-350 * time.Millisecond))
			reader := collectorReplay{started: time.Now()}
			for _, change := range []func(*rawkmsg.Message){
				func(m *rawkmsg.Message) { m.SequenceNumber++ },
				func(m *rawkmsg.Message) { m.Message = recoveryLine("0000:02:00", "0x2 (OS Reboot)") },
				func(m *rawkmsg.Message) { m.Timestamp = metav1.NewTime(at.Add(-time.Minute)) },
			} {
				other := request
				change(&other)
				seen, err := reader.contains(t.Context(), next.eventBucket, other)
				require.NoError(t, err)
				require.False(t, seen, "a distinct recovery record must survive a collector switch")
			}
			replay <- request
			replay <- rawkmsg.Message{
				BootID: request.BootID, SequenceNumber: 2, Timestamp: metav1.NewTime(at.Add(time.Second)),
				Message: recoveryLine("0000:01:00", "0x0 (None)"),
			}
			require.Eventually(t, func() bool {
				events, err := next.eventBucket.Get(t.Context(), at.Add(-2*time.Second))
				return err == nil && len(events) == 2 && next.LastHealthStates()[0].Health == apiv1.HealthStateTypeHealthy &&
					slices.ContainsFunc(events, func(ev eventstore.Event) bool { return ev.ExtraInfo[eventKeyKmsgSequence] == "2" })
			}, 2*time.Second, 10*time.Millisecond, "a replay must preserve the original record and allow the later None")
			assert.Nil(t, next.LastHealthStates()[0].SuggestedActions)
		})
	}
}
