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
		driverMajor := 0
		if c.nvmlInstance != nil {
			driverMajor = c.nvmlInstance.DriverMajor()
		}
		parsed.Detail = sensorNVLinkDetail(detail, event, driverMajor)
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

// The pinned parser accepts single-word units and Fatal/Nonfatal. Adapt the
// two additional NVIDIA spellings only if the normal parse missed the detail.
// The upstream parser still validates the whole header, including attribution.
func sensorNVLinkFields(event xidsignals.Event) (link *xidsignals.NVLink5, linkFatal bool) {
	if event.NVLink5 != nil {
		return event.NVLink5, false
	}
	var line string
	switch event.Code {
	case 149:
		line = strings.ReplaceAll(event.Message, "Link-Fatal", "Nonfatal")
		linkFatal = true
	case 150:
		line = strings.NewReplacer("MSE degraded", "MSE_degraded", "MSE Degraded", "MSE_degraded").Replace(event.Message)
	default:
		return nil, false
	}
	if line == event.Message {
		return nil, false
	}
	parsed, err := xidsignals.Parse(line)
	if err != nil || parsed.NVLink5 == nil {
		return nil, false
	}
	if event.Code == 150 {
		if parsed.NVLink5.SubComponent != "MSE_degraded" {
			return nil, false
		}
		parsed.NVLink5.SubComponent = "MSE degraded"
	}
	return parsed.NVLink5, linkFatal
}

// Register words are hexadecimal, including when a source omits the prefix.
func nvlinkRegister(word string) (uint64, error) {
	if strings.HasPrefix(word, "0x") || strings.HasPrefix(word, "0X") {
		word = word[2:]
	}
	return strconv.ParseUint(word, 16, 32)
}

func sensorNVLinkDetail(base *Detail, event xidsignals.Event, driverMajor int) *Detail {
	detail := *base
	detail.NVLinkRegistersUnavailable = true
	// WORKFLOW_NVLINK5_ERR requires a matching decode before prescribing a repair.
	detail.SuggestedActionsByGPUd = newSuggestedActions(apiv1.RepairActionTypeCheckUserAppAndGPU)
	detail.SuggestedActionsByGPUd.Description = "Inspect the original NVLink report and any associated Xid 154. GPUd could not match this report to the NVIDIA decode table."
	link, linkFatal := sensorNVLinkFields(event)
	if link == nil {
		return &detail
	}
	detail.SubCodeDescription = link.SubComponent
	reported := "Nonfatal"
	if link.Fatal {
		reported = "Fatal"
		detail.EventType = apiv1.EventTypeFatal
	} else {
		detail.EventType = apiv1.EventTypeWarning
	}
	if linkFatal {
		reported = "Link-Fatal"
		detail.Description = "Link-Fatal NVLink event. Follow any associated Xid 154 recovery action and investigate the affected link."
	}
	intr, intrErr := nvlinkRegister(link.IntrInfo)
	status, statusErr := nvlinkRegister(link.ErrorStatus)
	if intrErr != nil || statusErr != nil {
		return &detail
	}
	detail.NVLinkRegistersUnavailable = false
	detail.SubCode = calculateSubCode(uint32(intr))
	detail.ErrorStatus = uint32(status)
	rule := matchSensorNVLinkRule(base.Code, link.SubComponent, reported, uint32(intr), detail.ErrorStatus, driverMajor)
	if rule == nil {
		return &detail
	}
	detail.InvestigatoryHint = rule.investigation
	// Older drivers can print Fatal for a link-fatal condition. The reported
	// spelling selects the row. Its condition and tenant action govern health.
	if rule.severity == "Link Fatal" {
		detail.EventType = apiv1.EventTypeWarning
		detail.Description = "Link-Fatal NVLink event. Investigate the affected link and follow any associated Xid 154."
	}
	switch rule.action {
	case "RESET_GPU":
		detail.EventType = apiv1.EventTypeFatal
		detail.SuggestedActionsByGPUd = newSuggestedActions(apiv1.RepairActionTypeRebootSystem)
		detail.SuggestedActionsByGPUd.Description = "Reset the affected GPU after stopping its clients and checking platform and NVLink peer reset requirements."
	case "XID_154_EVAL":
		detail.SuggestedActionsByGPUd = newSuggestedActions(apiv1.RepairActionTypeCheckUserAppAndGPU)
		detail.SuggestedActionsByGPUd.Description = "Follow the associated Xid 154 recovery action. If none was reported, restart the affected application."
	case "REPORT_ISSUE", "WORKFLOW_XID_149_NONFATAL":
		detail.Description = "Contact support to investigate the affected NVLink."
		detail.SuggestedActionsByGPUd = newSuggestedActions(apiv1.RepairActionTypeHardwareInspection)
		detail.SuggestedActionsByGPUd.Description = detail.Description
	case "IGNORE":
		// Legacy NETIR reports can print Fatal for a link-only fault with
		// no tenant repair. Keep the event without latching a node failure.
		detail.EventType = apiv1.EventTypeWarning
		detail.SuggestedActionsByGPUd = newSuggestedActions(apiv1.RepairActionTypeIgnoreNoActionRequired)
	}
	return &detail
}

// The opt-in path uses the published tenant decode table. A blank status in
// the workbook matches any status word. A numeric zero matches only zero.
type sensorNVLinkRule struct {
	unit, v1, v2                              string
	status                                    int64
	reported, severity, action, investigation string
}

func matchSensorNVLinkRule(code int, unit, reported string, intr, status uint32, driverMajor int) *sensorNVLinkRule {
	rules := sensorNVLinkRules[code]
	for i := range rules {
		rule := &rules[i]
		if rule.reported != reported || (rule.status >= 0 && rule.status != int64(status)) {
			continue
		}
		v1 := driverMajor < 575 && patternMatches(rule.v1, intr)
		v2 := (driverMajor == 0 || driverMajor >= 575) && patternMatches(rule.v2, intr)
		if !v1 && !v2 {
			continue
		}
		// Driver generations can print either alias. Keep multiword units intact.
		if strings.EqualFold(unit, rule.unit) {
			return rule
		}
		for alias := range strings.SplitSeq(rule.unit, "/") {
			if strings.EqualFold(strings.ReplaceAll(alias, " ", "_"), strings.ReplaceAll(unit, " ", "_")) {
				return rule
			}
		}
	}
	return nil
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
