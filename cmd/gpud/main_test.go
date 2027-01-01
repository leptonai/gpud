// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/version"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestMain_VersionSuccess(t *testing.T) {
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	oldArgs, oldStdout := os.Args, os.Stdout
	t.Cleanup(func() {
		os.Args = oldArgs
		os.Stdout = oldStdout
		_ = reader.Close()
		_ = writer.Close()
	})
	os.Args = []string{"gpud", "--version"}
	os.Stdout = writer

	mockey.PatchConvey("version exits successfully", t, func() {
		var exitCodes []int
		mockey.Mock(os.Exit).To(func(code int) {
			exitCodes = append(exitCodes, code)
		}).Build()

		main()
		require.NoError(t, writer.Close())
		output, err := io.ReadAll(reader)
		require.NoError(t, err)
		assert.Equal(t, []int{0}, exitCodes)
		assert.Contains(t, string(output), version.Version)
	})
}

func TestRun_JSONCommandErrorWritesJSONOnly(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	exitCode := run(
		[]string{"gpud", "machine-info", "--output-format", "json", "--log-level", "invalid-level"},
		&stdout,
		&stderr,
	)

	require.Equal(t, 1, exitCode)
	assert.Empty(t, stderr.String())

	var payload map[string]map[string]string
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &payload))
	require.Contains(t, payload, "error")
	assert.Equal(t, "invalid_log_level", payload["error"]["code"])
	assert.NotEmpty(t, payload["error"]["message"])
}

func TestRun_NonJSONErrorWritesStderr(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	exitCode := run(
		[]string{"gpud", "machine-info", "--log-level", "invalid-level"},
		&stdout,
		&stderr,
	)

	require.Equal(t, 1, exitCode)
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "invalid-level")
}

func TestRun_JSONCommandErrorWriteFailure(t *testing.T) {
	var stderr bytes.Buffer

	exitCode := run(
		[]string{"gpud", "machine-info", "--output-format", "json", "--log-level", "invalid-level"},
		failingWriter{},
		&stderr,
	)

	require.Equal(t, 1, exitCode)
	assert.Contains(t, stderr.String(), "write failed")
}
