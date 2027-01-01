// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sxid

import (
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	componentkmsg "github.com/leptonai/gpud/components/kmsg"
)

func TestKernelSensorClosesAfterSourceFailure(t *testing.T) {
	t.Setenv("KMSG_FILE_PATH", "")
	mockey.PatchConvey("terminal source failure reaches the component event loop", t, func() {
		var closes atomic.Int32
		mockey.Mock(kmsgsource.OpenFollower).To(func() (*kmsgsource.Follower, error) {
			return &kmsgsource.Follower{}, nil
		}).Build()
		mockey.Mock((*kmsgsource.Follower).Follow).To(func(_ *kmsgsource.Follower, emit func(kmsgsource.Message), _ func(error)) error {
			emit(kmsgsource.Message{BootID: "boot", Sequence: 1, Timestamp: time.Now(), Priority: 3, Body: "retained before failure"})
			return syscall.EIO
		}).Build()
		mockey.Mock((*kmsgsource.Follower).Close).To(func(*kmsgsource.Follower) error {
			closes.Add(1)
			return nil
		}).Build()
		w, err := componentkmsg.NewWatcher(t.Context(), componentkmsg.New(t.Context()).Subscribe)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, w.Close()) })
		messages, err := w.Watch()
		require.NoError(t, err)
		select {
		case message, open := <-messages:
			require.True(t, open)
			assert.Equal(t, "retained before failure", message.Message)
		case <-time.After(time.Second):
			t.Fatal("lost partial source data")
		}
		select {
		case _, open := <-messages:
			require.False(t, open, "terminal reader must close the component channel")
		case <-time.After(time.Second):
			t.Fatal("component channel stayed open after the native reader exited")
		}
		require.NoError(t, w.Close())
		require.NoError(t, w.Close())
		assert.EqualValues(t, 1, closes.Load())
	})
}
