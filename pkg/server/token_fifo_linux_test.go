package server

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

func TestWriteTokenFIFOReplacedWithRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token.fifo")
	require.NoError(t, syscall.Mkfifo(path, 0600))
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.WriteFile(path, nil, 0600))

	require.ErrorContains(t, writeTokenToFIFO("secret", path, info, false), "token path is not a FIFO")
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Empty(t, contents)
}

func TestTryWriteTokenRequiresPrivateFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token.fifo")
	require.NoError(t, syscall.Mkfifo(path, 0600))
	require.NoError(t, os.Chmod(path, 0666))

	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Close(fd) })

	const token = "private-session-token"
	require.ErrorContains(t, TryWriteToken(token, path), "token FIFO must be private and owned by the daemon user or root")
	require.NoError(t, os.Chmod(path, 0600))
	require.NoError(t, TryWriteToken(token, path))
	buffer := make([]byte, 128)
	n, err := syscall.Read(fd, buffer)
	require.NoError(t, err)
	require.Equal(t, token, string(buffer[:n]))

	require.ErrorIs(t, TryWriteToken(token, filepath.Join(t.TempDir(), "missing.fifo")), os.ErrNotExist)
}
