// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	"github.com/leptonai/gpud/pkg/log"
)

var (
	// nothing specified for this machine, gpud MUST skip the ib check
	reasonNoThreshold   = "ports or rate threshold not set (skipped evaluation)"
	reasonNoIbPortData  = "no infiniband port data (skipped evaluation)"
	reasonNoIbPortIssue = "ok; no infiniband port issue"
)

// evaluateHealthStateWithThresholds evaluates the current infiniband port states against the thresholds
// and it DOES NOT take historical states into account.
//
// This function is called FIRST in the Check() sequence and sets:
// 1. cr.health - initial health state based on current thresholds
// 2. cr.thresholdsFailing - flag indicating if current state violates thresholds
//
// The thresholdsFailing flag is critical for the sticky window logic:
// - When true: all drop events are processed (Condition 1)
// - When false: drop events may still be processed via Conditions 2 & 3
//
// OLD BEHAVIOR (pre-sticky window):
// - If this function set health=Healthy, drop events would be completely ignored
// - This caused immediate Unhealthy→Healthy flips when ports recovered
//
// NEW BEHAVIOR (with sticky window):
//   - This function sets the initial state, but drop event processing (which runs
//     after this) can override it based on three conditions, preventing premature
//     recovery to Healthy state.
func evaluateHealthStateWithThresholds(thresholds types.ExpectedPortStates, ibports []types.IBPort, cr *checkResult) {
	// DO NOT auto-detect infiniband devices/PCI buses
	// strictly rely on the user-specified config.
	if thresholds.IsZero() {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.suggestedActions = nil
		cr.reason = reasonNoThreshold

		cr.unhealthyIBPorts = nil
		cr.thresholdsFailing = false

		cr.err = nil
		return
	}

	// just skip the evaluation
	if len(ibports) == 0 && thresholds.Enabled == nil {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = reasonNoIbPortData
		log.Logger.Warnw(cr.reason)
		cr.thresholdsFailing = false
		return
	}

	atLeastPorts := thresholds.AtLeastPorts
	atLeastRate := thresholds.AtLeastRate

	unhealthy, err := evaluatePortsAndRate(ibports, atLeastPorts, atLeastRate, thresholds.Enabled != nil && *thresholds.Enabled)
	if err != nil {
		cr.unhealthyIBPorts = unhealthy
		cr.health = apiv1.HealthStateTypeUnhealthy
		cr.reason = err.Error()
		cr.thresholdsFailing = true

		// NOTE: do not set suggested actions to "apiv1.RepairActionTypeHardwareInspection" here
		// since this port mismatch often self-recovers
		// "apiv1.RepairActionTypeHardwareInspection" is reserved for irrecoverable hardware issues

		return
	}

	cr.health = apiv1.HealthStateTypeHealthy
	cr.suggestedActions = nil
	cr.reason = reasonNoIbPortIssue

	cr.unhealthyIBPorts = nil
	cr.thresholdsFailing = false
}
