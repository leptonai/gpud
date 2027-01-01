// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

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
	health := apiv1.HealthStateTypeHealthy
	switch event.Type {
	case string(apiv1.EventTypeFatal):
		health = apiv1.HealthStateTypeUnhealthy
	case string(apiv1.EventTypeCritical):
		health = apiv1.HealthStateTypeDegraded
	}
	key := xidDeviceKey(detail.DeviceUUID, devices)
	entry := recoveryEntry{detail: detail, health: health, timestamp: event.Time}
	if r.kernelReports == nil {
		r.update(key, entry)
		return
	}
	r.kernelReports[key] = append(r.kernelReports[key], kernelRecoveryEntry{
		recoveryEntry: entry,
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
		r.update(key, latest.recoveryEntry)
	}
}

// currentRecovery discards superseded actions within each source of ordering
// evidence, then chooses among the reports that can still be current.
func currentRecovery(reports []kernelRecoveryEntry) kernelRecoveryEntry {
	// Unknown ABI values may supersede a clearance, but cannot retire an
	// outstanding known request. Evaluate the known state using the same
	// ordering as the complete history.
	known := make([]kernelRecoveryEntry, 0, len(reports))
	for _, report := range reports {
		if knownRecoveryAction(report.detail.RecoveryAction) {
			known = append(known, report)
		}
	}
	if len(known) > 0 && len(known) != len(reports) {
		if active := latestRecovery(known); active.detail.RecoveryAction.To != 0 {
			return active
		}
	}
	return latestRecovery(reports)
}

func latestRecovery(reports []kernelRecoveryEntry) kernelRecoveryEntry {
	// Within an identified boot, sequence is authoritative even when the
	// wall clock steps backwards. Sequences from different boots cannot be compared.
	highest := make(map[string]int64)
	for _, report := range reports {
		if seq, ok := report.kernelSequence(); ok && report.bootID != "" {
			if prev, found := highest[report.bootID]; !found || seq > prev {
				highest[report.bootID] = seq
			}
		}
	}
	var latest time.Time
	candidates := make([]kernelRecoveryEntry, 0, len(reports))
	for _, report := range reports {
		if seq, ok := report.kernelSequence(); ok && report.bootID != "" && seq < highest[report.bootID] {
			continue
		}
		candidates = append(candidates, report)
		if report.timestamp.After(latest) {
			latest = report.timestamp
		}
	}
	var strongest *kernelRecoveryEntry
	for i := range candidates {
		report := &candidates[i]
		if !report.timestamp.IsZero() && report.timestamp.Before(latest) {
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
