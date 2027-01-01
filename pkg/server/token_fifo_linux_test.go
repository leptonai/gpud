// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestWriteTokenTimesOutWithStalledReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token.fifo")
	s := &Server{fifoPath: path}
	pipe, err := s.openTokenFIFO(path)
	require.NoError(t, err)
	t.Cleanup(s.Stop)

	capacity, err := unix.FcntlInt(pipe.Fd(), unix.F_GETPIPE_SZ, 0)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- WriteToken(strings.Repeat("x", capacity+1), path) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("credential handoff blocked on a full FIFO")
	}
}
