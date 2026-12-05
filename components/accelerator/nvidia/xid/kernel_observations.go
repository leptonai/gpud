package xid

import (
	"fmt"
	"strconv"

	xidsignals "github.com/dsx-ai-factory/health-validation/collect/signals/xid"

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
	var extended *ExtractedInfo
	if detail := event.NVLink5; detail != nil {
		// Missing or non-register tails use GPUd's base Xid policy, as before.
		intr, intrErr := strconv.ParseUint(detail.IntrInfo, 0, 32)
		status, statusErr := strconv.ParseUint(detail.ErrorStatus, 0, 32)
		if intrErr == nil && statusErr == nil {
			severity := "Nonfatal"
			if detail.Fatal {
				severity = "Fatal"
			}
			extended = &ExtractedInfo{SubCodeName: detail.SubComponent, Severity: severity, Intrinfo: uint32(intr), ErrorStatus: uint32(status), SubCode: calculateSubCode(uint32(intr))}
		}
	}
	parsed := errorFromFacts(event.Code, event.PCIAddress, extended)
	if parsed != nil && parsed.Xid == 154 {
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

// errorFromFacts applies GPUd's catalog and recovery policy to parsed facts.
func errorFromFacts(code int64, address string, extended *ExtractedInfo) *Error {
	xid := int(code)
	if int64(xid) != code {
		return nil
	}
	detail, ok := GetDetail(xid)
	if !ok {
		return nil
	}
	if extended != nil {
		extended.Xid = xid
		if decoded, ok := detailFromNVLinkInfo(extended); ok {
			detail = decoded
		}
	}
	return &Error{Xid: xid, DeviceUUID: "PCI:" + address, Detail: detail}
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
