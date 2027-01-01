// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package eventstore

import (
	"slices"
	"sort"
	"time"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/log"
)

// EvaluateSuggestedActions evaluates repair actions from recorded boots and failures.
// Each distinct boot with at least one failure before the next boot counts once
// toward maxRebootsBeforeInspection. Failures before the earliest recorded boot
// do not count. A boot after the latest failure clears the suggested action.
// Event order does not matter, and neither input slice is modified.
//
// It panics if failureEvents is empty. Thresholds less than one default to two.
func EvaluateSuggestedActions(
	rebootEvents Events,
	failureEvents Events,
	maxRebootsBeforeInspection int,
) *apiv1.SuggestedActions {
	if len(failureEvents) == 0 {
		panic("no failure event")
	}
	if maxRebootsBeforeInspection < 1 {
		maxRebootsBeforeInspection = 2
	}

	if len(rebootEvents) == 0 {
		log.Logger.Warnw("failure event found but no reboot event found -- suggesting reboot", "failureCount", len(failureEvents))
		return &apiv1.SuggestedActions{
			RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem},
		}
	}

	bootTimes := distinctBootTimes(rebootEvents)

	failedBoots := make([]bool, len(bootTimes))
	failedBootCount := 0
	for i := range failureEvents {
		// The failure belongs to the last boot at or before its timestamp.
		failureTime := failureEvents[i].Time
		boot := sort.Search(len(bootTimes), func(j int) bool {
			return bootTimes[j].After(failureTime)
		}) - 1
		if boot >= 0 && !failedBoots[boot] {
			failedBoots[boot] = true
			failedBootCount++
		}
	}

	if !failedBoots[len(bootTimes)-1] {
		log.Logger.Warnw("no failure event found after reboot -- suggesting none")
		return nil
	}
	if failedBootCount >= maxRebootsBeforeInspection {
		log.Logger.Warnw("failed boot count reached inspection threshold", "failedBootCount", failedBootCount, "threshold", maxRebootsBeforeInspection)
		return &apiv1.SuggestedActions{
			RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeHardwareInspection},
		}
	}
	return &apiv1.SuggestedActions{
		RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem},
	}
}

// Keep the earliest timestamp observed for each boot ID. Legacy records only
// identify a boot by timestamp.
func distinctBootTimes(boots Events) []time.Time {
	firstByID := make(map[string]time.Time)
	identifiedTimes := make(map[time.Time]bool)
	for _, boot := range boots {
		id := boot.ExtraInfo[BootIDKey]
		if id == "" {
			continue
		}
		start := boot.Time.UTC()
		identifiedTimes[start] = true
		if first, ok := firstByID[id]; !ok || start.Before(first) {
			firstByID[id] = start
		}
	}
	times := make([]time.Time, 0, len(boots))
	for _, start := range firstByID {
		times = append(times, start)
	}
	// A legacy row can share the timestamp of any observation of a known boot,
	// including a later timestamp discarded when we selected its earliest start.
	for _, boot := range boots {
		if start := boot.Time.UTC(); !identifiedTimes[start] {
			times = append(times, start)
		}
	}
	slices.SortFunc(times, time.Time.Compare)
	return slices.Compact(times)
}

// AggregateSuggestedActions combines multiple suggested actions with priority rules.
// If any action suggests HW_INSPECTION, that takes priority over SYSTEM_REBOOT.
// This allows components to evaluate multiple failure types and get a single recommendation.
func AggregateSuggestedActions(allActions []*apiv1.SuggestedActions) *apiv1.SuggestedActions {
	if len(allActions) == 0 {
		return nil
	}

	// Check if any action suggests hardware inspection
	hasHardwareInspection := false
	hasReboot := false

	for _, action := range allActions {
		if action == nil || len(action.RepairActions) == 0 {
			continue
		}

		for _, repairAction := range action.RepairActions {
			switch repairAction {
			case apiv1.RepairActionTypeHardwareInspection:
				hasHardwareInspection = true
			case apiv1.RepairActionTypeRebootSystem:
				hasReboot = true
			}
		}
	}

	// Priority order: HW_INSPECTION > REBOOT > nil
	if hasHardwareInspection {
		return &apiv1.SuggestedActions{
			RepairActions: []apiv1.RepairActionType{
				apiv1.RepairActionTypeHardwareInspection,
			},
		}
	}

	if hasReboot {
		return &apiv1.SuggestedActions{
			RepairActions: []apiv1.RepairActionType{
				apiv1.RepairActionTypeRebootSystem,
			},
		}
	}

	// No meaningful actions suggested
	return nil
}
