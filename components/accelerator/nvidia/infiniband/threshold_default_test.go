package infiniband

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
)

func TestSupportsInfinibandPortRate(t *testing.T) {
	tests := []struct {
		name           string
		gpuProductName string
		wantPorts      int
		wantRate       int
		wantErr        bool
	}{
		{
			name:           "GB200 GPU",
			gpuProductName: "NVIDIA GB200 NVL72",
			wantPorts:      4,
			wantRate:       400,
			wantErr:        false,
		},
		{
			name:           "GB200 lowercase",
			gpuProductName: "nvidia gb200 gpu",
			wantPorts:      4,
			wantRate:       400,
			wantErr:        false,
		},
		{
			name:           "B200 GPU",
			gpuProductName: "NVIDIA B200 GPU",
			wantPorts:      8,
			wantRate:       400,
			wantErr:        false,
		},
		{
			name:           "H100 GPU",
			gpuProductName: "NVIDIA H100 PCIe",
			wantPorts:      8,
			wantRate:       400,
			wantErr:        false,
		},
		{
			name:           "H100 SXM GPU",
			gpuProductName: "NVIDIA H100-SXM5-80GB",
			wantPorts:      8,
			wantRate:       400,
			wantErr:        false,
		},
		{
			name:           "H200 GPU",
			gpuProductName: "NVIDIA H200",
			wantPorts:      8,
			wantRate:       400,
			wantErr:        false,
		},
		{
			name:           "A100 GPU",
			gpuProductName: "NVIDIA A100-SXM4-80GB",
			wantPorts:      1,
			wantRate:       200,
			wantErr:        false,
		},
		{
			name:           "Case insensitive A100",
			gpuProductName: "nvidia a100",
			wantPorts:      1,
			wantRate:       200,
			wantErr:        false,
		},
		{
			name:           "unsupported GPU",
			gpuProductName: "NVIDIA K80",
			wantPorts:      0,
			wantRate:       0,
			wantErr:        true,
		},
		{
			name:           "empty product name",
			gpuProductName: "",
			wantPorts:      0,
			wantRate:       0,
			wantErr:        true,
		},
		{
			name:           "Unknown GPU T4",
			gpuProductName: "NVIDIA T4",
			wantPorts:      0,
			wantRate:       0,
			wantErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SupportsInfinibandPortRate(tt.gpuProductName)
			if tt.wantErr {
				assert.ErrorIs(t, err, ErrNoExpectedPortStates)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPorts, got.AtLeastPorts)
			assert.Equal(t, tt.wantRate, got.AtLeastRate)
		})
	}
}

func TestExpectedPortStatesIsZero(t *testing.T) {
	tests := []struct {
		name     string
		eps      *types.ExpectedPortStates
		expected bool
	}{
		{
			name:     "nil pointer",
			eps:      nil,
			expected: true,
		},
		{
			name:     "zero ports and zero rate",
			eps:      &types.ExpectedPortStates{AtLeastPorts: 0, AtLeastRate: 0},
			expected: true,
		},
		{
			name:     "negative ports and zero rate",
			eps:      &types.ExpectedPortStates{AtLeastPorts: -1, AtLeastRate: 0},
			expected: true,
		},
		{
			name:     "zero ports and positive rate",
			eps:      &types.ExpectedPortStates{AtLeastPorts: 0, AtLeastRate: 100},
			expected: true,
		},
		{
			name:     "positive ports and zero rate",
			eps:      &types.ExpectedPortStates{AtLeastPorts: 1, AtLeastRate: 0},
			expected: true,
		},
		{
			name:     "positive ports and positive rate",
			eps:      &types.ExpectedPortStates{AtLeastPorts: 1, AtLeastRate: 100},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.eps.IsZero()
			assert.Equal(t, tt.expected, result, "IsZero() returned unexpected result")
		})
	}
}

func TestGB300DefaultRequiresInfiniBandIntent(t *testing.T) {
	_, err := SupportsInfinibandPortRate("NVIDIA GB300 NVL72")
	require.ErrorIs(t, err, ErrNoExpectedPortStates)
	yes, no := true, false
	for _, tc := range []struct {
		configured  types.ExpectedPortStates
		ports, rate int
	}{
		{types.ExpectedPortStates{Enabled: &yes}, 4, 800},
		{types.ExpectedPortStates{}, 0, 0},
		{types.ExpectedPortStates{Enabled: &no, AtLeastPorts: 8, AtLeastRate: 400}, 0, 0},
		{types.ExpectedPortStates{Enabled: &yes, AtLeastPorts: 2, AtLeastRate: 400}, 2, 400},
		{types.ExpectedPortStates{Enabled: &yes, AtLeastPorts: 2}, 2, 0},
	} {
		got := resolveExpectedPortStates("NVIDIA GB300", tc.configured)
		require.Equal(t, tc.ports, got.AtLeastPorts)
		require.Equal(t, tc.rate, got.AtLeastRate)
	}
}

func TestH100EnabledUsesDefaultPortStates(t *testing.T) {
	yes := true
	got := resolveExpectedPortStates("NVIDIA H100", types.ExpectedPortStates{Enabled: &yes})

	require.NotNil(t, got.Enabled)
	assert.True(t, *got.Enabled)
	assert.Equal(t, 8, got.AtLeastPorts)
	assert.Equal(t, 400, got.AtLeastRate)
}
