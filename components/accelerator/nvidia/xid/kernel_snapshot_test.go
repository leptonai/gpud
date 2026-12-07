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
		wantReason string
		event      apiv1.EventType
		health     apiv1.HealthStateType
		action     apiv1.RepairActionType
		missing    bool
	}{
		{"unknown severity", "149, pid=123, name=Link-Fatal, NETIR_LINK_DOWN unrecognized XC0 i0 Link 02", "", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, true},
		{"unknown MSE unit", "150, OTHER_MSE degraded Fatal XC0 i0 Link 01", "", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, true},
		{"fatal without registers", "144, SAW_MVB Fatal XC0 i0 Link 00", "", apiv1.EventTypeFatal, apiv1.HealthStateTypeUnhealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, true},
		{"nonfatal without status", "144, SAW_MVB Nonfatal XC0 i0 Link 00 (0x00000021)", "", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, true},
		{"fatal with invalid status", "144, SAW_MVB Fatal XC0 i0 Link 00 (0x00000021 unavailable)", "", apiv1.EventTypeFatal, apiv1.HealthStateTypeUnhealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, true},
		{"fatal with normally nonfatal registers", "144, SAW_MVB Fatal XC0 i0 Link 00 (0x00000021 0x00000008)", "", apiv1.EventTypeFatal, apiv1.HealthStateTypeUnhealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, false},
		{"hexadecimal subtype A", "149, NETIR_LINK_DOWN Fatal XC0 i0 Link 03 (0x00a00011 0x00000000)", "XID 149.A ", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, false},
		{"hexadecimal subtype 10", "149, NETIR_LINK_DOWN Fatal XC0 i0 Link 03 (01000011 00000000)", "XID 149.10 ", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, false},
		{"driver MSE unit", "150, pid=8, name=worker, MSE degraded  Fatal   XC0 i0 Link -1 (0x00000000 0xffffffff)", "err status 0xffffffff", apiv1.EventTypeFatal, apiv1.HealthStateTypeUnhealthy, apiv1.RepairActionTypeRebootSystem, false},
		{"link fatal", "149, NETIR_LINK_DOWN Link-Fatal XC0 i0 Link 02 (0x00400011 0x00000000)", "Link-Fatal", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeIgnoreNoActionRequired, false},
		{"link fatal without status", "149, NETIR_LINK_DOWN Link-Fatal XC0 i0 Link 02 (0x00400011)", "Link-Fatal", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, true},
		{"nonfatal link-down workflow", "149, NETIR_LINK_EVT Nonfatal XC0 i0 Link 02 (0x02a001c6 0x00000000)", "Contact support", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeHardwareInspection, false},
		{"legacy link fatal with an explicit reset", "149, NETIR Fatal XC0 i0 Link 02 (0x00000018 0x00000000)", "Link-Fatal", apiv1.EventTypeFatal, apiv1.HealthStateTypeUnhealthy, apiv1.RepairActionTypeRebootSystem, false},
		{"fatal 149.28", "149, NETIR_LINK_DOWN Fatal XC0 i0 Link 02 (0x02800011 0xffffffff)", "XID 149.28 ", apiv1.EventTypeFatal, apiv1.HealthStateTypeUnhealthy, apiv1.RepairActionTypeRebootSystem, false},
		{"link-fatal 149.28", "149, NETIR_LINK_DOWN Link-Fatal XC0 i0 Link 02 (0x02800011 0xffffffff)", "Link-Fatal", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeIgnoreNoActionRequired, false},
		{"evaluate recovery action", "145, RLW_REMAP Nonfatal XC0 i0 Link 00 (0x00000004 0x00000001)", "", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, false},
		{"fatal remap evaluates Xid 154", "145, RLW_REMAP Fatal XC0 i0 Link 00 (0x00000004 0x00000001)", "", apiv1.EventTypeFatal, apiv1.HealthStateTypeUnhealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, false},
		{"new remap status", "145, RLW_REMAP Nonfatal XC0 i0 Link 00 (0x00000082 0x00000400)", "", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, false},
		{"nonfatal receive pipe report", "145, RLW_RXPIPE Nonfatal XC0 i0 Link 00 (0x00000006 0x00000002)", "", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeHardwareInspection, false},
		{"link recovery 2D", "149, NETIR_LINK_DOWN Nonfatal XC0 i0 Link 02 (0x02d00011 0xffffffff)", "XID 149.2D ", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, false},
		{"link recovery 2C", "149, NETIR_LINK_DOWN Fatal XC0 i0 Link 02 (0x02c001c6 0xffffffff)", "XID 149.2C ", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeIgnoreNoActionRequired, false},
		{"nonfatal MFDE with fatal catalog status", "149, NETIR_MFDE_EVENT Nonfatal XC0 i0 Link 00 (0x00000014 0x00000005)", "", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, false},
		{"nonfatal MFDE with matching status", "149, NETIR_MFDE_EVENT Nonfatal XC0 i0 Link 00 (0x00000014 0x00000003)", "", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeIgnoreNoActionRequired, false},
		{"unknown nonfatal unit sharing register bits", "145, NEW_UNIT Nonfatal XC0 i0 Link 01 (0x00000007 0x00000001)", "", apiv1.EventTypeWarning, apiv1.HealthStateTypeHealthy, apiv1.RepairActionTypeCheckUserAppAndGPU, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestComponentWithNVSentinel(t, nil)
			c.nvmlInstance = createMockNVMLInstance()
			c.experimentalHealthValidation = true
			m := kmsg.Message{Timestamp: metav1.Now(), BootID: "boot", SequenceNumber: 1, Message: "NVRM: Xid (PCI:0000:01:00): " + tc.body}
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
			if tc.wantReason != "" {
				require.Contains(t, scan.Reason, tc.wantReason)
				require.Contains(t, state.Reason, tc.wantReason)
			}
			if tc.missing {
				require.NotContains(t, state.Reason, "err status 0x")
				require.Contains(t, state.SuggestedActions.Description, "associated Xid 154")
				require.Equal(t, state.SuggestedActions.Description, scan.SuggestedActions.Description)
			}
		})
	}
}

func TestLinkFatalXidPreservesDriverDrainGuidance(t *testing.T) {
	c, _ := newTestComponentWithNVSentinel(t, nil)
	c.nvmlInstance = createMockNVMLInstance()
	c.experimentalHealthValidation = true
	at := metav1.Now()
	messages := []kmsg.Message{
		{Timestamp: at, BootID: "boot", SequenceNumber: 1, Message: "NVRM: Xid (PCI:0000:01:00): 149, NETIR_LINK_EVT Fatal XC0 i0 Link 03 (0x00a001c6 0x0)"},
		{Timestamp: at, BootID: "boot", SequenceNumber: 2, Message: recoveryLine("0000:01:00", "0x3 (Drain P2P)")},
	}
	c.readAllKmsg = func(context.Context) ([]kmsg.Message, error) { return messages, nil }
	check := func(state apiv1.HealthState) {
		t.Helper()
		require.Equal(t, apiv1.HealthStateTypeDegraded, state.Health)
		require.NotNil(t, state.SuggestedActions)
		require.Contains(t, state.SuggestedActions.Description, "Drain P2P")
		require.Contains(t, state.Reason, "XID 149.A")
	}
	check(c.Check().HealthStates()[0])
	ch := make(chan kmsg.Message, len(messages))
	go c.start(ch, time.Hour)
	for _, message := range messages {
		ch <- message
	}
	waitForRecoveryBatch(t, c, at.Add(-time.Second), len(messages))
	check(c.LastHealthStates()[0])
}
