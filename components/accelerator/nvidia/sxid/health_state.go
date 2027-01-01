// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sxid

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/log"
)

const (
	healthStateHealthy   = 0
	healthStateDegraded  = 1
	healthStateUnhealthy = 2
)

func translateToStateHealth(health int) apiv1.HealthStateType {
	switch health {
	case healthStateHealthy:
		return apiv1.HealthStateTypeHealthy
	case healthStateDegraded:
		return apiv1.HealthStateTypeDegraded
	case healthStateUnhealthy:
		return apiv1.HealthStateTypeUnhealthy
	default:
		return apiv1.HealthStateTypeHealthy
	}
}

// evolveHealthyState resolves the state of the SXID error component.
// note: assume events are sorted by time in descending order
func evolveHealthyState(events eventstore.Events) (ret apiv1.HealthState) {
	return evolveHealthyStateWithThresholds(events, DefaultRebootThreshold, GetDefaultThresholds())
}

func evolveHealthyStateWithThresholds(events eventstore.Events, defaultRebootThreshold int, thresholds Thresholds) (ret apiv1.HealthState) {
	defer func() {
		log.Logger.Debugf("EvolveHealthyState: %v", ret)
	}()
	thresholds = normalizeThresholds(thresholds)
	var lastSuggestedAction *apiv1.SuggestedActions
	var lastSXidErr *sxidErrorEventDetail
	lastHealth := healthStateHealthy
	sxidRebootMap := make(map[uint64]int)
	for _, event := range slices.Backward(events) {
		log.Logger.Debugf("EvolveHealthyState: event: %v %v %+v %+v %+v", event.Time, event.Name, lastSuggestedAction, sxidRebootMap, lastSXidErr)
		if event.Name == EventNameErrorSXid {
			resolvedEvent := resolveSXIDEvent(event)
			var currSXidErr sxidErrorEventDetail
			if err := json.Unmarshal([]byte(resolvedEvent.ExtraInfo[EventKeyErrorSXidData]), &currSXidErr); err != nil {
				log.Logger.Errorf("failed to unmarshal event %s %s extra info: %s", resolvedEvent.Name, resolvedEvent.Message, err)
				continue
			}

			currEvent := healthStateHealthy
			switch resolvedEvent.Type {
			case string(apiv1.EventTypeCritical):
				currEvent = healthStateDegraded
			case string(apiv1.EventTypeFatal):
				currEvent = healthStateUnhealthy
			}
			if currEvent < lastHealth {
				continue
			}
			lastHealth = currEvent
			lastSXidErr = &currSXidErr
			if currSXidErr.SuggestedActionsByGPUd != nil && len(currSXidErr.SuggestedActionsByGPUd.RepairActions) > 0 {
				if currSXidErr.SuggestedActionsByGPUd.RepairActions[0] == apiv1.RepairActionTypeRebootSystem {
					effectiveRebootThreshold := rebootThresholdForSXID(currSXidErr.SXid, defaultRebootThreshold, thresholds)
					if count, ok := sxidRebootMap[currSXidErr.SXid]; !ok {
						sxidRebootMap[currSXidErr.SXid] = 0
					} else if count >= effectiveRebootThreshold {
						currSXidErr.SuggestedActionsByGPUd.RepairActions[0] = apiv1.RepairActionTypeHardwareInspection
					}
				}
				lastSXidErr.SuggestedActionsByGPUd.RepairActions = lastSXidErr.SuggestedActionsByGPUd.RepairActions[:1]
				lastSuggestedAction = currSXidErr.SuggestedActionsByGPUd
			}
		} else if event.Name == "reboot" {
			if lastSuggestedAction != nil && len(lastSuggestedAction.RepairActions) > 0 && (lastSuggestedAction.RepairActions[0] == apiv1.RepairActionTypeRebootSystem || lastSuggestedAction.RepairActions[0] == apiv1.RepairActionTypeCheckUserAppAndGPU) {
				lastHealth = healthStateHealthy
				lastSuggestedAction = nil
				lastSXidErr = nil
			}
			for v, count := range sxidRebootMap {
				sxidRebootMap[v] = count + 1
			}
		}
	}
	var reason string
	if lastSXidErr == nil {
		reason = "SXIDComponent is healthy"
	} else {
		if sxidID, ok := intFromUint64(lastSXidErr.SXid); ok {
			if sxidDetail, found := GetDetail(sxidID); found {
				reason = fmt.Sprintf("SXID %d(%s) detected on %s", lastSXidErr.SXid, sxidDetail.Name, lastSXidErr.DeviceUUID)
			} else {
				reason = fmt.Sprintf("SXID %d detected on %s", lastSXidErr.SXid, lastSXidErr.DeviceUUID)
			}
		} else {
			reason = fmt.Sprintf("SXID %d detected on %s", lastSXidErr.SXid, lastSXidErr.DeviceUUID)
		}
	}
	return apiv1.HealthState{
		Name:             StateNameErrorSXid,
		Health:           translateToStateHealth(lastHealth),
		Reason:           reason,
		SuggestedActions: lastSuggestedAction,
	}
}

func resolveSXIDEvent(event eventstore.Event) eventstore.Event {
	ret := event
	if event.ExtraInfo != nil {
		if currSXid, err := strconv.Atoi(event.ExtraInfo[EventKeyErrorSXidData]); err == nil {
			detail, ok := GetDetail(currSXid)
			if !ok {
				return ret
			}
			ret.Type = string(detail.EventType)
			ret.Message = fmt.Sprintf("SXID %d(%s) detected on %s", currSXid, detail.Name, event.ExtraInfo[EventKeyDeviceUUID])

			sxidValue, ok := uint64FromInt(currSXid)
			if !ok {
				return ret
			}

			sxidErr := sxidErrorEventDetail{
				Time:                   metav1.NewTime(event.Time),
				DataSource:             "kmsg",
				DeviceUUID:             event.ExtraInfo[EventKeyDeviceUUID],
				SXid:                   sxidValue,
				SuggestedActionsByGPUd: detail.SuggestedActionsByGPUd,
			}
			raw, _ := json.Marshal(sxidErr)

			ret.ExtraInfo[EventKeyErrorSXidData] = string(raw)
		}
	}
	return ret
}

// sxidErrorEventDetail represents an SXid error from kmsg.
type sxidErrorEventDetail struct {
	// Time is the time of the event.
	Time metav1.Time `json:"time"`

	// DataSource is the source of the data.
	DataSource string `json:"data_source"`

	// DeviceUUID is the UUID of the device that has the error.
	DeviceUUID string `json:"device_uuid"`

	// SXid is the corresponding SXid from the raw event.
	// The monitoring component can use this SXid to decide its own action.
	SXid uint64 `json:"sxid"`

	// SuggestedActionsByGPUd are the suggested actions for the error.
	SuggestedActionsByGPUd *apiv1.SuggestedActions `json:"suggested_actions_by_gpud,omitempty"`
}

const maxIntValue = int(^uint(0) >> 1)

func intFromUint64(v uint64) (int, bool) {
	if v > uint64(maxIntValue) {
		return 0, false
	}
	return int(v), true
}

func uint64FromInt(v int) (uint64, bool) {
	if v < 0 {
		return 0, false
	}
	return uint64(v), true
}
