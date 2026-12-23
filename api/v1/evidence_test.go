package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEvaluationWireCompatibility(t *testing.T) {
	for _, tc := range []struct {
		value Evaluation
		want  string
	}{{Evaluation{}, `{}`}, {Evaluated(), `{"evaluated":true}`}, {NotEvaluated(NotEvaluatedNoData), `{"evaluated":false,"not_evaluated_reason":"no_data_yet"}`}} {
		b, err := json.Marshal(tc.value)
		require.NoError(t, err)
		require.JSONEq(t, tc.want, string(b))
	}
}
func TestAffectedGPUsDeterministic(t *testing.T) {
	s := HealthState{Reason: "fault on GPU-b", ExtraInfo: map[string]string{"data": "retained"}}
	s.SetAffectedGPUs("GPU-b", "GPU-a", "GPU-a", "")
	require.JSONEq(t, `["GPU-a","GPU-b"]`, s.ExtraInfo["gpu_uuids"])
	require.Equal(t, "retained", s.ExtraInfo["data"])
	require.Contains(t, s.Reason, "GPU-a")
}
func TestPlatformZeroCoordinatesRemainPresent(t *testing.T) {
	zero := uint8(0)
	b, err := json.Marshal(GPUPlatformInfo{SlotNumber: &zero, ModuleID: &zero})
	require.NoError(t, err)
	require.Contains(t, string(b), `"slotNumber":0`)
	require.Contains(t, string(b), `"moduleId":0`)
	require.NotContains(t, string(b), `"trayIndex"`)
}

func TestAffectedGPUsEmptyIdentifiers(t *testing.T) {
	for _, tc := range []struct {
		name string
		ids  []string
		info map[string]string
	}{
		{name: "no arguments with nil metadata"},
		{name: "empty identifiers with existing metadata", ids: []string{"", ""}, info: map[string]string{"gpu_uuids": `["GPU-existing"]`, "data": "retained"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := HealthState{Reason: "existing reason", ExtraInfo: tc.info}
			s.SetAffectedGPUs(tc.ids...)
			require.Equal(t, "existing reason", s.Reason)
			if tc.info == nil {
				require.Nil(t, s.ExtraInfo)
			} else {
				require.Equal(t, map[string]string{"gpu_uuids": `["GPU-existing"]`, "data": "retained"}, s.ExtraInfo)
			}
		})
	}
}

func TestAffectedGPUsInitializesExtraInfo(t *testing.T) {
	s := HealthState{Reason: "fault on GPU-b"}
	ids := []string{"GPU-b", "GPU-a", "GPU-a", ""}
	s.SetAffectedGPUs(ids...)
	require.Equal(t, []string{"GPU-b", "GPU-a", "GPU-a", ""}, ids)
	require.NotNil(t, s.ExtraInfo)
	require.JSONEq(t, `["GPU-a","GPU-b"]`, s.ExtraInfo["gpu_uuids"])
	require.Equal(t, "fault on GPU-b (GPUs: GPU-a)", s.Reason)
}
