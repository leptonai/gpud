// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/pkg/log"
)

func TestWatcher_EmptyReadThenMalformedMessage(t *testing.T) {
	// This test replaces the global logger to inspect warnings. Isolate it from
	// background syncer goroutines started by other tests in this package.
	const childEnv = "GPUD_TEST_KMSG_MALFORMED_CHILD"
	if os.Getenv(childEnv) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWatcher_EmptyReadThenMalformedMessage$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "isolated test failed:\n%s", output)
		return
	}
	mockey.PatchConvey("watcher continues after an empty read and logs a malformed message", t, func() {
		tmp, err := os.CreateTemp(t.TempDir(), "kmsg")
		require.NoError(t, err)
		defer func() { require.NoError(t, tmp.Close()) }()

		logPath := filepath.Join(t.TempDir(), "watcher.log")
		config := log.DefaultLoggerConfig()
		config.OutputPaths = []string{logPath}
		originalLogger := log.Logger
		log.Logger = log.CreateLoggerWithConfig(config)
		defer func() { log.Logger = originalLogger }()

		var calls int32
		mockey.Mock((*os.File).Read).To(func(f *os.File, p []byte) (int, error) {
			switch atomic.AddInt32(&calls, 1) {
			case 1:
				return 0, nil
			case 2:
				line := []byte("6,1,100,-;hello")
				copy(p, line)
				return len(line), nil
			default:
				line := []byte("bad line")
				copy(p, line)
				return len(line), nil
			}
		}).Build()

		bootTime := time.Unix(0, 0)
		w := &watcher{kmsgFile: tmp, bootTime: bootTime}
		ch, err := w.Watch()
		require.NoError(t, err)
		require.NotNil(t, ch)

		var messages []Message
		select {
		case msg, ok := <-ch:
			require.True(t, ok)
			messages = append(messages, msg)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for watcher message")
		}
		select {
		case msg, ok := <-ch:
			if ok {
				messages = append(messages, msg)
			}
			require.False(t, ok, "watcher channel should close after malformed input")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for watcher channel to close")
		}
		require.Len(t, messages, 1)
		require.Equal(t, 6, messages[0].Priority)
		require.Equal(t, 1, messages[0].SequenceNumber)
		require.True(t, messages[0].Timestamp.Time.Equal(bootTime.Add(100*time.Microsecond)))
		require.Equal(t, "hello", messages[0].Message)
		require.Equal(t, int32(3), atomic.LoadInt32(&calls))

		// Read via syscall because the test patches (*os.File).Read globally.
		require.Eventually(t, func() bool {
			f, err := os.Open(logPath)
			if err != nil {
				return false
			}
			buf := make([]byte, 8192)
			n, err := syscall.Read(int(f.Fd()), buf)
			if closeErr := f.Close(); err != nil || closeErr != nil {
				return false
			}
			entry := string(buf[:n])
			return strings.Contains(entry, "kmsg watcher error") && strings.Contains(entry, "malformed kmsg message")
		}, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, log.Logger.Desugar().Sync())
	})
}

func TestReadFollow_FileClosed_WithMockey(t *testing.T) {
	mockey.PatchConvey("readFollow returns nil on closed file", t, func() {
		tmp, err := os.CreateTemp("", "kmsg")
		require.NoError(t, err)
		defer func() {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}()

		mockey.Mock((*os.File).Read).To(func(f *os.File, p []byte) (int, error) {
			return 0, os.ErrClosed
		}).Build()

		msgs := make(chan Message, 1)
		err = readFollow(tmp, time.Unix(0, 0), msgs, nil)
		require.NoError(t, err)
		_, ok := <-msgs
		require.False(t, ok)
	})
}

func TestReadFollow_UnexpectedError_WithMockey(t *testing.T) {
	mockey.PatchConvey("readFollow returns error on unexpected read error", t, func() {
		tmp, err := os.CreateTemp("", "kmsg")
		require.NoError(t, err)
		defer func() {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}()

		mockey.Mock((*os.File).Read).To(func(f *os.File, p []byte) (int, error) {
			return 0, errors.New("read failed")
		}).Build()

		msgs := make(chan Message, 1)
		err = readFollow(tmp, time.Unix(0, 0), msgs, nil)
		require.Error(t, err)
	})
}

func TestReadFollow_DeduperSkipsDuplicates_WithMockey(t *testing.T) {
	mockey.PatchConvey("readFollow skips duplicate messages", t, func() {
		tmp, err := os.CreateTemp("", "kmsg")
		require.NoError(t, err)
		defer func() {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}()

		var calls int32
		mockey.Mock((*os.File).Read).To(func(f *os.File, p []byte) (int, error) {
			switch atomic.AddInt32(&calls, 1) {
			case 1:
				line := []byte("6,1,100,-;dup-line")
				copy(p, line)
				return len(line), nil
			case 2:
				line := []byte("6,2,101,-;dup-line")
				copy(p, line)
				return len(line), nil
			default:
				return 0, io.EOF
			}
		}).Build()

		msgs := make(chan Message, 2)
		err = readFollow(tmp, time.Unix(0, 0), msgs, newDeduper(time.Minute, time.Minute))
		require.NoError(t, err)

		var collected []Message
		for msg := range msgs {
			collected = append(collected, msg)
		}
		require.Len(t, collected, 1)
		require.Equal(t, "dup-line", collected[0].Message)
	})
}
