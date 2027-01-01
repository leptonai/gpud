// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/components/cpu"
	componentkmsg "github.com/leptonai/gpud/components/kmsg"
	"github.com/leptonai/gpud/components/nfs"
	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

func TestKernelSubscriptionsShareOneSourceAndFilterInComponents(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("one daemon stream with independent component interpretation", t, func() {
		feed := make(chan kmsgsource.Message)
		closed := make(chan struct{})
		var opens, closes atomic.Int32
		at := time.Unix(1700000000, 0)
		records := []kmsgsource.Message{
			{BootID: "boot", Sequence: 1, Timestamp: at, Priority: 6, Body: "INFO: task worker:1177 blocked for more than 120 seconds."},
			{BootID: "boot", Sequence: 2, Timestamp: at, Priority: 6, Body: "nfs: server 192.0.2.1 not responding, timed out"},
			{BootID: "boot", Sequence: 3, Timestamp: at, Priority: 6, Body: "unrelated kernel message"},
		}
		mockey.Mock(kmsgsource.ReadAll).Return(records, nil).Build()
		mockey.Mock(kmsgsource.OpenFollower).To(func() (*kmsgsource.Follower, error) {
			opens.Add(1)
			return &kmsgsource.Follower{}, nil
		}).Build()
		mockey.Mock((*kmsgsource.Follower).Follow).To(func(_ *kmsgsource.Follower, emit func(kmsgsource.Message), _ func(error)) error {
			for _, record := range records {
				emit(record)
			}
			for {
				select {
				case record := <-feed:
					emit(record)
				case <-closed:
					return nil
				}
			}
		}).Build()
		mockey.Mock((*kmsgsource.Follower).Close).To(func(*kmsgsource.Follower) error { closes.Add(1); close(closed); return nil }).Build()

		g := &components.GPUdInstance{RootCtx: t.Context()}
		consumer := func(match func(string) (string, string), events chan<- string) func(context.Context, rawkmsg.Message) {
			return func(ctx context.Context, message rawkmsg.Message) {
				if name, _ := match(message.Message); name != "" {
					select {
					case events <- name:
					case <-ctx.Done():
					}
				}
			}
		}
		cpuEvents, nfsEvents := make(chan string, 4), make(chan string, 4)
		stopCPU, err := g.KernelStream().Subscribe(t.Context(), consumer(cpu.Match, cpuEvents), nil)
		require.NoError(t, err)
		defer stopCPU()
		stopNFS, err := g.KernelStream().Subscribe(t.Context(), consumer(nfs.Match, nfsEvents), nil)
		require.NoError(t, err)
		defer stopNFS()
		require.Eventually(t, func() bool { return len(cpuEvents) == 1 && len(nfsEvents) == 1 }, 5*time.Second, time.Millisecond)
		assert.Equal(t, "cpu_blocked_too_long", <-cpuEvents)
		assert.Equal(t, "nfs_server_not_responding", <-nfsEvents)
		assert.EqualValues(t, 1, opens.Load())

		stopCPU()
		assert.Zero(t, closes.Load())
		feed <- kmsgsource.Message{BootID: "boot", Sequence: 4, Timestamp: at.Add(time.Second), Priority: 6, Body: "nfs: server 192.0.2.1 OK"}
		require.Eventually(t, func() bool { return len(nfsEvents) == 1 }, 5*time.Second, time.Millisecond)
		assert.Equal(t, "nfs_server_ok", <-nfsEvents)
		assert.Empty(t, cpuEvents)
		assert.EqualValues(t, 1, opens.Load())
		stopNFS()
		assert.EqualValues(t, 1, closes.Load())
	})
}

func TestKernelStreamSharedWithinDaemonInstance(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	g := &components.GPUdInstance{RootCtx: t.Context()}
	streams := make([]*componentkmsg.Stream, 32)
	var wg sync.WaitGroup
	for i := range streams {
		wg.Go(func() { streams[i] = g.KernelStream() })
	}
	wg.Wait()
	for _, stream := range streams {
		assert.Same(t, streams[0], stream)
	}
	other := &components.GPUdInstance{RootCtx: t.Context()}
	assert.NotSame(t, streams[0], other.KernelStream())
}
