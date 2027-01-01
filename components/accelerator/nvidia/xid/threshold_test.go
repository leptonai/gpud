// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestDefaultThresholds(t *testing.T) {
	// Save original value and restore it after the test to avoid polluting other tests
	originalRebootThreshold := GetDefaultRebootThreshold()
	original := GetDefaultThresholds()
	t.Cleanup(func() {
		SetDefaultRebootThreshold(originalRebootThreshold)
		SetDefaultThresholds(original)
	})

	// Test default values
	assert.Equal(t, 2, DefaultRebootThreshold)
	assert.Equal(t, DefaultRebootThreshold, GetDefaultRebootThreshold())
	defaultThresholds := GetDefaultThresholds()
	assert.Empty(t, defaultThresholds.Overrides)

	// Test setting a global reboot threshold separately from per-XID overrides.
	SetDefaultRebootThreshold(4)
	assert.Equal(t, 4, GetDefaultRebootThreshold())
	SetDefaultRebootThreshold(0)
	assert.Equal(t, 2, GetDefaultRebootThreshold())

	// Test setting new override values.
	newThresholds := Thresholds{
		Overrides: map[int]ThresholdOverride{
			95: {RebootThreshold: 5},
		},
	}
	SetDefaultThresholds(newThresholds)

	updatedThresholds := GetDefaultThresholds()
	assert.Equal(t, 5, updatedThresholds.Overrides[95].RebootThreshold)
	assert.Len(t, updatedThresholds.Overrides, 1)
}

func TestRebootThresholdForXID(t *testing.T) {
	threshold := Thresholds{
		Overrides: map[int]ThresholdOverride{
			95: {RebootThreshold: 5},
		},
	}

	assert.Equal(t, 5, rebootThresholdForXID(95, DefaultRebootThreshold, threshold))
	assert.Equal(t, 2, rebootThresholdForXID(79, DefaultRebootThreshold, threshold))
	assert.Equal(t, 2, rebootThresholdForXID(95, DefaultRebootThreshold, Thresholds{}))

	t.Run("XID exceeds int range", func(t *testing.T) {
		// An unchecked conversion of maxIntValue + 1 would select this override.
		thresholds := Thresholds{Overrides: map[int]ThresholdOverride{
			-maxIntValue - 1: {RebootThreshold: 9},
		}}
		assert.Equal(t, 7, rebootThresholdForXID(uint64(maxIntValue)+1, 7, thresholds))
	})
}

func TestDefaultLookbackPeriod(t *testing.T) {
	// Save original value and restore it after the test to avoid polluting other tests.
	original := GetLookbackPeriod()
	t.Cleanup(func() {
		SetLookbackPeriod(original)
	})

	// Test setting and getting lookback period.
	newLookbackPeriod := 6 * time.Hour
	SetLookbackPeriod(newLookbackPeriod)
	assert.Equal(t, newLookbackPeriod, GetLookbackPeriod())
}
