// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/eventstore"
)

func TestComponentCheck_VirtualMemoryErrorWithMockey(t *testing.T) {
	mockey.PatchConvey("Check returns error when VirtualMemory fails", t, func() {
		mockey.Mock(mem.VirtualMemoryWithContext).To(func(_ context.Context) (*mem.VirtualMemoryStat, error) {
			return nil, errors.New("vmem failed")
		}).Build()

		comp, err := New(&components.GPUdInstance{RootCtx: context.Background()})
		require.NoError(t, err)

		result := comp.Check()
		assert.Equal(t, "error getting virtual memory", result.Summary())
	})
}

func TestComponentCheck_BPFJITError(t *testing.T) {
	c := &component{
		ctx:    context.Background(),
		cancel: func() {},
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
		getVirtualMemoryFunc: func(_ context.Context) (*mem.VirtualMemoryStat, error) {
			return &mem.VirtualMemoryStat{
				Total:        1024,
				Available:    512,
				Used:         512,
				Free:         128,
				UsedPercent:  50.0,
				VmallocTotal: 0,
				VmallocUsed:  0,
			}, nil
		},
		getCurrentBPFJITBufferBytesFunc: func() (uint64, error) {
			return 0, errors.New("bpf failed")
		},
	}

	result := c.Check()
	assert.Equal(t, "error getting bpf jit buffer bytes", result.Summary())
}

func TestComponentCheck_LowAvailableThresholdWithMockey(t *testing.T) {
	mockey.PatchConvey("Check completes when available memory is low", t, func() {
		mockey.Mock(mem.VirtualMemoryWithContext).To(func(_ context.Context) (*mem.VirtualMemoryStat, error) {
			return &mem.VirtualMemoryStat{
				Total:       1024,
				Available:   1,
				Used:        1023,
				Free:        1,
				UsedPercent: 99.9,
			}, nil
		}).Build()

		comp, err := New(&components.GPUdInstance{RootCtx: context.Background()})
		require.NoError(t, err)

		// Force a very high threshold to ensure the low-available branch is hit.
		if c, ok := comp.(*component); ok {
			c.availableThresholdBytes = 2
			c.getTimeNowFunc = func() time.Time { return time.Unix(0, 0).UTC() }
		}

		result := comp.Check()
		assert.Equal(t, "ok", result.Summary())
	})
}

type stubEventBucket struct {
	lastPurgeBefore int64
	purgeCount      int
	getErr          error
	purgeErr        error
}

func (s *stubEventBucket) Name() string { return "memory" }
func (s *stubEventBucket) Insert(_ context.Context, _ eventstore.Event) error {
	return nil
}
func (s *stubEventBucket) Find(_ context.Context, _ eventstore.Event) (*eventstore.Event, error) {
	return nil, nil
}
func (s *stubEventBucket) Get(_ context.Context, _ time.Time) (eventstore.Events, error) {
	return nil, s.getErr
}
func (s *stubEventBucket) Latest(_ context.Context) (*eventstore.Event, error) { return nil, nil }
func (s *stubEventBucket) Purge(_ context.Context, beforeTimestamp int64) (int, error) {
	s.lastPurgeBefore = beforeTimestamp
	s.purgeCount++
	return 1, s.purgeErr
}
func (s *stubEventBucket) Close() {}

type staticBucketStore struct {
	bucket eventstore.Bucket
	err    error
}

func (s *staticBucketStore) Bucket(_ string, _ ...eventstore.OpOption) (eventstore.Bucket, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.bucket, nil
}

func TestComponentMethodsAndSetHealthy(t *testing.T) {
	now := time.Unix(123, 0).UTC()
	bucket := &stubEventBucket{}

	comp := &component{
		ctx:            context.Background(),
		cancel:         func() {},
		eventBucket:    bucket,
		getTimeNowFunc: func() time.Time { return now },
	}

	assert.True(t, comp.IsSupported())
	assert.NoError(t, comp.SetHealthy())
	assert.Equal(t, now.Unix(), bucket.lastPurgeBefore)
	assert.Equal(t, 1, bucket.purgeCount)

	cr := &checkResult{reason: "ok", health: apiv1.HealthStateTypeHealthy}
	assert.Equal(t, Name, cr.ComponentName())
	assert.Equal(t, "ok", cr.Summary())
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.HealthStateType())
}

func TestSetHealthy_PurgeError(t *testing.T) {
	now := time.Unix(123, 0).UTC()
	purgeErr := errors.New("purge failed")
	bucket := &stubEventBucket{purgeErr: purgeErr}
	comp := &component{
		ctx:            context.Background(),
		eventBucket:    bucket,
		getTimeNowFunc: func() time.Time { return now },
	}

	err := comp.SetHealthy()
	assert.ErrorIs(t, err, purgeErr)
	assert.Equal(t, 1, bucket.purgeCount)
	assert.Equal(t, now.Unix(), bucket.lastPurgeBefore)
}

func TestNew_EventBucketErrorWithMockey(t *testing.T) {
	comp, err := New(&components.GPUdInstance{
		RootCtx: context.Background(),
		EventStore: &staticBucketStore{
			err: errors.New("bucket failed"),
		},
	})
	require.Error(t, err)
	assert.Nil(t, comp)
}

func TestComponentEventsErrorAndCheckResultNilMethods(t *testing.T) {
	c := &component{
		ctx:         context.Background(),
		cancel:      func() {},
		eventBucket: &stubEventBucket{getErr: errors.New("get failed")},
	}
	events, err := c.Events(context.Background(), time.Now())
	require.Error(t, err)
	assert.Nil(t, events)

	var cr *checkResult
	assert.Equal(t, "", cr.String())
	assert.Equal(t, "", cr.Summary())
	assert.Equal(t, apiv1.HealthStateType(""), cr.HealthStateType())
}

func TestGetCurrentBPFJITBufferBytes(t *testing.T) {
	size, err := getCurrentBPFJITBufferBytes()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, size, uint64(0))
}
