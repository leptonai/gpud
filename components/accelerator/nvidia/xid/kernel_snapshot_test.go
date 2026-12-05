package xid

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/kmsg"
)

func TestKernelSnapshotUsesHealthValidation(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("full history, partial errors, and GPUd content dedup", t, func() {
		failure := errors.New("partial kernel read")
		mockey.Mock(kmsgsource.ReadAll).To(func(context.Context) ([]kmsgsource.Message, error) {
			records := make([]kmsgsource.Message, 0, 5001)
			for i := range 5000 {
				records = append(records, kmsgsource.Message{BootID: "boot", Sequence: int64(i), Timestamp: time.Unix(int64(1700000000+i*60), 0), Priority: 6, Body: "record"})
			}
			records = append(records, kmsgsource.Message{BootID: "boot", Sequence: 5000, Timestamp: records[4999].Timestamp, Priority: 6, Body: "record"})
			return records, failure
		}).Build()
		records, err := readKernelMessages(t.Context())
		require.ErrorContains(t, err, failure.Error())
		require.Len(t, records, 5000, "snapshots must not be limited to the streaming window")
		assert.Equal(t, 0, records[0].SequenceNumber)
		assert.Equal(t, 4999, records[len(records)-1].SequenceNumber)
	})
}

func TestKernelSnapshotRejectsUnsupportedSourceAndCancellation(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "/tmp/legacy-kmsg")
	records, err := readKernelMessages(t.Context())
	require.ErrorContains(t, err, "unsupported")
	require.Empty(t, records)

	t.Setenv("KMSG_FILE_PATH", "/dev/kmsg")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	records, err = readKernelMessages(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, records)
}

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
