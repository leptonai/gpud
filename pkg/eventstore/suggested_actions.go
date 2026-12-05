package eventstore

import (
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

	latestReboot := rebootEvents[0].Time
	for _, reboot := range rebootEvents[1:] {
		if reboot.Time.After(latestReboot) {
			latestReboot = reboot.Time
		}
	}
	latestFailure := failureEvents[0].Time
	for _, failure := range failureEvents[1:] {
		if failure.Time.After(latestFailure) {
			latestFailure = failure.Time
		}
	}
	if latestReboot.After(latestFailure) {
		log.Logger.Warnw("no failure event found after reboot -- suggesting none")
		return nil
	}

	failedBoots := make(map[time.Time]struct{})
	for _, failure := range failureEvents {
		var precedingBoot time.Time
		found := false
		for _, reboot := range rebootEvents {
			if reboot.Time.After(failure.Time) {
				continue
			}
			if !found || reboot.Time.After(precedingBoot) {
				precedingBoot = reboot.Time
				found = true
			}
		}
		if found {
			// Associate each failure only with the latest preceding boot. UTC
			// normalizes equal instants for map keys, including their location.
			failedBoots[precedingBoot.UTC()] = struct{}{}
		}
	}

	if len(failedBoots) >= maxRebootsBeforeInspection {
		log.Logger.Warnw("multiple reboot -> failures sequences found -- suggesting hw inspection", "failedBootCount", len(failedBoots), "failureEvents", len(failureEvents))
		return &apiv1.SuggestedActions{
			RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeHardwareInspection},
		}
	}
	return &apiv1.SuggestedActions{
		RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem},
	}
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
