package xid

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/kmsg"
)

func TestKernelSnapshotRetainsRecoveryOnPartialFailure(t *testing.T) {
	readErr := errors.New("kernel overrun")
	for _, err := range []error{nil, readErr} {
		c, _ := newTestComponentWithNVSentinel(t, nil)
		c.nvmlInstance = createMockNVMLInstance()
		c.experimentalHealthValidation = true
		c.readAllKmsg = func(context.Context) ([]kmsg.Message, error) {
			at := metav1.Now()
			return []kmsg.Message{
				{Timestamp: at, BootID: "boot", SequenceNumber: 1, Message: "NVRM: Xid (PCI:0000:01:00): invalid"},
				{Timestamp: at, BootID: "boot", SequenceNumber: 2, Message: recoveryLine("0000:01:00", "0x2 (OS Reboot)")},
			}, err
		}
		result := c.Check().(*checkResult)
		require.Len(t, result.FoundErrors, 1)
		require.Equal(t, 154, result.FoundErrors[0].Xid)
		state := result.HealthStates()[0]
		require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
		require.Contains(t, state.Error, "boot/1")
		require.NotNil(t, state.SuggestedActions)
		require.Contains(t, state.SuggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
		if err != nil {
			require.ErrorIs(t, result.err, readErr)
		}
	}
}

func TestSensorNVLinkReportedSeverity(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		event      apiv1.EventType
		health     apiv1.HealthStateType
		action     apiv1.RepairActionType
		missing    bool
	}{
		{"fatal without registers", "SAW_MVB Fatal XC0 i0 Link 00", apiv1.EventTypeFatal, apiv1.HealthStateTypeUnhealthy, apiv1.RepairActionTypeRebootSystem, true},
		{"nonfatal without status", "SAW_MVB Nonfatal XC0 i0 Link 00 (0x00000021)", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeIgnoreNoActionRequired, true},
		{"fatal with invalid status", "SAW_MVB Fatal XC0 i0 Link 00 (0x00000021 unavailable)", apiv1.EventTypeFatal, apiv1.HealthStateTypeUnhealthy, apiv1.RepairActionTypeRebootSystem, true},
		{"fatal with normally nonfatal registers", "SAW_MVB Fatal XC0 i0 Link 00 (0x00000021 0x00000008)", apiv1.EventTypeFatal, apiv1.HealthStateTypeUnhealthy, apiv1.RepairActionTypeRebootSystem, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestComponentWithNVSentinel(t, nil)
			c.nvmlInstance = createMockNVMLInstance()
			c.experimentalHealthValidation = true
			m := kmsg.Message{Timestamp: metav1.Now(), BootID: "boot", SequenceNumber: 1, Message: "NVRM: Xid (PCI:0000:01:00): 144, " + tc.body}
			c.readAllKmsg = func(context.Context) ([]kmsg.Message, error) { return []kmsg.Message{m}, nil }
			scan := c.Check().HealthStates()[0]
			require.Equal(t, tc.health, scan.Health)
			require.NotNil(t, scan.SuggestedActions)
			require.Contains(t, scan.SuggestedActions.RepairActions, tc.action)

			ch := make(chan kmsg.Message, 1)
			go c.start(ch, time.Hour)
			ch <- m
			ev := waitForRecoveryBatch(t, c, m.Timestamp.Add(-time.Second), 1)[0]
			require.Equal(t, string(tc.event), ev.Type)
			state := c.LastHealthStates()[0]
			require.Equal(t, tc.health, state.Health)
			require.NotNil(t, state.SuggestedActions)
			require.Contains(t, state.SuggestedActions.RepairActions, tc.action)
			if tc.missing {
				require.NotContains(t, state.Reason, "err status 0x")
			}
		})
	}
}
