// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	componentkmsg "github.com/leptonai/gpud/components/kmsg"
	"github.com/leptonai/gpud/pkg/kmsg"
)

func recurringRecoveryRecords() []kmsgsource.Message {
	at := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute)
	request := "NVRM: Xid (PCI:0000:01:00): 154, GPU recovery action changed from 0x0 (None) to 0x1 (GPU Reset Required)"
	none := "NVRM: Xid (PCI:0000:01:00): 154, GPU recovery action changed from 0x1 (GPU Reset Required) to 0x0 (None)"
	return []kmsgsource.Message{
		{BootID: "boot", Sequence: 1, Timestamp: at, Priority: 3, Body: request},
		{BootID: "boot", Sequence: 2, Timestamp: at.Add(time.Second), Priority: 3, Body: none},
		{BootID: "boot", Sequence: 3, Timestamp: at.Add(2 * time.Second), Priority: 3, Body: request},
	}
}

func TestKernelSensorPreservesRecurringRecoveryTransitions(t *testing.T) {
	c, _ := newTestComponentWithNVSentinel(t, nil)
	c.experimentalHealthValidation = true
	var consume func(context.Context, kmsg.Message)
	w, err := componentkmsg.NewWatcher(t.Context(), func(_ context.Context, callback func(context.Context, kmsg.Message), _ func()) (func(), error) {
		consume = callback
		return func() {}, nil
	}, kmsg.WithExactDedupMatch(isSensorRecoveryMessage))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	messages, err := w.Watch()
	require.NoError(t, err)
	records := recurringRecoveryRecords()
	for range 2 {
		for _, r := range records {
			consume(t.Context(), kmsg.Message{BootID: r.BootID, SequenceNumber: int(r.Sequence), Priority: r.Priority, Timestamp: metav1.NewTime(r.Timestamp), Message: r.Body})
		}
	}
	require.Len(t, messages, 3, "recurring transitions survive; replayed records do not duplicate them")
	go c.start(messages, time.Hour)
	waitForRecoveryBatch(t, c, records[0].Timestamp.Add(-time.Second), 3)
	require.Eventually(t, func() bool {
		return c.LastHealthStates()[0].Health == apiv1.HealthStateTypeUnhealthy
	}, time.Second, 10*time.Millisecond)
	state := c.LastHealthStates()[0]
	require.NotNil(t, state.SuggestedActions)
	assert.Contains(t, state.SuggestedActions.RepairActions, apiv1.RepairActionTypeRebootSystem)
}

func TestKernelSnapshotPreservesRecurringRecoveryTransitions(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("kernel snapshot reader is available on Linux")
	}
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("snapshot preserves recurring recovery transitions", t, func() {
		source := recurringRecoveryRecords()
		mockey.Mock(kmsgsource.ReadAll).To(func(context.Context) ([]kmsgsource.Message, error) {
			return source, nil
		}).Build()
		mockey.Mock(os.Geteuid).Return(0).Build()
		comp, err := New(&components.GPUdInstance{RootCtx: t.Context(), ExperimentalHealthValidation: true})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, comp.Close()) })
		c := comp.(*component)
		records, err := c.readAllKmsg(t.Context())
		require.NoError(t, err)
		require.Len(t, records, 3)
		for i, record := range records {
			parsed, err := c.matchKernelMessage(record)
			require.NoError(t, err)
			require.NotNil(t, parsed)
			require.NotNil(t, parsed.RecoveryAction)
			assert.True(t, parsed.RecoveryAction.Valid)
			assert.Equal(t, source[i].Body, parsed.RecoveryAction.Raw)
			assert.Equal(t, int(source[i].Sequence), record.SequenceNumber)
			assert.Equal(t, Match(source[i].Body), parsed)
		}
	})
}
