package xid

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

func repairPriority(actions *apiv1.SuggestedActions) int {
	if actions == nil || len(actions.RepairActions) == 0 {
		return 0
	}
	switch actions.RepairActions[0] {
	case apiv1.RepairActionTypeHardwareInspection:
		return 3
	case apiv1.RepairActionTypeRebootSystem:
		return 2
	default:
		return 1
	}
}

func healthPriority(health apiv1.HealthStateType) int {
	switch health {
	case apiv1.HealthStateTypeUnhealthy:
		return 2
	case apiv1.HealthStateTypeDegraded:
		return 1
	default:
		return 0
	}
}

type recoveryEntry struct {
	detail    xidErrorEventDetail
	health    apiv1.HealthStateType
	timestamp time.Time
}

// Compare GPUd health and repair policy first. For equally actionable reports,
// use the driver's precedence in _gpuRefreshRecoveryActionInLock (gpu.c).
func strongerRecovery(a, b recoveryEntry) bool {
	if a.health != b.health {
		return healthPriority(a.health) > healthPriority(b.health)
	}
	if ap, bp := repairPriority(a.detail.SuggestedActionsByGPUd), repairPriority(b.detail.SuggestedActionsByGPUd); ap != bp {
		return ap > bp
	}
	return driverRecoveryPriority(a.detail.RecoveryAction) > driverRecoveryPriority(b.detail.RecoveryAction)
}

func driverRecoveryPriority(action *RecoveryActionTransition) int {
	if !knownRecoveryAction(action) {
		return -1
	}
	// Index by the numeric driver ABI: None, PF FLR, OS Reboot, Drain P2P,
	// Drain and Reset, Recover IMEX Domain, Bus Reset, System Reboot.
	return [...]int{0, 4, 6, 2, 3, 1, 5, 7}[action.To]
}

// Keep XID 154 ownership separate from originating faults. A recognized transition
// replaces only that GPU's recovery guidance, never another diagnosis.
type recoveryAccumulator struct {
	active        map[string]recoveryEntry
	kernelReports map[string][]kernelRecoveryEntry // allocated only in experimental mode
}

func (r *recoveryAccumulator) reboot() {
	// Reboot resets the driver's recovery state; it need not emit a None report.
	clear(r.active)
	clear(r.kernelReports)
}

// NVML accepts a 32-bit PCI domain. Driver logs may omit domain zero or the function.
var xidPCIAddress = regexp.MustCompile(`^(?:pci:)?(?:([0-9a-f]{4,8}):)?([0-9a-f]{2}:[01][0-9a-f](?:[.][0-7])?)$`)

func canonicalXidPCI(id string) string {
	parts := xidPCIAddress.FindStringSubmatch(strings.ToLower(strings.TrimSpace(id)))
	if parts == nil {
		return ""
	}
	if parts[1] == "" {
		return "0000:" + parts[2]
	}
	domain, _ := strconv.ParseUint(parts[1], 16, 32)
	return fmt.Sprintf("%04x:%s", domain, parts[2])
}

func xidDeviceKey(id string, devices map[string]device.Device) string {
	if strings.HasPrefix(id, "GPU-") {
		return id
	}
	if uuid := convertBusIDToUUID(id, devices); uuid != "" {
		return uuid
	}
	if address := canonicalXidPCI(id); address != "" {
		return "pci:" + strings.TrimSuffix(address, ".0")
	}
	return strings.ToLower(normalizePCIBDF(id))
}

func (r *recoveryAccumulator) update(detail xidErrorEventDetail, eventType string, timestamp time.Time, devices map[string]device.Device) {
	key := xidDeviceKey(detail.DeviceUUID, devices)
	current, exists := r.active[key]
	// Unreadable or future ABI values cannot retire a known recovery request.
	// Their raw evidence remains available through the Events API.
	if !knownRecoveryAction(detail.RecoveryAction) && knownRecoveryAction(current.detail.RecoveryAction) {
		return
	}
	health := apiv1.HealthStateTypeHealthy
	switch eventType {
	case string(apiv1.EventTypeFatal):
		health = apiv1.HealthStateTypeUnhealthy
	case string(apiv1.EventTypeCritical):
		health = apiv1.HealthStateTypeDegraded
	}
	clearRequest := knownRecoveryAction(detail.RecoveryAction) && detail.RecoveryAction.To == 0
	// A matching From -> To chain can establish recovery in a tied batch.
	// Without that evidence, retain the stronger request on uncertain order.
	followsCurrent := !timestamp.IsZero() && timestamp.Equal(current.timestamp) &&
		knownRecoveryAction(detail.RecoveryAction) && knownRecoveryAction(current.detail.RecoveryAction) &&
		detail.RecoveryAction.From == current.detail.RecoveryAction.To
	if exists && (timestamp.IsZero() || current.timestamp.IsZero() || !timestamp.After(current.timestamp)) &&
		!followsCurrent &&
		(clearRequest || healthPriority(health) < healthPriority(current.health) ||
			(health == current.health && repairPriority(detail.SuggestedActionsByGPUd) < repairPriority(current.detail.SuggestedActionsByGPUd))) {
		return
	}
	if clearRequest {
		delete(r.active, key)
		return
	}
	if r.active == nil {
		r.active = make(map[string]recoveryEntry)
	}
	// XID 154 reports an action, not a diagnosis. Repeated requests cannot
	// establish hardware failure; originating XIDs keep their own thresholds.
	r.active[key] = recoveryEntry{detail: detail, health: health, timestamp: timestamp}
}

func (r *recoveryAccumulator) health(devices map[string]device.Device) apiv1.HealthState {
	state := apiv1.HealthState{Health: apiv1.HealthStateTypeHealthy}
	// Stable order also makes combined originating/recovery evidence deterministic.
	keys := make([]string, 0, len(r.active))
	for key := range r.active {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var strongest recoveryEntry
	for i, key := range keys {
		entry := r.active[key]
		detail, health := entry.detail, entry.health
		if i == 0 || strongerRecovery(entry, strongest) {
			strongest = entry
			state.Health = health
			state.SuggestedActions = detail.SuggestedActionsByGPUd
		}
		if state.Reason != "" {
			state.Reason += "; "
		}
		// Keep each GPU and its recovery target; Events retain the full details.
		gpuID := detail.DeviceUUID
		if uuid := convertBusIDToUUID(gpuID, devices); uuid != "" {
			gpuID = uuid
		}
		if transition := detail.RecoveryAction; transition.Valid {
			state.Reason += fmt.Sprintf("XID 154 recovery action 0x%x (%s) on GPU %s", transition.To, transition.ToName, gpuID)
		} else {
			state.Reason += fmt.Sprintf("XID 154 malformed recovery action on GPU %s", gpuID)
		}
	}
	return state
}

func mergeRecoveryHealth(fault, recovery apiv1.HealthState) apiv1.HealthState {
	if recovery.Reason == "" {
		return fault
	}
	// Choose health and actions together. Repair priority only breaks a tie
	// in health, so an informational IGNORE cannot mask degraded guidance.
	if healthPriority(recovery.Health) > healthPriority(fault.Health) ||
		(recovery.Health == fault.Health && repairPriority(recovery.SuggestedActions) > repairPriority(fault.SuggestedActions)) {
		fault.Health = recovery.Health
		fault.SuggestedActions = recovery.SuggestedActions
		if fault.Reason != "" && fault.Reason != "XIDComponent is healthy" {
			recovery.Reason += "; " + fault.Reason
		}
		fault.Reason = recovery.Reason
	} else if fault.Reason == "XIDComponent is healthy" || fault.Reason == "" {
		fault.Reason = recovery.Reason
	} else {
		fault.Reason += "; " + recovery.Reason
	}
	return fault
}
