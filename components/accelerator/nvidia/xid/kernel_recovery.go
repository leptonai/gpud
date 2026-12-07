package xid

import (
	"strconv"
	"time"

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

// currentRecovery discards superseded actions within each source of ordering
// evidence, then chooses among the reports that can still be current.
func currentRecovery(reports []kernelRecoveryEntry) kernelRecoveryEntry {
	known := make([]kernelRecoveryEntry, 0, len(reports))
	for _, report := range reports {
		if knownRecoveryAction(report.detail.RecoveryAction) {
			known = append(known, report)
		}
	}
	// Future ABI values cannot retire a known request.
	if len(known) > 0 {
		reports = known
	}

	highest := make(map[string]int64)
	var latestTime time.Time
	for _, report := range reports {
		if seq, ok := report.kernelSequence(); ok {
			if prev, found := highest[report.bootID]; !found || seq > prev {
				highest[report.bootID] = seq
			}
		} else if report.sequence == "" && report.timestamp.After(latestTime) {
			latestTime = report.timestamp
		}
	}
	// The accumulator is already scoped by reboot events. Across a collector
	// switch, a legacy sequence can share a single unambiguous explicit boot.
	if legacy, ok := highest[""]; ok && len(highest) == 2 {
		for boot, seq := range highest {
			if boot != "" {
				highest[boot], highest[""] = max(seq, legacy), max(seq, legacy)
			}
		}
	}

	var strongest *kernelRecoveryEntry
	for i := range reports {
		report := &reports[i]
		if seq, ok := report.kernelSequence(); ok && seq < highest[report.bootID] {
			continue
		}
		if report.sequence == "" && !report.timestamp.IsZero() && report.timestamp.Before(latestTime) {
			continue
		}
		if strongest == nil || strongerRecovery(report.recoveryEntry, strongest.recoveryEntry) {
			strongest = report
		}
	}
	return *strongest
}

func (e kernelRecoveryEntry) kernelSequence() (int64, bool) {
	seq, err := strconv.ParseInt(e.sequence, 10, 64)
	return seq, err == nil && seq >= 0
}

func recoveryIsNone(entry kernelRecoveryEntry) bool {
	return knownRecoveryAction(entry.detail.RecoveryAction) && entry.detail.RecoveryAction.To == 0
}
