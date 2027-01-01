// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/nvsentinel"
)

const (
	// dataSourceNVSentinel is the data_source value for events that came from
	// NVSentinel rather than GPUd's own kmsg scanning.
	dataSourceNVSentinel = "nvsentinel"

	// EventKeyNVSentinelCheckName records which NVSentinel check produced the
	// event (for example "SysLogsXIDError").
	EventKeyNVSentinelCheckName = "nvsentinel_check_name"
	// EventKeyNVSentinelEventID records the NVSentinel event ID. Operators can
	// cross-reference it with the NVSentinel datastore.
	EventKeyNVSentinelEventID = "nvsentinel_event_id"
)

// pendingEvent is one event queued for insertion into the event bucket.
// nvsEvent, when non-nil, is the NVSentinel health event the entry was
// translated from. Coverage is reported to the NVSentinel source only after
// the bucket insert succeeds, so a failed insert never suppresses GPUd's
// native detection of the same incident.
type pendingEvent struct {
	event    *eventstore.Event
	nvsEvent *nvsentinel.HealthEvent
	xid      int
}

// watchNVSentinel subscribes the component to the NVSentinel event source
// and starts a goroutine that forwards matching Xid events into the
// component's event bucket. The bucket is the same one kmsg-detected
// events use, so health evolution and the events API work without changes.
func (c *component) watchNVSentinel() {
	if c.nvsSource == nil {
		return
	}

	ch, unsubscribe := c.nvsSource.Subscribe()
	c.nvsUnsubscribe = unsubscribe

	go func() {
		for {
			select {
			case <-c.ctx.Done():
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				c.onNVSentinelEvent(ev)
			}
		}
	}()
}

// onNVSentinelEvent translates one NVSentinel event into the component's own
// event format and queues it for insertion.
func (c *component) onNVSentinelEvent(ev nvsentinel.HealthEvent) {
	if c.eventBucket == nil {
		return
	}

	// NVSentinel sends the raw XID 154 -> None report as an unhealthy event
	// with code 154. Healthy recovery/cancellation events carry no new XID.
	if ev.IsHealthy {
		log.Logger.Debugw("skipping healthy nvsentinel event", "checkName", ev.CheckName)
		return
	}
	xidNum, deviceUUID, ok := c.matchNVSentinelXid(ev)
	if !ok {
		return
	}

	// The NVSentinel verdict supplies the default severity. XID 45 and 154
	// apply their own policies below.
	// isFatal → Fatal. Unhealthy and not fatal → Critical.
	// The GPUd catalog enriches the description and repair actions at
	// read time regardless of severity.
	eventType := string(apiv1.EventTypeCritical)
	if ev.IsFatal {
		eventType = string(apiv1.EventTypeFatal)
	}

	xidValue, ok := uint64FromInt(xidNum)
	if !ok {
		return
	}

	payload := xidErrorEventDetail{
		Time:       metav1.NewTime(ev.GeneratedTimestamp),
		DataSource: dataSourceNVSentinel,
		DeviceUUID: deviceUUID,
		Xid:        xidValue,
	}
	// Start with the GPUd catalog entry. Then let the NVSentinel
	// recommended action win when it maps to a GPUd repair action.
	if detail, found := GetDetail(xidNum); found {
		payload.Description = detail.Description
		payload.SuggestedActionsByGPUd = detail.SuggestedActionsByGPUd
	}
	if actions := ev.SuggestedRepairActions(); len(actions) > 0 {
		payload.SuggestedActionsByGPUd = &apiv1.SuggestedActions{RepairActions: actions}
	}
	if xidNum == xidPreemptiveCleanup {
		// Cleanup is evidence of application termination, not a new GPU fault.
		// Keep native and NVSentinel classification consistent so producer
		// delivery order cannot turn XID 45 into a health or repair request.
		detail, _ := GetDetail(xidNum)
		eventType = string(detail.EventType)
		payload.SuggestedActionsByGPUd = detail.SuggestedActionsByGPUd
	}
	if xidNum == 154 {
		payload.RecoveryAction = parseRecoveryAction(ev.Message)
		detail := recoveryDetail(payload.RecoveryAction)
		payload.Description = detail.Description
		payload.SuggestedActionsByGPUd = detail.SuggestedActionsByGPUd
		eventType = string(detail.EventType)
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		log.Logger.Errorw("failed to marshal nvsentinel xid payload", "error", err)
		return
	}

	event := &eventstore.Event{
		Time:    ev.GeneratedTimestamp,
		Name:    EventNameErrorXid,
		Type:    eventType,
		Message: ev.Message,
		ExtraInfo: map[string]string{
			EventKeyErrorXidData:        string(rawPayload),
			EventKeyDeviceUUID:          deviceUUID,
			EventKeyNVSentinelCheckName: ev.CheckName,
			EventKeyNVSentinelEventID:   ev.ID,
		},
	}
	if xidNum == 154 {
		event.ExtraInfo[eventKeyRecoveryTimestamp] = ev.GeneratedTimestamp.Format(time.RFC3339Nano)
	}

	// Coverage is reported by the start loop only after the bucket insert
	// succeeds. Until then the kmsg path stays free to store its own copy.
	select {
	case c.extraEventCh <- pendingEvent{event: event, nvsEvent: &ev, xid: xidNum}:
	case <-c.ctx.Done():
	}
}

// checkNameSyslogsSXIDError is the NVSentinel syslog monitor SXid check.
// NVSentinel labels both its Xid and SXid syslog checks with component
// class GPU. This component explicitly excludes the SXid check because
// the sxid component owns those events.
const checkNameSyslogsSXIDError = "SysLogsSXIDError"

// matchNVSentinelXid reports whether the NVSentinel event carries an Xid
// data point for this component. It returns the Xid number and the GPU
// UUID or PCI address.
//
// The matcher is data-driven rather than check-name-driven. An event
// qualifies when it targets the GPU component class and carries a numeric
// error code. The GPUd catalog enriches known codes. An unknown code is
// still stored — NVSentinel's detection must not be dropped just because
// the catalog is older than the hardware.
func (c *component) matchNVSentinelXid(ev nvsentinel.HealthEvent) (int, string, bool) {
	if ev.ComponentClass != "GPU" || ev.CheckName == checkNameSyslogsSXIDError {
		return 0, "", false
	}

	xidNum := -1
	for _, code := range ev.ErrorCodes {
		if n, err := strconv.Atoi(code); err == nil {
			xidNum = n
			break
		}
	}
	if xidNum < 0 {
		return 0, "", false
	}

	// Apply the same row-remapping ownership as the kmsg path.
	if c.rowRemappingOwnsXid(uint64(xidNum)) {
		return 0, "", false
	}

	// The syslog monitor includes the PCI address even when UUID lookup fails.
	deviceUUID, _ := ev.EntityValue("GPU_UUID")
	if deviceUUID == "" {
		deviceUUID, _ = ev.EntityValue("PCI")
	}
	if deviceUUID == "" {
		deviceUUID, _ = ev.EntityValue("GPU")
	}
	return xidNum, deviceUUID, true
}

// nvsentinelCoversXid reports whether NVSentinel reported this Xid data
// point within the dedup window. The kmsg path calls it to decide whether to
// suppress its own copy.
func (c *component) nvsentinelCoversXid(xidErr *Error) bool {
	if c.nvsSource == nil || xidErr == nil {
		return false
	}
	// XID 154 changes state: A -> None -> A can recur within the window.
	// Coverage has no shared occurrence ID or kernel ordering, so it cannot
	// prove that a matching transition is a duplicate. Retain the evidence.
	if xidErr.Xid == 154 {
		return false
	}

	deviceUUID := xidDeviceKey(xidErr.DeviceUUID, c.devices)
	if deviceUUID == "" {
		return false
	}

	return c.nvsSource.Covers(c.nvsDedupWindow, func(ev nvsentinel.HealthEvent) bool {
		// A healthy event carries no new data point: it must never
		// suppress a native incident. The source already excludes healthy
		// events from coverage; this guard keeps the intent explicit here.
		if ev.IsHealthy {
			return false
		}
		evXid, evUUID, ok := c.matchNVSentinelXid(ev)
		if !ok || evXid != xidErr.Xid {
			return false
		}
		pciAddress, _ := ev.EntityValue("PCI")
		return c.nvsXidMatchesDevice(deviceUUID, evUUID, pciAddress)
	})
}

// nvsXidMatchesDevice compares a native device key to NVSentinel's UUID
// and PCI entities. An unresolved native PCI key can match a reported PCI
// address directly, even when GPUd has no NVML inventory for the GPU.
func (c *component) nvsXidMatchesDevice(nativeKey, reportedID, reportedPCI string) bool {
	if nativeKey == "" {
		return false
	}
	if nativeKey == xidDeviceKey(reportedID, c.devices) {
		return true
	}
	return canonicalXidPCI(reportedPCI) != "" && nativeKey == xidDeviceKey(reportedPCI, nil)
}

// hasStoredXidTwin reports whether the bucket already holds an event for
// the same Xid data point within the dedup window around ts. It handles
// both the JSON payload format and the legacy plain-number format.
func (c *component) hasStoredXidTwin(xidNum int, deviceID, pciAddress string, ts time.Time) bool {
	// A matching XID 154 transition may be a new occurrence after recovery,
	// including while intervening events are still queued for insertion.
	if xidNum == 154 {
		return false
	}
	if deviceID == "" && pciAddress == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	events, err := c.eventBucket.Get(ctx, ts.Add(-c.nvsDedupWindow))
	cancel()
	if err != nil {
		log.Logger.Warnw("failed to check stored xid events", "error", err)
		return false
	}

	for _, stored := range events {
		if stored.Name != EventNameErrorXid {
			continue
		}
		if stored.Time.After(ts.Add(c.nvsDedupWindow)) {
			continue
		}

		raw := stored.ExtraInfo[EventKeyErrorXidData]
		// Try the JSON payload (the current format) first.
		var detail xidErrorEventDetail
		if err := json.Unmarshal([]byte(raw), &detail); err == nil {
			storedXid, ok := intFromUint64(detail.Xid)
			// Only correlate across producers. An earlier NVSentinel report
			// with the same code and device can be a separate occurrence.
			if detail.DataSource != dataSourceNVSentinel && ok && storedXid == xidNum &&
				c.nvsXidMatchesDevice(xidDeviceKey(detail.DeviceUUID, c.devices), deviceID, pciAddress) {
				return true
			}
			continue
		}
		// Fall back to the legacy plain-number format ("79").
		if legacyXid, err := strconv.Atoi(raw); err == nil && legacyXid == xidNum {
			// Legacy events carry the device UUID in the device_uuid key.
			storedUUID := stored.ExtraInfo[EventKeyDeviceUUID]
			if c.nvsXidMatchesDevice(xidDeviceKey(storedUUID, c.devices), deviceID, pciAddress) {
				return true
			}
		}
	}
	return false
}
