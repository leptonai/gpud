// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sxid

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

const invalidSXidInitEnv = "GPUD_TEST_SXID_INVALID_EVENT_TYPE"

// Package variables are initialized before init functions, allowing the child
// process to exercise the catalog validation during package initialization.
var _ = func() bool {
	if os.Getenv(invalidSXidInitEnv) == "1" {
		details[987654321] = Detail{EventType: ""}
	}
	return true
}()

func TestSXidInitRejectsUnknownEventType(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("find test executable: %v", err)
	}

	cmd := exec.Command(executable, "-test.run=^$")
	cmd.Env = append(os.Environ(), invalidSXidInitEnv+"=1")
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("child succeeded; want initialization panic; output: %s", output)
	}
	if _, ok := err.(*exec.ExitError); !ok {
		t.Fatalf("failed to run child: %v; output: %s", err, output)
	}
	if !strings.Contains(string(output), "panic: unknown event type for SXid 987654321") {
		t.Fatalf("child did not report the expected panic; output: %s", output)
	}
}

func TestDetailsValidation(t *testing.T) {
	for _, d := range details {
		// test critical/fatal errors must have repair actions
		if (d.EventType == "critical" || d.EventType == "fatal") && (d.SuggestedActionsByGPUd == nil || len(d.SuggestedActionsByGPUd.RepairActions) == 0) {
			t.Errorf("sxid %d has critical/fatal event type, but has no repair actions", d.SXid)
		}
		if d.SuggestedActionsByGPUd == nil {
			continue
		}
	}
}
