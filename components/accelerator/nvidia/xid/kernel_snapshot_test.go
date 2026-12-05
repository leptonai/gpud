package xid

import (
	"context"
	"errors"
	"testing"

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
