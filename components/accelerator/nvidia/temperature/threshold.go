// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package temperature

import (
	"sync"

	"github.com/leptonai/gpud/pkg/log"
)

// Thresholds defines the temperature thresholds used for health evaluation.
type Thresholds struct {
	// CelsiusSlowdownMargin is the minimum thermal margin (°C) before marking the GPU as degraded.
	CelsiusSlowdownMargin int32 `json:"celsius_slowdown_margin"`
}

// ThresholdCelsiusSlowdownMargin is the default thermal margin threshold.
// A value of zero disables margin-based alerts.
const ThresholdCelsiusSlowdownMargin int32 = 0

var (
	defaultThresholdsMU sync.RWMutex
	defaultThresholds   = Thresholds{
		CelsiusSlowdownMargin: ThresholdCelsiusSlowdownMargin,
	}
)

// GetDefaultThresholds returns the default temperature thresholds.
func GetDefaultThresholds() Thresholds {
	defaultThresholdsMU.RLock()
	defer defaultThresholdsMU.RUnlock()
	return defaultThresholds
}

// SetDefaultMarginThreshold sets the default margin threshold configuration.
func SetDefaultMarginThreshold(threshold Thresholds) {
	if threshold.CelsiusSlowdownMargin < 0 {
		log.Logger.Warnw("invalid negative temperature margin threshold, treating as 0", "degraded_celsius", threshold.CelsiusSlowdownMargin)
		threshold.CelsiusSlowdownMargin = 0
	}

	log.Logger.Infow("setting default temperature margin threshold", "degraded_celsius", threshold.CelsiusSlowdownMargin)

	defaultThresholdsMU.Lock()
	defer defaultThresholdsMU.Unlock()
	defaultThresholds = threshold
}
