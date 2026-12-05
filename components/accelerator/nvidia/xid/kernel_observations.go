package xid

import (
	"fmt"
	"strconv"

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
	parsed := xidFromEvent(event)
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

func xidFromEvent(event xidsignals.Event) *Error {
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
		parsed.Detail = sensorNVLinkDetail(detail, event.NVLink5)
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

// The driver reports NVLink severity independently of the optional register dump.
// Decode a catalog rule only when both register words are available.
func sensorNVLinkDetail(base *Detail, link *xidsignals.NVLink5) *Detail {
	detail := *base
	detail.NVLinkRegistersUnavailable = true
	if link == nil {
		return &detail
	}
	detail.SubCodeDescription = link.SubComponent
	intr, intrErr := strconv.ParseUint(link.IntrInfo, 0, 32)
	status, statusErr := strconv.ParseUint(link.ErrorStatus, 0, 32)
	if intrErr == nil && statusErr == nil {
		severity := "Nonfatal"
		if link.Fatal {
			severity = "Fatal"
		}
		info := &ExtractedInfo{
			Xid:         base.Code,
			SubCodeName: link.SubComponent,
			Severity:    severity,
			Intrinfo:    uint32(intr),
			ErrorStatus: uint32(status),
			SubCode:     calculateSubCode(uint32(intr)),
		}
		decoded, _ := detailFromNVLinkInfo(info)
		detail = *decoded
	} else if !link.Fatal {
		detail.SuggestedActionsByGPUd = newSuggestedActions(apiv1.RepairActionTypeIgnoreNoActionRequired)
	}
	if link.Fatal {
		detail.EventType = apiv1.EventTypeFatal
		// A normally nonfatal register pattern can be promoted by the driver.
		actions := detail.SuggestedActionsByGPUd
		if actions == nil || len(actions.RepairActions) == 0 || actions.RepairActions[0] == apiv1.RepairActionTypeIgnoreNoActionRequired {
			detail.SuggestedActionsByGPUd = base.SuggestedActionsByGPUd
		}
	}
	return &detail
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
