package xid

import (
	"strconv"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

type kernelRecoveryEntry struct {
	recoveryEntry
	sequence string
	bootID   string
}

// Observe preserves native recovery handling unless the daemon opted into the
// sensor. Sensor batches can arrive out of order, including after a restart.
func (r *recoveryAccumulator) observe(detail xidErrorEventDetail, event eventstore.Event, devices map[string]device.Device) {
	if r.kernelReports == nil {
		r.update(detail, event.Type, event.Time, devices)
		return
	}
	health := apiv1.HealthStateTypeHealthy
	switch event.Type {
	case string(apiv1.EventTypeFatal):
		health = apiv1.HealthStateTypeUnhealthy
	case string(apiv1.EventTypeCritical):
		health = apiv1.HealthStateTypeDegraded
	}
	key := xidDeviceKey(detail.DeviceUUID, devices)
	r.kernelReports[key] = append(r.kernelReports[key], kernelRecoveryEntry{
		recoveryEntry: recoveryEntry{detail: detail, health: health, timestamp: event.Time},
		sequence:      event.ExtraInfo[eventKeyKmsgSequence], bootID: event.ExtraInfo[eventKeyKmsgBootID],
	})
}

func (r *recoveryAccumulator) resolveKernelReports() {
	if len(r.kernelReports) == 0 {
		return
	}
	r.active = make(map[string]recoveryEntry, len(r.kernelReports))
	for key, reports := range r.kernelReports {
		latest := currentRecovery(reports)
		if !recoveryIsNone(latest) {
			r.active[key] = latest.recoveryEntry
		}
	}
}

// currentRecovery uses kernel position only when every readable report has a
// distinct position in the same boot. A matching From/To chain is not ordering
// evidence: a request can recur before or after a None with that same From.
func currentRecovery(reports []kernelRecoveryEntry) kernelRecoveryEntry {
	known := make([]kernelRecoveryEntry, 0, len(reports))
	for _, report := range reports {
		if knownRecoveryAction(report.detail.RecoveryAction) {
			known = append(known, report)
		}
	}
	// Unreadable or future ABI values cannot retire a known recovery request.
	// Their raw evidence remains available through the Events API.
	if len(known) > 0 {
		reports = known
	}
	seen := make(map[int64]bool, len(reports))
	hasSequence, ordered := false, true
	bootID := ""
	latest, highest := reports[0], int64(-1)
	for _, report := range reports {
		hasSequence = hasSequence || report.sequence != ""
		sequence, err := strconv.ParseInt(report.sequence, 10, 64)
		if err != nil || sequence < 0 || seen[sequence] {
			ordered = false
		}
		// Legacy events have no boot ID; the accumulator's reboot boundary
		// still scopes their sequence. Explicitly different boots never order.
		if report.bootID != "" {
			if bootID != "" && report.bootID != bootID {
				ordered = false
			}
			bootID = report.bootID
		}
		seen[sequence] = true
		if sequence > highest {
			latest, highest = report, sequence
		}
	}
	if ordered {
		return latest
	}
	// NVSentinel and older stored events have no kernel position. Their source
	// timestamps can establish order, but ties must retain the stronger request.
	if !hasSequence {
		latestTime := reports[0].timestamp
		timed := true
		for _, report := range reports {
			timed = timed && !report.timestamp.IsZero()
			if report.timestamp.After(latestTime) {
				latestTime = report.timestamp
			}
		}
		if timed {
			newest := make([]kernelRecoveryEntry, 0, len(reports))
			for _, report := range reports {
				if report.timestamp.Equal(latestTime) {
					newest = append(newest, report)
				}
			}
			reports = newest
		}
	}
	strongest := reports[0]
	for _, report := range reports[1:] {
		if healthPriority(report.health) > healthPriority(strongest.health) ||
			(report.health == strongest.health && repairPriority(report.detail.SuggestedActionsByGPUd) > repairPriority(strongest.detail.SuggestedActionsByGPUd)) ||
			(recoveryIsNone(strongest) && !recoveryIsNone(report)) {
			strongest = report
		}
	}
	return strongest
}

func recoveryIsNone(entry kernelRecoveryEntry) bool {
	return knownRecoveryAction(entry.detail.RecoveryAction) && entry.detail.RecoveryAction.To == 0
}
