// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scan

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	cmdcommon "github.com/leptonai/gpud/cmd/common"
	"github.com/leptonai/gpud/components"
	nvidiaprocesses "github.com/leptonai/gpud/components/accelerator/nvidia/processes"
	"github.com/leptonai/gpud/components/all"
	pkgfirmware "github.com/leptonai/gpud/pkg/firmware"
	pkgmachineinfo "github.com/leptonai/gpud/pkg/machine-info"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/providers"
)

// mockCheckResult implements the components.CheckResult interface for testing
type mockCheckResult struct {
	componentName   string
	summary         string
	healthStateType apiv1.HealthStateType
	stringOutput    string
	queryError      string
	extraInfo       map[string]string
	actions         *apiv1.SuggestedActions
}

func (m *mockCheckResult) ComponentName() string {
	return m.componentName
}

func (m *mockCheckResult) String() string {
	return m.stringOutput
}

func (m *mockCheckResult) Summary() string {
	return m.summary
}

func (m *mockCheckResult) HealthStateType() apiv1.HealthStateType {
	return m.healthStateType
}

func (m *mockCheckResult) HealthStates() apiv1.HealthStates {
	return apiv1.HealthStates{
		{
			Component:        m.componentName,
			Health:           m.healthStateType,
			Reason:           m.summary,
			Error:            m.queryError,
			ExtraInfo:        m.extraInfo,
			SuggestedActions: m.actions,
		},
	}
}

func TestScan(t *testing.T) {
	if os.Getenv("TEST_GPUD_SCAN") != "true" {
		t.Skip("skipping scan test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := Scan(ctx); err != nil {
		t.Logf("error scanning: %+v", err)
	}
}

func TestPrintSummary(t *testing.T) {
	tests := []struct {
		name           string
		checkResult    components.CheckResult
		expectedOutput string
	}{
		{
			name: "query failure retains recovery evidence",
			checkResult: &mockCheckResult{
				componentName:   "memory-repair",
				summary:         "error getting memory repair status",
				healthStateType: apiv1.HealthStateTypeUnhealthy,
				queryError:      "GPU requires reset",
				actions:         &apiv1.SuggestedActions{Description: "reset required", RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}},
			},
			expectedOutput: fmt.Sprintf("%s error getting memory repair status\n\nmemory-repair error: GPU requires reset\nmemory-repair suggested actions: [%s] reset required\n", cmdcommon.WarningSign, apiv1.RepairActionTypeRebootSystem),
		},
		{
			name: "healthy result",
			checkResult: &mockCheckResult{
				componentName:   "test-component",
				summary:         "All systems operational",
				healthStateType: apiv1.HealthStateTypeHealthy,
				stringOutput:    "Component details go here",
			},
			expectedOutput: fmt.Sprintf(
				"%s %s\n%s\n",
				cmdcommon.CheckMark,
				"All systems operational",
				"Component details go here",
			),
		},
		{
			name: "unhealthy result",
			checkResult: &mockCheckResult{
				componentName:   "test-component",
				summary:         "System error detected",
				healthStateType: apiv1.HealthStateTypeUnhealthy,
				stringOutput:    "Error details go here",
			},
			expectedOutput: fmt.Sprintf(
				"%s %s\n%s\n",
				cmdcommon.WarningSign,
				"System error detected",
				"Error details go here",
			),
		},
		{
			name: "degraded result",
			checkResult: &mockCheckResult{
				componentName:   "test-component",
				summary:         "Performance degraded",
				healthStateType: apiv1.HealthStateTypeDegraded,
				stringOutput:    "Degradation details go here",
			},
			expectedOutput: fmt.Sprintf(
				"%s %s\n%s\n",
				cmdcommon.WarningSign,
				"Performance degraded",
				"Degradation details go here",
			),
		},
		{
			name: "initializing result",
			checkResult: &mockCheckResult{
				componentName:   "test-component",
				summary:         "System initializing",
				healthStateType: apiv1.HealthStateTypeInitializing,
				stringOutput:    "Initialization details go here",
			},
			expectedOutput: fmt.Sprintf(
				"%s %s\n%s\n",
				cmdcommon.WarningSign,
				"System initializing",
				"Initialization details go here",
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Capture stdout
			oldStdout := os.Stdout
			r, w, _ := os.Pipe()
			os.Stdout = w

			// Call the function
			printSummary(tt.checkResult)

			// Restore stdout and get the output
			_ = w.Close()
			os.Stdout = oldStdout
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(r)
			output := buf.String()

			// Verify the output
			assert.Equal(t, tt.expectedOutput, output)
		})
	}
}

func TestWriteJSONScanReport(t *testing.T) {
	check := &mockCheckResult{
		componentName:   "memory-repair",
		summary:         "GPU requires reset",
		healthStateType: apiv1.HealthStateTypeUnhealthy,
		queryError:      "NVML query failed",
		actions: &apiv1.SuggestedActions{
			Description:   "reset required",
			RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem},
		},
	}
	report := jsonScanReport{
		MachineInfo: &apiv1.MachineInfo{},
		Components:  []jsonScanComponent{toJSONScanComponent(check)},
	}

	var stdout bytes.Buffer
	require.NoError(t, writeJSONScanReport(&stdout, report))
	require.True(t, json.Valid(stdout.Bytes()))

	var decoded jsonScanReport
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &decoded))
	require.Len(t, decoded.Components, 1)
	got := decoded.Components[0]
	assert.Equal(t, "memory-repair", got.Component)
	assert.Equal(t, apiv1.HealthStateTypeUnhealthy, got.Health)
	assert.Equal(t, "GPU requires reset", got.Summary)
	require.Len(t, got.States, 1)
	assert.Equal(t, "NVML query failed", got.States[0].Error)
	require.NotNil(t, got.States[0].SuggestedActions)
	assert.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, got.States[0].SuggestedActions.RepairActions)
}

func TestScanJSONOmitsGPUProcessDiagnostics(t *testing.T) {
	check := &mockCheckResult{
		componentName:   nvidiaprocesses.Name,
		healthStateType: apiv1.HealthStateTypeUnhealthy,
		queryError:      "device query failed",
		extraInfo:       map[string]string{"data": `{"cmd_args":["worker","--token=fixture-secret"]}`},
	}
	var out bytes.Buffer
	report := jsonScanReport{Components: []jsonScanComponent{toJSONScanComponent(check)}}
	require.NoError(t, writeJSONScanReport(&out, report))
	assert.NotContains(t, out.String(), "fixture-secret")
	assert.NotContains(t, out.String(), "extra_info")
	assert.Equal(t, check.queryError, report.Components[0].States[0].Error)

	check.extraInfo["gpu_uuids"] = `["GPU-a"]`
	check.extraInfo["workload"] = "fixture-secret"
	assert.Equal(t, map[string]string{"gpu_uuids": `["GPU-a"]`}, toJSONScanComponent(check).States[0].ExtraInfo)
	assert.Contains(t, check.extraInfo["data"], "fixture-secret")
	check.componentName = "another-component"
	assert.Equal(t, check.extraInfo, toJSONScanComponent(check).States[0].ExtraInfo)
}

func TestWriteJSONScanReportEmptyComponents(t *testing.T) {
	var stdout bytes.Buffer
	require.NoError(t, writeJSONScanReport(&stdout, jsonScanReport{
		Components: []jsonScanComponent{},
	}))
	assert.Contains(t, stdout.String(), `"components":[]`)
	assert.True(t, json.Valid(stdout.Bytes()))
}

func TestScanJSONOutputContainsOnlyJSON(t *testing.T) {
	mockey.PatchConvey("one-shot scan JSON output", t, func() {
		mockey.Mock(nvidianvml.New).Return(nvidianvml.NewNoOp(), nil).Build()
		mockey.Mock(pkgfirmware.RefreshWithin).Return(true).Build()
		mockey.Mock(pkgmachineinfo.GetMachineInfo).Return(&apiv1.MachineInfo{}, nil).Build()
		mockey.Mock(all.All).Return([]all.Component{}).Build()

		originalProvider := getProvider
		getProvider = func(context.Context, string) *providers.Info { return nil }
		defer func() { getProvider = originalProvider }()

		capture, err := os.CreateTemp(t.TempDir(), "report")
		require.NoError(t, err)
		originalStdout := os.Stdout
		os.Stdout = capture
		defer func() {
			os.Stdout = originalStdout
			_ = capture.Close()
		}()
		require.NoError(t, Scan(context.Background(), WithJSONOutput(true)))
		data, err := os.ReadFile(capture.Name())
		require.NoError(t, err)
		var report jsonScanReport
		require.NoError(t, json.Unmarshal(data, &report))
		assert.NotNil(t, report.MachineInfo)
		assert.Empty(t, report.Components)
	})
}

// scanJSONTestComponent replaces the health check methods used by Scan.
// Other Component methods are not called by the one-shot scan path.
type scanJSONTestComponent struct {
	components.Component
	supported bool
	result    components.CheckResult
}

func (c *scanJSONTestComponent) IsSupported() bool {
	return c.supported
}

func (c *scanJSONTestComponent) Check() components.CheckResult {
	return c.result
}

func TestScanJSONOutputPreservesComponentResults(t *testing.T) {
	mockey.PatchConvey("scan emits only JSON with component results", t, func() {
		mockey.Mock(nvidianvml.New).Return(nvidianvml.NewNoOp(), nil).Build()
		mockey.Mock(pkgfirmware.RefreshWithin).Return(true).Build()
		mockey.Mock(pkgmachineinfo.GetMachineInfo).Return(&apiv1.MachineInfo{}, nil).Build()

		healthy := &mockCheckResult{
			componentName:   "healthy-check",
			summary:         "All checks passed",
			healthStateType: apiv1.HealthStateTypeHealthy,
			stringOutput:    "human-readable details should not be printed",
		}
		unhealthy := &mockCheckResult{
			componentName:   "memory-repair",
			summary:         "GPU requires reset",
			healthStateType: apiv1.HealthStateTypeUnhealthy,
			stringOutput:    "unhealthy human-readable details should not be printed",
			queryError:      "NVML query failed",
			actions: &apiv1.SuggestedActions{
				Description:   "reset required",
				RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem},
			},
		}
		mockey.Mock(all.All).Return([]all.Component{
			{
				Name: "healthy-check",
				InitFunc: func(*components.GPUdInstance) (components.Component, error) {
					return &scanJSONTestComponent{supported: true, result: healthy}, nil
				},
			},
			{
				Name: "memory-repair",
				InitFunc: func(*components.GPUdInstance) (components.Component, error) {
					return &scanJSONTestComponent{supported: true, result: unhealthy}, nil
				},
			},
			{
				Name: "unsupported-check",
				InitFunc: func(*components.GPUdInstance) (components.Component, error) {
					return &scanJSONTestComponent{supported: false, result: healthy}, nil
				},
			},
		}).Build()

		originalProvider := getProvider
		getProvider = func(context.Context, string) *providers.Info { return nil }
		defer func() { getProvider = originalProvider }()

		// Capture direct prints separately so they cannot bypass the selected writer.
		originalStdout := os.Stdout
		capture, err := os.CreateTemp(t.TempDir(), "stdout")
		require.NoError(t, err)
		os.Stdout = capture
		defer func() {
			os.Stdout = originalStdout
			_ = capture.Close()
		}()

		var stdout bytes.Buffer
		require.NoError(t, Scan(context.Background(), WithJSONWriter(&stdout)))
		info, err := capture.Stat()
		require.NoError(t, err)
		assert.Zero(t, info.Size())
		// json.Valid rejects log prefixes, extra JSON documents, and trailing text.
		require.True(t, json.Valid(stdout.Bytes()), stdout.String())
		assert.NotContains(t, stdout.String(), cmdcommon.CheckMark)
		assert.NotContains(t, stdout.String(), cmdcommon.WarningSign)
		assert.NotContains(t, stdout.String(), "human-readable details should not be printed")

		var report jsonScanReport
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &report))
		require.NotNil(t, report.MachineInfo)
		require.Len(t, report.Components, 2, "unsupported components must be skipped")

		gotHealthy := report.Components[0]
		assert.Equal(t, "healthy-check", gotHealthy.Component)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, gotHealthy.Health)
		assert.Equal(t, "All checks passed", gotHealthy.Summary)
		require.Len(t, gotHealthy.States, 1)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, gotHealthy.States[0].Health)

		gotUnhealthy := report.Components[1]
		assert.Equal(t, "memory-repair", gotUnhealthy.Component)
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, gotUnhealthy.Health)
		assert.Equal(t, "GPU requires reset", gotUnhealthy.Summary)
		require.Len(t, gotUnhealthy.States, 1)
		state := gotUnhealthy.States[0]
		assert.Equal(t, "memory-repair", state.Component)
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
		assert.Equal(t, "GPU requires reset", state.Reason)
		assert.Equal(t, "NVML query failed", state.Error)
		require.NotNil(t, state.SuggestedActions)
		assert.Equal(t, "reset required", state.SuggestedActions.Description)
		assert.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, state.SuggestedActions.RepairActions)
	})
}
