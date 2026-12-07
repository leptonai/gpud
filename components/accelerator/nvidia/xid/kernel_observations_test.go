package xid

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dsx-ai-factory/health-validation/collect/observation"
	kmsgsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/kmsg"
	xidsignals "github.com/dsx-ai-factory/health-validation/collect/signals/xid"
	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/leptonai/gpud/api/v1"
	componentkmsg "github.com/leptonai/gpud/components/kmsg"
	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

func TestSensorNVLinkCatalogDriverLayouts(t *testing.T) {
	for code, rows := range sensorNVLinkRules {
		for i := range rows {
			rule := &rows[i]
			aliases := strings.Split(rule.unit, "/")
			unit := aliases[len(aliases)-1]
			// An empty status cell accepts any value, including all bits set.
			status := uint32(rule.status)
			for _, layout := range []struct {
				driver  int
				pattern string
			}{{570, rule.v1}, {575, rule.v2}} {
				intr, ok := sampleFromPattern(layout.pattern)
				require.True(t, ok)
				got := matchSensorNVLinkRule(code, unit, rule.reported, intr, status, layout.driver)
				require.Same(t, rule, got, "Xid %d, %s, driver %d, intr=%x status=%x", code, unit, layout.driver, intr, status)
			}
		}
	}
	require.Nil(t, matchSensorNVLinkRule(145, "RLW_REMAP", "Fatal", 0x82, 1, 575))
	require.Nil(t, matchSensorNVLinkRule(145, "RLW_REMAP", "Fatal", 0x04, 1, 570))
	require.Nil(t, matchSensorNVLinkRule(150, "MSE", "Fatal", 0, 0, 575))
	require.Nil(t, matchSensorNVLinkRule(150, "MSE_WATCHDOG", "Fatal", 0, 1, 575))
}

func xidFixtureBatch(t *testing.T, extra ...kmsgsource.Message) *observation.ObservationBatch {
	t.Helper()
	sensor, err := kmsgsensor.New(func(context.Context) ([]kmsgsource.Message, error) {
		return append([]kmsgsource.Message{
			{BootID: "boot-a", Sequence: 71, Timestamp: time.Unix(1700000000, 0), Priority: 3, Body: "NVRM: Xid (PCI:0018:01:00): 149, NETIR_LINK_EVT Fatal XC0 i0 Link 08 (0x004505c6 0x00000000)"},
			{BootID: "boot-b", Sequence: 71, Timestamp: time.Unix(1700000010, 0), Priority: 6, Body: "ordinary record"},
		}, extra...), nil
	}, map[string]string{"gpud.kernel_record": `(?s).*`})
	require.NoError(t, err)
	batch, err := componentkmsg.Measure(t.Context(), sensor)
	require.NoError(t, err)
	return batch
}

func TestXidShimUsesLibraryParserAndPreservesKernelIdentity(t *testing.T) {
	batch := xidFixtureBatch(t)
	original := proto.Clone(batch)
	records, err := componentkmsg.Messages(batch)
	require.NoError(t, err)
	require.Len(t, records, 2)
	c := &component{experimentalHealthValidation: true}
	parsed, err := c.matchKernelMessage(records[0])
	require.NoError(t, err)
	require.NotNil(t, parsed)
	assert.Equal(t, 149, parsed.Xid)
	assert.Equal(t, "PCI:0018:01:00", parsed.DeviceUUID)
	assert.Equal(t, 4, parsed.Detail.SubCode)
	assert.Equal(t, apiv1.EventTypeWarning, parsed.Detail.EventType)
	assert.Equal(t, time.Unix(1700000000, 0).UTC(), records[0].Timestamp.Time)
	assert.Equal(t, "boot-a", records[0].BootID)
	assert.Equal(t, 71, records[0].SequenceNumber)
	assert.Equal(t, 3, records[0].Priority)
	assert.Equal(t, "NVRM: Xid (PCI:0018:01:00): 149, NETIR_LINK_EVT Fatal XC0 i0 Link 08 (0x004505c6 0x00000000)", records[0].Message)
	parsed, err = c.matchKernelMessage(records[1])
	require.NoError(t, err)
	assert.Nil(t, parsed)
	assert.True(t, proto.Equal(original, batch), "component interpretation must not mutate shared observations")
}

func TestXidParseFailureStaysLocalToComponent(t *testing.T) {
	const malformed = "NVRM: Xid (PCI:0000:01:00): invalid"
	batch := xidFixtureBatch(t, kmsgsource.Message{BootID: "boot-a", Sequence: 72, Timestamp: time.Unix(1700000020, 0), Priority: 3, Body: malformed})
	records, err := componentkmsg.Messages(batch)
	require.NoError(t, err)
	require.Len(t, records, 3)
	c := &component{experimentalHealthValidation: true}
	valid, err := c.matchKernelMessage(records[0])
	require.NoError(t, err)
	require.NotNil(t, valid)
	parsed, err := c.matchKernelMessage(records[2])
	var parseErr *xidsignals.ParseError
	require.ErrorAs(t, err, &parseErr)
	assert.Nil(t, parsed)
	assert.Equal(t, malformed, records[2].Message)
}

func TestXidShimNumericNVLinkUnits(t *testing.T) {
	for i, unit := range []string{"TLW_RX/TLW_RX_PIPE0", "TLW_RX/TLW_RX_PIPE1", "TLW_TX/TLW_TX_PIPE0", "TLW_TX/TLW_TX_PIPE1"} {
		for _, fatal := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fatal=%t", unit, fatal), func(t *testing.T) {
				severity, status := "Nonfatal", uint32(1)
				eventType, action := apiv1.EventTypeWarning, apiv1.RepairActionTypeIgnoreNoActionRequired
				if fatal {
					severity, status = "Fatal", 4
					eventType, action = apiv1.EventTypeFatal, apiv1.RepairActionTypeRebootSystem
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
				assert.Equal(t, eventType, detail.EventType)
				require.NotNil(t, detail.SuggestedActionsByGPUd)
				assert.Equal(t, []apiv1.RepairActionType{action}, detail.SuggestedActionsByGPUd.RepairActions)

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
			records, err := componentkmsg.Messages(xidFixtureBatch(t, kmsgsource.Message{BootID: "boot-a", Sequence: 72, Timestamp: time.Unix(1700000020, 0), Body: line}))
			require.NoError(t, err)
			c := &component{experimentalHealthValidation: true}
			parsed, err := c.matchKernelMessage(records[len(records)-1])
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
	assert.Equal(t, apiv1.EventTypeWarning, parsed.Detail.EventType)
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
