// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scan

import (
	"testing"

	"github.com/stretchr/testify/assert"

	infinibandtypes "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"

	"github.com/leptonai/gpud/components"
)

func TestApplyOpts(t *testing.T) {
	t.Run("default values", func(t *testing.T) {
		op := &Op{}
		err := op.applyOpts([]OpOption{})

		assert.NoError(t, err)
		assert.False(t, op.debug)
	})

	t.Run("with debug", func(t *testing.T) {
		op := &Op{}
		err := op.applyOpts([]OpOption{WithDebug(true)})

		assert.NoError(t, err)
		assert.True(t, op.debug)
	})
}

func TestWithDebug(t *testing.T) {
	opt := WithDebug(true)
	op := &Op{}
	opt(op)

	assert.True(t, op.debug)
}

func TestWithFailureInjector(t *testing.T) {
	tests := []struct {
		name     string
		injector *components.FailureInjector
	}{
		{
			name:     "nil injector",
			injector: nil,
		},
		{
			name: "empty injector",
			injector: &components.FailureInjector{
				GPUUUIDsWithRowRemappingPending: []string{},
				GPUUUIDsWithRowRemappingFailed:  []string{},
			},
		},
		{
			name: "injector with UUIDs",
			injector: &components.FailureInjector{
				GPUUUIDsWithRowRemappingPending: []string{"GPU-12345678-1234-1234-1234-123456789012"},
				GPUUUIDsWithRowRemappingFailed:  []string{"GPU-87654321-4321-4321-4321-210987654321"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := &Op{}
			option := WithFailureInjector(tt.injector)
			option(op)

			assert.Equal(t, tt.injector, op.failureInjector)
		})
	}
}

func TestWithInfinibandExpectedPortStates(t *testing.T) {
	tests := []struct {
		name   string
		states infinibandtypes.ExpectedPortStates
	}{
		{
			name:   "configured inventory",
			states: infinibandtypes.ExpectedPortStates{AtLeastPorts: 8, AtLeastRate: 400},
		},
		{
			name:   "explicit zero disables threshold",
			states: infinibandtypes.ExpectedPortStates{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := &Op{}
			WithInfinibandExpectedPortStates(tt.states)(op)

			if assert.NotNil(t, op.infinibandExpectedPortStates) {
				assert.Equal(t, tt.states, *op.infinibandExpectedPortStates)
			}
		})
	}
}
