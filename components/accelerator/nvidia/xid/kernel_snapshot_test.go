// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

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

func TestNVLinkPolicyMatchesNativeForCompleteRecords(t *testing.T) {
	for _, report := range []string{
		"149, NETIR_LINK_EVT Fatal XC0 i0 Link 08 (0x004505c6 0x00000000)",
		"149, NETIR_LINK_DOWN Fatal XC0 i0 Link 03 (0x00a00011 0x00000000)",
		"145, RLW_RXPIPE Nonfatal XC0 i0 Link 00 (0x00000006 0x00000002)",
		"145, RLW_REMAP Fatal XC0 i0 Link 00 (0x00000004 0x00000001)",
	} {
		t.Run(report, func(t *testing.T) {
			m := kmsg.Message{Timestamp: metav1.Now(), BootID: "boot", SequenceNumber: 1, Message: "NVRM: Xid (PCI:0000:01:00): " + report}
			native := Match(m.Message)
			require.NotNil(t, native)
			c, _ := newTestComponentWithNVSentinel(t, nil)
			c.nvmlInstance = createMockNVMLInstance()
			c.experimentalHealthValidation = true
			parsed, err := c.matchKernelMessage(m)
			require.NoError(t, err)
			require.Equal(t, native, parsed)
			c.readAllKmsg = func(context.Context) ([]kmsg.Message, error) { return []kmsg.Message{m}, nil }
			scan := c.Check().HealthStates()[0]
			ch := make(chan kmsg.Message, 1)
			go c.start(ch, time.Hour)
			ch <- m
			event := waitForRecoveryBatch(t, c, m.Timestamp.Add(-time.Second), 1)[0]
			require.Equal(t, string(native.Detail.EventType), event.Type)
			state := c.LastHealthStates()[0]
			require.Equal(t, scan.Health, state.Health)
			require.Equal(t, scan.SuggestedActions, state.SuggestedActions)
		})
	}
}

func TestNVLinkIncompleteAndLinkScopedReports(t *testing.T) {
	c := &component{experimentalHealthValidation: true}
	for _, tc := range []struct {
		report  string
		event   apiv1.EventType
		missing bool
	}{
		{"144, SAW_MVB Fatal XC0 i0 Link 00", apiv1.EventTypeFatal, true},
		{"144, SAW_MVB Nonfatal XC0 i0 Link 00 (0x1)", apiv1.EventTypeWarning, true},
		{"144, SAW_MVB Fatal XC0 i0 Link 00 (0x1 unavailable)", apiv1.EventTypeFatal, true},
		{"149, NETIR_LINK_DOWN Link-Fatal XC0 i0 Link 02 (0x00400011 0x0)", apiv1.EventTypeWarning, false},
		{"149, NETIR_LINK_DOWN Link-Fatal XC0 i0 Link 02", apiv1.EventTypeWarning, true},
	} {
		t.Run(tc.report, func(t *testing.T) {
			parsed, err := c.matchKernelMessage(kmsg.Message{Message: "NVRM: Xid (PCI:0000:01:00): " + tc.report})
			require.NoError(t, err)
			require.Equal(t, tc.event, parsed.Detail.EventType)
			require.Equal(t, tc.missing, parsed.Detail.NVLinkRegistersUnavailable)
			require.Contains(t, parsed.Detail.SuggestedActionsByGPUd.Description, "associated Xid 154")
		})
	}
}

func TestLinkFatalXidPreservesDriverDrainGuidance(t *testing.T) {
	c, _ := newTestComponentWithNVSentinel(t, nil)
	c.nvmlInstance = createMockNVMLInstance()
	c.experimentalHealthValidation = true
	at := metav1.Now()
	messages := []kmsg.Message{
		{Timestamp: at, BootID: "boot", SequenceNumber: 1, Message: "NVRM: Xid (PCI:0000:01:00): 149, NETIR_LINK_EVT Link-Fatal XC0 i0 Link 03 (0x00a001c6 0x0)"},
		{Timestamp: at, BootID: "boot", SequenceNumber: 2, Message: recoveryLine("0000:01:00", "0x3 (Drain P2P)")},
	}
	parsed, err := c.matchKernelMessage(messages[0])
	require.NoError(t, err)
	require.NotNil(t, parsed)
	require.Contains(t, parsed.Detail.Description, "on link 3")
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
