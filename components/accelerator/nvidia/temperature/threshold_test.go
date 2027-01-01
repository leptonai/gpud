// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package temperature

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSetDefaultMarginThreshold(t *testing.T) {
	original := GetDefaultThresholds()
	defer SetDefaultMarginThreshold(original)

	SetDefaultMarginThreshold(Thresholds{CelsiusSlowdownMargin: 7})
	assert.Equal(t, int32(7), GetDefaultThresholds().CelsiusSlowdownMargin)

	SetDefaultMarginThreshold(Thresholds{CelsiusSlowdownMargin: -3})
	assert.Equal(t, int32(0), GetDefaultThresholds().CelsiusSlowdownMargin)
}
