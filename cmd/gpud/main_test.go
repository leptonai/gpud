package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func TestRun_ScanJSONCommandErrorWritesJSONOnly(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	exitCode := run(
		[]string{"gpud", "scan", "--output-format", "json", "--log-level", "invalid-level"},
		&stdout,
		&stderr,
	)

	require.Equal(t, 1, exitCode)
	assert.Empty(t, stderr.String())

	var payload map[string]map[string]string
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &payload))
	require.Contains(t, payload, "error")
	assert.Equal(t, "scan_failed", payload["error"]["code"])
	assert.NotEmpty(t, payload["error"]["message"])
}

func TestRun_ScanFlagErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantJSON bool
	}{
		{"invalid integer", []string{"scan", "--output-format", "json", "--gpu-count", "bad"}, true},
		{"format after invalid flag", []string{"s", "--bad-flag", "--output-format=JSON"}, true},
		{"plain", []string{"check", "--gpu-count", "bad"}, false},
		{"after flag terminator", []string{"scan", "--gpu-count", "bad", "--", "--output-format=json"}, false},
		{"format is another flag's value", []string{"scan", "--gpu-product-name", "--output-format=json", "--gpu-count", "bad"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			require.Equal(t, 1, run(append([]string{"gpud"}, tc.args...), &stdout, &stderr))
			if tc.wantJSON {
				var payload struct {
					Error struct{ Code, Message string }
				}
				require.NoError(t, json.Unmarshal(stdout.Bytes(), &payload))
				assert.Equal(t, "scan_failed", payload.Error.Code)
				assert.NotEmpty(t, payload.Error.Message)
				assert.Empty(t, stderr.String())
				return
			}
			assert.Contains(t, stdout.String(), "Incorrect Usage:")
			assert.NotEmpty(t, stderr.String())
		})
	}
}

// Start a fresh process to catch logs from package initialization and scan
// setup that bypass the CLI writers used by the in-process tests.
func TestScanJSONProcessStreams(t *testing.T) {
	const helper = "GPUD_TEST_SCAN_PROCESS"
	if os.Getenv(helper) == "1" {
		os.Exit(run([]string{
			"gpud", "scan", "--output-format=json", "--log-level=debug",
			"--os-blocked-process-name-regexes=", "--os-blocked-process-persistence-threshold=1",
			"--nfs-checker-configs=invalid",
		}, os.Stdout, os.Stderr))
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestScanJSONProcessStreams$")
	cmd.Env = append(os.Environ(), helper+"=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var exitErr *exec.ExitError
	require.ErrorAs(t, cmd.Run(), &exitErr)
	require.Equal(t, 1, exitErr.ExitCode())
	require.Empty(t, stderr.String())
	var payload struct {
		Error struct{ Code, Message string }
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &payload))
	require.Equal(t, "scan_failed", payload.Error.Code)
	require.Contains(t, payload.Error.Message, "invalid character")
}
