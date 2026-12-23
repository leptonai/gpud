package xid

import (
	"fmt"
	"testing"

	xidsignals "github.com/dsx-ai-factory/health-validation/collect/signals/xid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

func TestXidShimUsesLibraryParser(t *testing.T) {
	const line = "NVRM: Xid (PCI:0018:01:00): 149, NETIR_LINK_EVT Fatal XC0 i0 Link 08 (0x004505c6 0x00000000)"
	c := &component{experimentalHealthValidation: true}
	parsed, err := c.matchKernelMessage(rawkmsg.Message{Message: line})
	require.NoError(t, err)
	require.NotNil(t, parsed)
	assert.Equal(t, 149, parsed.Xid)
	assert.Equal(t, "PCI:0018:01:00", parsed.DeviceUUID)
	assert.Equal(t, 4, parsed.Detail.SubCode)
	assert.Equal(t, apiv1.EventTypeFatal, parsed.Detail.EventType)
	parsed, err = c.matchKernelMessage(rawkmsg.Message{Message: "ordinary record"})
	require.NoError(t, err)
	assert.Nil(t, parsed)
}

func TestXidParseFailureStaysLocalToComponent(t *testing.T) {
	const malformed = "NVRM: Xid (PCI:0000:01:00): invalid"
	record := rawkmsg.Message{BootID: "boot-a", SequenceNumber: 72, Message: malformed}
	c := &component{experimentalHealthValidation: true}
	parsed, err := c.matchKernelMessage(record)
	var parseErr *xidsignals.ParseError
	require.ErrorAs(t, err, &parseErr)
	assert.Nil(t, parsed)
	require.ErrorContains(t, err, "boot-a/72")
}

func TestXidShimNumericNVLinkUnits(t *testing.T) {
	for i, unit := range []string{"TLW_RX/TLW_RX_PIPE0", "TLW_RX/TLW_RX_PIPE1", "TLW_TX/TLW_TX_PIPE0", "TLW_TX/TLW_TX_PIPE1"} {
		for _, fatal := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fatal=%t", unit, fatal), func(t *testing.T) {
				severity, status := "Nonfatal", uint32(1)
				if fatal {
					severity, status = "Fatal", 4
				}
				line := fmt.Sprintf("NVRM: Xid (PCI:0000:04:00): 146, %s %s XC0 i0 Link 00 (0x%08x 0x%08x 0x00000000 0x00000000)", unit, severity, 10+i, status)
				c := &component{experimentalHealthValidation: true}
				parsed, err := c.matchKernelMessage(rawkmsg.Message{Message: line})
				require.NoError(t, err)
				require.NotNil(t, parsed)
				detail := parsed.Detail
				require.NotNil(t, detail)
				assert.Equal(t, unit, detail.SubCodeDescription)
				assert.Equal(t, status, detail.ErrorStatus)
				wantEvent, wantAction := apiv1.EventTypeWarning, apiv1.RepairActionTypeIgnoreNoActionRequired
				if fatal {
					wantEvent, wantAction = apiv1.EventTypeFatal, apiv1.RepairActionTypeRebootSystem
				}
				assert.Equal(t, wantEvent, detail.EventType)
				require.NotNil(t, detail.SuggestedActionsByGPUd)
				assert.Equal(t, []apiv1.RepairActionType{wantAction}, detail.SuggestedActionsByGPUd.RepairActions)

				// Default mode retains the old parser's base policy for numeric units.
				legacy := Match(line)
				require.NotNil(t, legacy)
				assert.Equal(t, apiv1.EventTypeWarning, legacy.Detail.EventType)
				assert.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, legacy.Detail.SuggestedActionsByGPUd.RepairActions)
			})
		}
	}
}

func TestXidShimPreservesUpstreamRecoveryFacts(t *testing.T) {
	for _, tc := range []struct {
		to       string
		valid    bool
		code     uint32
		severity apiv1.EventType
	}{
		{"0x0 (None)", true, 0, apiv1.EventTypeWarning},
		{"0x1 (PF FLR)", true, 1, apiv1.EventTypeFatal},
		{"0x2 (OS Reboot)", true, 2, apiv1.EventTypeFatal},
		{"0x3 (Drain P2P)", true, 3, apiv1.EventTypeCritical},
		{"0x4 (Drain and Reset)", true, 4, apiv1.EventTypeWarning},
		{"0x5 (Recover IMEX Domain)", true, 5, apiv1.EventTypeCritical},
		{"0x6 (Bus Reset)", true, 6, apiv1.EventTypeFatal},
		{"0x7 (System Reboot)", true, 7, apiv1.EventTypeFatal},
		{"0x9 (Unknown)", true, 9, apiv1.EventTypeCritical},
		{"0xFFFFFFFF (Unknown)", true, 0xffffffff, apiv1.EventTypeCritical},
		{"0x100000000 (Overflow)", false, 0, apiv1.EventTypeCritical},
		{"truncated", false, 0, apiv1.EventTypeCritical},
	} {
		t.Run(tc.to, func(t *testing.T) {
			line := "[123.456] " + recoveryLine("0000:01:00", tc.to)
			c := &component{experimentalHealthValidation: true}
			parsed, err := c.matchKernelMessage(rawkmsg.Message{Message: line})
			require.NoError(t, err)
			require.NotNil(t, parsed)
			require.NotNil(t, parsed.RecoveryAction)
			transition := parsed.RecoveryAction
			assert.Equal(t, tc.valid, transition.Valid)
			assert.Equal(t, tc.code, transition.To)
			assert.Equal(t, line, transition.Raw)
			assert.Equal(t, tc.severity, parsed.Detail.EventType)
			if tc.valid {
				assert.Equal(t, uint32(4), transition.From)
				assert.Equal(t, "Drain and Reset", transition.FromName)
			}
			if tc.code == 4 && tc.valid {
				assert.Contains(t, parsed.Detail.Description, "finish or checkpoint")
				assert.Nil(t, parsed.Detail.SuggestedActionsByGPUd)
			}
		})
	}
}

// Upstream accepts MIG device identities and driver process attribution before NVLink details.
func TestSensorParsesAttributedMIGXid(t *testing.T) {
	c := &component{experimentalHealthValidation: true}
	line := "NVRM: Xid (PCI:0018:01:00 GPU-I:1 GPU-CI:2): 149, pid=123, name=worker, NETIR_LINK_EVT Fatal XC0 i0 Link 08 (0x004505c6 0x00000000)"
	parsed, err := c.matchKernelMessage(rawkmsg.Message{Message: line})
	require.NoError(t, err)
	require.NotNil(t, parsed)
	assert.Equal(t, 149, parsed.Xid)
	assert.Equal(t, "PCI:0018:01:00", parsed.DeviceUUID)
	require.NotNil(t, parsed.Detail)
	assert.Equal(t, apiv1.EventTypeFatal, parsed.Detail.EventType)
	assert.Equal(t, 4, parsed.Detail.SubCode)
}

func TestRecoveryResetInstructions(t *testing.T) {
	c := &component{experimentalHealthValidation: true}
	for _, tc := range []struct{ to, want string }{
		{"0x1 (PF FLR)", "nvidia-smi -r -i"},
		{"0x6 (Bus Reset)", "nvidia-smi -r bus -i"},
		{"0x7 (System Reboot)", "Reboot the system"},
	} {
		parsed, err := c.matchKernelMessage(rawkmsg.Message{Message: recoveryLine("0000:01:00", tc.to)})
		require.NoError(t, err)
		require.Contains(t, parsed.Detail.SuggestedActionsByGPUd.Description, tc.want)
	}
}

func TestSensorMSEDegraded(t *testing.T) {
	c := &component{experimentalHealthValidation: true}
	event, err := c.matchKernelMessage(rawkmsg.Message{Message: "NVRM: Xid (PCI:0000:01:00): 150, pid=8, name=worker, MSE degraded  Fatal   XC0 i0 Link -1 (0x00000000 0xffffffff)"})
	require.NoError(t, err)
	require.NotNil(t, event)
	require.Equal(t, "MSE degraded", event.Detail.SubCodeDescription)
	require.Equal(t, apiv1.EventTypeFatal, event.Detail.EventType)
	require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, event.Detail.SuggestedActionsByGPUd.RepairActions)
}

func TestSensorUnknownCodeAndIncompleteNVLink(t *testing.T) {
	assert.False(t, isSensorRecoveryMessage(rawkmsg.Message{Message: "ordinary kernel record"}))

	c := &component{experimentalHealthValidation: true}
	assert.Nil(t, c.xidFromEvent(xidsignals.Event{Code: 999999, PCIAddress: "0000:01:00"}))

	base, ok := GetDetail(149)
	require.True(t, ok)
	detail := sensorNVLinkDetail(base, xidsignals.Event{Code: 149})
	require.NotNil(t, detail)
	assert.Equal(t, base.Code, detail.Code)
	assert.True(t, detail.NVLinkRegistersUnavailable)
	require.NotNil(t, detail.SuggestedActionsByGPUd)
	assert.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeCheckUserAppAndGPU}, detail.SuggestedActionsByGPUd.RepairActions)
	assert.Contains(t, detail.SuggestedActionsByGPUd.Description, "original NVLink report")
	assert.False(t, base.NVLinkRegistersUnavailable)
	assert.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, base.SuggestedActionsByGPUd.RepairActions)
}
