// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"fmt"
	"strconv"
	"strings"

	xidsignals "github.com/dsx-ai-factory/health-validation/collect/signals/xid"

	apiv1 "github.com/leptonai/gpud/api/v1"
	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

// matchKernelMessage uses the selected parser for snapshots and streamed events.
func (c *component) matchKernelMessage(message rawkmsg.Message) (*Error, error) {
	if !c.experimentalHealthValidation {
		return Match(message.Message), nil
	}
	if !xidsignals.Match(message.Message) {
		return fallenOffBusError(message.Message), nil
	}
	event, err := xidsignals.Parse(message.Message)
	if err != nil {
		return nil, fmt.Errorf("xid record %s/%d: %w", message.BootID, message.SequenceNumber, err)
	}
	parsed := c.xidFromEvent(event)
	if parsed != nil && parsed.RecoveryAction != nil {
		parsed.RecoveryAction.Raw = message.Message
	}
	return parsed, nil
}

func isSensorRecoveryMessage(message rawkmsg.Message) bool {
	if !xidsignals.Match(message.Message) {
		return false
	}
	event, err := xidsignals.Parse(message.Message)
	return err == nil && event.Code == 154
}

func (c *component) xidFromEvent(event xidsignals.Event) *Error {
	xid := int(event.Code)
	if int64(xid) != event.Code {
		return nil
	}
	detail, ok := GetDetail(xid)
	if !ok {
		return nil
	}
	parsed := &Error{Xid: xid, DeviceUUID: "PCI:" + event.PCIAddress, Detail: detail}
	if xid >= 144 && xid <= 150 {
		parsed.Detail = sensorNVLinkDetail(detail, event)
	}
	if xid == 154 {
		transition := &RecoveryActionTransition{Raw: event.Message}
		if action := event.RecoveryAction; action != nil {
			from, fromErr := strconv.ParseUint(action.FromCode, 0, 32)
			to, toErr := strconv.ParseUint(action.ToCode, 0, 32)
			transition.FromName, transition.ToName = action.FromName, action.ToName
			if fromErr == nil && toErr == nil {
				transition.From, transition.To, transition.Valid = uint32(from), uint32(to), true
			}
		}
		parsed.RecoveryAction = transition
		parsed.Detail = recoveryDetail(transition)
	}
	return parsed
}

// Decode complete records with the same policy as the native kernel parser.
// A link-scoped fatal report alone does not establish a GPU reset requirement.
func sensorNVLinkDetail(base *Detail, event xidsignals.Event) *Detail {
	link := event.NVLink5
	detail := *base
	detail.NVLinkRegistersUnavailable = true
	detail.SuggestedActionsByGPUd = newSuggestedActions(apiv1.RepairActionTypeCheckUserAppAndGPU)
	detail.SuggestedActionsByGPUd.Description = "Inspect the original NVLink report and any associated Xid 154."
	if link == nil {
		return &detail
	}
	severity := "Nonfatal"
	detail.SubCodeDescription = link.SubComponent
	detail.EventType = apiv1.EventTypeWarning
	if link.Fatal {
		severity = "Fatal"
		detail.EventType = apiv1.EventTypeFatal
	}
	intr, intrErr := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(link.IntrInfo), "0x"), 16, 32)
	status, statusErr := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(link.ErrorStatus), "0x"), 16, 32)
	if link.LinkFatal {
		detail.Description = "Link-Fatal NVLink event. Investigate the affected link and follow any associated Xid 154."
		if link.Link >= 0 {
			detail.Description = fmt.Sprintf("Link-Fatal NVLink event on link %d. Follow any associated Xid 154.", link.Link)
		}
		if intrErr == nil && statusErr == nil {
			detail.NVLinkRegistersUnavailable = false
			detail.SubCode, detail.ErrorStatus = calculateSubCode(uint32(intr)), uint32(status)
		}
		return &detail
	}
	if intrErr != nil || statusErr != nil {
		return &detail
	}
	decoded, _ := detailFromNVLinkInfo(&ExtractedInfo{Xid: base.Code, SubCodeName: link.SubComponent, Severity: severity, Intrinfo: uint32(intr), ErrorStatus: uint32(status), SubCode: calculateSubCode(uint32(intr))})
	return decoded
}

// A fallen-off-bus line without an explicit Xid is interpreted as Xid 79 by
// GPUd policy. It is not a parsed Xid fact from the sensor.
func fallenOffBusError(line string) *Error {
	code, device := extractFallenOffBusXidInfo(line)
	if code == 0 {
		return nil
	}
	detail, ok := GetDetail(code)
	if !ok {
		return nil
	}
	return &Error{Xid: code, DeviceUUID: device, Detail: detail}
}
