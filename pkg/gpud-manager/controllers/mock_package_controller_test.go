// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/process"
)

type stubProcess struct {
	started  bool
	closed   bool
	startErr error
	stdout   io.Reader
	stderr   io.Reader
	waitCh   chan error
}

func (s *stubProcess) Start(context.Context) error                                   { s.started = true; return s.startErr }
func (s *stubProcess) Started() bool                                                 { return s.started }
func (s *stubProcess) StartAndWaitForCombinedOutput(context.Context) ([]byte, error) { return nil, nil }
func (s *stubProcess) Close(context.Context) error                                   { s.closed = true; return nil }
func (s *stubProcess) Closed() bool                                                  { return s.closed }
func (s *stubProcess) Wait() <-chan error                                            { return s.waitCh }
func (s *stubProcess) PID() int32                                                    { return 0 }
func (s *stubProcess) ExitCode() int32                                               { return 0 }
func (s *stubProcess) StdoutReader() io.Reader                                       { return s.stdout }
func (s *stubProcess) StderrReader() io.Reader                                       { return s.stderr }

func newStubProcess(output string) *stubProcess {
	ch := make(chan error)
	close(ch)
	return &stubProcess{
		stdout: strings.NewReader(output),
		stderr: strings.NewReader(""),
		waitCh: ch,
	}
}

func TestRunCommand_ProcessNewErrorWithMockey(t *testing.T) {
	mockey.PatchConvey("runCommand returns process.New error", t, func() {
		mockey.Mock(process.New).To(func(opts ...process.OpOption) (process.Process, error) {
			return nil, errors.New("new failed")
		}).Build()

		err := runCommand(context.Background(), "/tmp/script.sh", "version", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "new failed")
	})
}

func TestRunCommand_StartErrorWithMockey(t *testing.T) {
	mockey.PatchConvey("runCommand returns start error", t, func() {
		mockey.Mock(process.New).To(func(opts ...process.OpOption) (process.Process, error) {
			proc := newStubProcess("")
			proc.startErr = errors.New("start failed")
			return proc, nil
		}).Build()

		err := runCommand(context.Background(), "/tmp/script.sh", "version", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "start failed")
	})
}

func TestRunCommand_OutputFileOpenErrorWithMockey(t *testing.T) {
	mockey.PatchConvey("runCommand returns error when output file cannot be created", t, func() {
		mockey.Mock(os.OpenFile).To(func(name string, flag int, perm os.FileMode) (*os.File, error) {
			return nil, errors.New("open failed")
		}).Build()

		err := runCommand(context.Background(), "/tmp/script.sh", "install", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "open failed")
	})
}

type cleanupErrorProcess struct {
	*stubProcess
	closeErr error
}

func (p *cleanupErrorProcess) Close(context.Context) error {
	p.closed = true
	return p.closeErr
}

func TestRunCommand_CleanupErrors(t *testing.T) {
	// This test replaces the global logger to inspect warnings. Isolate it from
	// background controller goroutines started by other tests in this package.
	const childEnv = "GPUD_TEST_RUN_COMMAND_CLEANUP_CHILD"
	if os.Getenv(childEnv) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRunCommand_CleanupErrors$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "isolated test failed:\n%s", output)
		return
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "script.sh")
	commandLog := filepath.Join(dir, "install.log")
	warningsLog := filepath.Join(dir, "warnings.json")

	config := log.DefaultLoggerConfig()
	config.OutputPaths = []string{warningsLog}
	originalLogger := log.Logger
	log.Logger = log.CreateLoggerWithConfig(config)
	defer func() { log.Logger = originalLogger }()

	waitErr := errors.New("injected wait failure")
	processCloseErr := errors.New("injected process close failure")
	fileCloseErr := errors.New("injected file close failure")
	proc := &cleanupErrorProcess{stubProcess: newStubProcess(""), closeErr: processCloseErr}
	proc.waitCh = make(chan error, 1)
	proc.waitCh <- waitErr

	processPatch := mockey.Mock(process.New).To(func(...process.OpOption) (process.Process, error) {
		return proc, nil
	}).Build()
	defer processPatch.UnPatch()

	var openedLog *os.File
	filePatch := mockey.Mock((*os.File).Close).
		When(func(f *os.File) bool { return f.Name() == commandLog }).
		To(func(f *os.File) error {
			openedLog = f
			return fileCloseErr
		}).Build()
	defer func() {
		filePatch.UnPatch()
		if openedLog != nil {
			_ = openedLog.Close()
		}
	}()

	err := runCommand(context.Background(), script, "install", nil)
	require.ErrorIs(t, err, waitErr)
	require.True(t, proc.started)
	require.True(t, proc.closed)
	require.NotNil(t, openedLog)

	contents, err := os.ReadFile(warningsLog)
	require.NoError(t, err)
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(contents)), "\n") {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		entries = append(entries, entry)
	}
	require.Len(t, entries, 2)
	assert.Equal(t, "failed to abort command", entries[0]["msg"])
	assert.Equal(t, processCloseErr.Error(), entries[0]["err"])
	assert.Equal(t, "failed to close log file", entries[1]["msg"])
	assert.Equal(t, fileCloseErr.Error(), entries[1]["error"])
}
