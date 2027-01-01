// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package xid tracks the NVIDIA GPU Xid errors scanning the kmsg
// See Xid messages https://docs.nvidia.com/deploy/gpu-debug-guidelines/index.html#xid-messages.
package xid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/olekukonko/tablewriter"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/eventstore"
	pkghost "github.com/leptonai/gpud/pkg/host"
	"github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/log"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	"github.com/leptonai/gpud/pkg/nvsentinel"
)

// Name is the name of the XID component.
const Name = "accelerator-nvidia-error-xid"

const (
	// StateNameErrorXid is the health state name for XID errors.
	StateNameErrorXid = "error_xid"

	// EventNameErrorXid is emitted when GPUd detects an XID error.
	EventNameErrorXid = "error_xid"
	// EventKeyErrorXidData stores the serialized XID payload.
	EventKeyErrorXidData = "data"
	// EventKeyDeviceUUID stores the device identifier associated with an XID event.
	EventKeyDeviceUUID = "device_uuid"

	// DefaultStateUpdatePeriod is the background XID state refresh period.
	DefaultStateUpdatePeriod = 30 * time.Second
)

var _ components.Component = &component{}

type component struct {
	ctx    context.Context
	cancel context.CancelFunc

	nvmlInstance nvidianvml.Instance
	devices      map[string]device.Device

	getTimeNowFunc   func() time.Time
	getThresholdFunc func() Thresholds

	rebootEventStore             pkghost.RebootEventStore
	eventBucket                  eventstore.Bucket
	kmsgWatcher                  kmsg.Watcher
	experimentalHealthValidation bool
	monitoring                   atomic.Bool

	readAllKmsg  func(context.Context) ([]kmsg.Message, error)
	extraEventCh chan pendingEvent

	lastMu          sync.RWMutex
	lastCheckResult *checkResult

	mu        sync.RWMutex
	currState apiv1.HealthState

	// nvsSource is the optional NVSentinel event source. When set, the
	// component prefers NVSentinel Xid data points and suppresses its own
	// kmsg detection of the same data point, except for XID 154, which uses
	// the native stream while it is running to preserve kernel ordering.
	nvsSource      nvsentinel.Source
	nvsDedupWindow time.Duration
	nvsUnsubscribe func()
	// ^ stop function returned by nvsSource.Subscribe
}

// New returns the NVIDIA XID component.
func New(gpudInstance *components.GPUdInstance) (components.Component, error) {
	cctx, ccancel := context.WithCancel(gpudInstance.RootCtx)
	c := &component{
		experimentalHealthValidation: gpudInstance.ExperimentalHealthValidation,
		ctx:                          cctx,
		cancel:                       ccancel,
		nvmlInstance:                 gpudInstance.NVMLInstance,

		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
		getThresholdFunc: GetDefaultThresholds,

		rebootEventStore: gpudInstance.RebootEventStore,
		extraEventCh:     make(chan pendingEvent, 256),
	}

	if gpudInstance.NVMLInstance != nil {
		c.devices = gpudInstance.NVMLInstance.Devices()
	}

	matchRecovery := isRecoveryMessage
	if c.experimentalHealthValidation {
		matchRecovery = isSensorRecoveryMessage
	}
	recoveryDedup := kmsg.WithExactDedupMatch(matchRecovery)

	if gpudInstance.EventStore != nil {
		var err error
		c.eventBucket, err = gpudInstance.EventStore.Bucket(Name)
		if err != nil {
			ccancel()
			return nil, err
		}

		if os.Geteuid() == 0 {
			c.kmsgWatcher, err = gpudInstance.NewKernelWatcher(cctx, recoveryDedup)
			if err != nil {
				c.eventBucket.Close()
				ccancel()
				return nil, err
			}
		}
	}

	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		c.readAllKmsg = gpudInstance.KernelReader(recoveryDedup)
	}

	if gpudInstance.NVSentinel != nil && c.eventBucket != nil {
		c.nvsSource = gpudInstance.NVSentinel
		c.nvsDedupWindow = gpudInstance.NVSentinelEventDedupWindow
		if c.nvsDedupWindow <= 0 {
			c.nvsDedupWindow = nvsentinel.DefaultEventDedupWindow
		}
		c.watchNVSentinel()
	}

	return c, nil
}

func (c *component) Name() string { return Name }

func (c *component) Tags() []string {
	return []string{
		"accelerator",
		"gpu",
		"nvidia",
		Name,
	}
}

func (c *component) IsSupported() bool {
	if c.nvmlInstance == nil {
		return false
	}
	return c.nvmlInstance.NVMLExists() && c.nvmlInstance.ProductName() != ""
}

func (c *component) Start() error {
	for {
		err := c.updateCurrentState()
		if err == nil {
			break
		}

		if errors.Is(err, context.Canceled) {
			log.Logger.Infow("context canceled, exiting")
			return nil
		}

		log.Logger.Errorw("failed to fetch current events", "error", err)
		select {
		case <-c.ctx.Done():
			return nil
		case <-time.After(1 * time.Second):
		}
	}

	// Run the event loop whenever any event source exists: the kmsg watcher
	// (root with /dev/kmsg) or the NVSentinel receiver. NVSentinel's syslog
	// health monitor may be the only kmsg reader on a node; without this,
	// NVSentinel events would queue in extraEventCh and never be stored.
	// A nil kmsgCh is never ready in start's select, which is fine.
	if c.kmsgWatcher != nil || c.nvsSource != nil {
		var kmsgCh <-chan kmsg.Message
		if c.kmsgWatcher != nil {
			ch, err := c.kmsgWatcher.Watch()
			if err != nil {
				return err
			}
			kmsgCh = ch
		}
		go c.start(kmsgCh, DefaultStateUpdatePeriod)
	}

	return nil
}

func (c *component) LastHealthStates() apiv1.HealthStates {
	c.mu.RLock()
	defer c.mu.RUnlock()
	state := c.currState
	if state.Evaluated == nil || (*state.Evaluated && !c.monitoring.Load()) {
		state.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
	}
	return apiv1.HealthStates{state}
}

func (c *component) Events(ctx context.Context, since time.Time) (apiv1.Events, error) {
	if c.eventBucket == nil {
		return nil, nil
	}

	events, err := c.eventBucket.Get(ctx, since)
	if err != nil {
		return nil, err
	}

	var ret apiv1.Events
	for _, event := range events {
		ev := resolveXIDEvent(event, c.devices)
		ret = append(ret, ev.ToEvent())
	}
	return ret, nil
}

func (c *component) Close() error {
	log.Logger.Debugw("closing component")

	c.cancel()

	if c.nvsUnsubscribe != nil {
		c.nvsUnsubscribe()
	}

	if c.kmsgWatcher != nil {
		cerr := c.kmsgWatcher.Close()
		if cerr != nil {
			log.Logger.Errorw("failed to close kmsg watcher", "error", cerr)
		}
	}
	if c.eventBucket != nil {
		c.eventBucket.Close()
	}

	return nil
}

// Check checks the current XID errors (e.g., "gpud scan")
// by reading all kmsg logs.
func (c *component) Check() components.CheckResult {
	log.Logger.Infow("checking nvidia gpu xid")

	cr := &checkResult{
		Evaluation: apiv1.Evaluated(),
		ts:         c.getTimeNowFunc(),
	}
	defer func() {
		if cr.err != nil && cr.Evaluated != nil && *cr.Evaluated {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
		}
		if cr.Evaluated != nil && *cr.Evaluated && c.nvmlInstance != nil && len(c.nvmlInstance.Devices()) == 0 {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
		}
		c.lastMu.Lock()
		c.lastCheckResult = cr
		c.lastMu.Unlock()
	}()

	if c.nvmlInstance == nil {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML instance is nil"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		return cr
	}
	if !c.nvmlInstance.NVMLExists() {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML library is not loaded"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		return cr
	}
	// Check for NVML initialization errors first.
	// This handles cases like "error getting device handle for index 'N': Unknown Error"
	// which corresponds to nvidia-smi showing "Unable to determine the device handle for GPU".
	if err := c.nvmlInstance.InitError(); err != nil {
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
		cr.health = apiv1.HealthStateTypeUnhealthy
		cr.reason = fmt.Sprintf("NVML initialization error: %v", err)
		cr.suggestedActions = &apiv1.SuggestedActions{
			RepairActions: []apiv1.RepairActionType{
				apiv1.RepairActionTypeRebootSystem,
			},
		}
		return cr
	}
	if c.nvmlInstance.ProductName() == "" {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML is loaded but GPU is not detected (missing product name)"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
		return cr
	}

	if c.readAllKmsg == nil {
		cr.reason = "kmsg reader is not set"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
		cr.health = apiv1.HealthStateTypeHealthy
		return cr
	}

	cctx, ccancel := context.WithTimeout(c.ctx, 30*time.Second)
	kmsgs, readErr := c.readAllKmsg(cctx)
	ccancel()
	if readErr != nil && len(kmsgs) == 0 {
		cr.err = readErr
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
		cr.reason = "failed to read kmsg"
		cr.health = apiv1.HealthStateTypeUnhealthy
		log.Logger.Warnw(cr.reason, "error", cr.err)
		return cr
	}

	var parseErr error
	for _, kmsg := range kmsgs {
		xidErr, err := c.matchKernelMessage(kmsg)
		if err != nil {
			if parseErr == nil {
				parseErr = fmt.Errorf("failed to parse Xid: %w", err)
			}
			continue
		}
		if xidErr == nil {
			continue
		}

		// Delegate only events covered by this GPU's row-remapping telemetry.
		if c.rowRemappingOwnsXid(uint64(xidErr.Xid)) {
			log.Logger.Warnw("discarding Xid 63/64 in favor of remapped-rows component", "xid", xidErr.Xid, "deviceUUID", xidErr.DeviceUUID)
			continue
		}

		cr.FoundErrors = append(cr.FoundErrors, FoundError{
			Kmsg:  kmsg,
			Error: *xidErr,
		})
	}

	cr.reason = fmt.Sprintf("matched %d xid errors from %d kmsg(s)", len(cr.FoundErrors), len(kmsgs))

	// Scan shares XID 154 recovery ownership with the durable consumer, while
	// retaining its existing non-154 Critical/Fatal => Unhealthy policy.
	var scanEvents eventstore.Events
	nonRecoveryUnhealthy := false
	for _, foundErr := range cr.FoundErrors {
		xidValue, ok := uint64FromInt(foundErr.Xid)
		if !ok {
			continue
		}
		payload := xidErrorEventDetail{
			DeviceUUID:     foundErr.DeviceUUID,
			Xid:            xidValue,
			RecoveryAction: foundErr.RecoveryAction,
		}
		if foundErr.Detail != nil {
			payload.Description = foundErr.Detail.Description
			payload.SubCode = foundErr.Detail.SubCode
			payload.ErrorStatus = foundErr.Detail.ErrorStatus
			payload.SubCodeDescription = foundErr.Detail.SubCodeDescription
			payload.NVLinkRegistersUnavailable = foundErr.Detail.NVLinkRegistersUnavailable
			payload.SuggestedActionsByGPUd = foundErr.Detail.SuggestedActionsByGPUd
		}
		raw, _ := json.Marshal(payload)
		event := eventstore.Event{Time: foundErr.Kmsg.Timestamp.Time, Name: EventNameErrorXid, ExtraInfo: map[string]string{EventKeyErrorXidData: string(raw)}}
		if foundErr.Xid == 154 && foundErr.Kmsg.BootID != "" {
			event.ExtraInfo[eventKeyKmsgSequence] = strconv.Itoa(foundErr.Kmsg.SequenceNumber)
			event.ExtraInfo[eventKeyKmsgBootID] = foundErr.Kmsg.BootID
		}
		if foundErr.Detail != nil {
			if foundErr.Xid != 154 && (foundErr.Detail.EventType == apiv1.EventTypeCritical || foundErr.Detail.EventType == apiv1.EventTypeFatal) {
				nonRecoveryUnhealthy = true
			}
			event.Type = string(foundErr.Detail.EventType)
		}
		scanEvents = append(scanEvents, event)
	}
	state := evolveHealthyStateWithThresholds(mergeEvents(nil, scanEvents), c.devices, GetDefaultRebootThreshold(), GetDefaultThresholds(), c.experimentalHealthValidation)
	cr.health = state.Health
	cr.err = errors.Join(readErr, parseErr)
	if cr.err != nil {
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedPartial)
		cr.reason += " (incomplete scan)"
	}
	if nonRecoveryUnhealthy || cr.err != nil {
		cr.health = apiv1.HealthStateTypeUnhealthy
	}
	cr.suggestedActions = state.SuggestedActions
	if len(scanEvents) > 0 {
		cr.reason += "; " + state.Reason
	}

	return cr
}

var _ components.CheckResult = &checkResult{}

type checkResult struct {
	apiv1.Evaluation

	FoundErrors []FoundError `json:"found_errors"`

	// timestamp of the last check
	ts time.Time
	// error from the last check
	err error

	// tracks the healthy evaluation result of the last check
	health apiv1.HealthStateType
	// tracks the suggested actions for the last check
	suggestedActions *apiv1.SuggestedActions
	// tracks the reason of the last check
	reason string
}

// FoundError represents a found XID error and its corresponding kmsg.
type FoundError struct {
	Kmsg kmsg.Message
	Error
}

func (cr *checkResult) ComponentName() string {
	return Name
}

func (cr *checkResult) String() string {
	if cr == nil {
		return ""
	}

	if len(cr.FoundErrors) == 0 {
		return "no xid error found"
	}

	now := time.Now().UTC()
	header := []string{"Time", "XID", "DeviceUUID", "Name", "Criticality", "Action(s)"}
	outputs := make([]string, 0, len(cr.FoundErrors))
	for _, foundErr := range cr.FoundErrors {
		action := "unknown"
		if foundErr.Detail != nil && foundErr.Detail.SuggestedActionsByGPUd != nil && len(foundErr.Detail.SuggestedActionsByGPUd.RepairActions) > 0 {
			actions := make([]string, 0, len(foundErr.Detail.SuggestedActionsByGPUd.RepairActions))
			for _, action := range foundErr.Detail.SuggestedActionsByGPUd.RepairActions {
				actions = append(actions, string(action))
			}
			action = strings.Join(actions, ", ")
		}

		criticality := "unknown"
		if foundErr.Detail != nil {
			criticality = string(foundErr.Detail.EventType)
		}

		name := "unknown"
		if foundErr.Detail != nil {
			name = foundErr.Detail.Description
		}

		buf := bytes.NewBuffer(nil)
		table := tablewriter.NewWriter(buf)
		table.SetAlignment(tablewriter.ALIGN_CENTER)
		table.SetHeader(header)
		table.Append([]string{
			foundErr.Kmsg.DescribeTimestamp(now),
			fmt.Sprintf("%d", foundErr.Xid),
			foundErr.DeviceUUID,
			name,
			criticality,
			action,
		})
		table.Render()
		outputs = append(outputs, buf.String())
	}

	return strings.Join(outputs, "\n\n")
}

func (cr *checkResult) Summary() string {
	if cr == nil {
		return ""
	}
	return cr.reason
}

func (cr *checkResult) HealthStateType() apiv1.HealthStateType {
	if cr == nil {
		return ""
	}
	return cr.health
}

func (cr *checkResult) getError() string {
	if cr == nil || cr.err == nil {
		return ""
	}
	return cr.err.Error()
}

func (cr *checkResult) HealthStates() apiv1.HealthStates {
	if cr == nil {
		return apiv1.HealthStates{
			{
				Time:       metav1.NewTime(time.Now().UTC()),
				Component:  Name,
				Name:       Name,
				Health:     apiv1.HealthStateTypeHealthy,
				Reason:     "no data yet",
				Evaluation: apiv1.NotEvaluated(apiv1.NotEvaluatedNoData),
			},
		}
	}

	state := apiv1.HealthState{
		Evaluation:       cr.Evaluation,
		Time:             metav1.NewTime(cr.ts),
		Component:        Name,
		Name:             Name,
		Reason:           cr.reason,
		Error:            cr.getError(),
		Health:           cr.health,
		SuggestedActions: cr.suggestedActions,
	}
	return apiv1.HealthStates{state}
}

func (c *component) start(kmsgCh <-chan kmsg.Message, updatePeriod time.Duration) {
	c.monitoring.Store(kmsgCh != nil || c.nvsSource != nil)
	defer c.monitoring.Store(false)

	replay := collectorReplay{started: time.Now()}
	ticker := time.NewTicker(updatePeriod)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return

		case <-ticker.C:
			if err := c.updateCurrentState(); err != nil {
				log.Logger.Debugw("failed to fetch current events", "error", err)
				continue
			}

		case pending := <-c.extraEventCh:
			if pending.event == nil {
				continue
			}
			fromNVSentinel := pending.nvsEvent != nil
			recoveryFromNVSentinel := fromNVSentinel && pending.xid == 154
			// NVSentinel replays journal batches using processing timestamps.
			// Prefer the native stream, including over copies queued before Start.
			if recoveryFromNVSentinel && kmsgCh != nil {
				continue
			}
			deviceID := pending.event.ExtraInfo[EventKeyDeviceUUID]
			// Check for a twin in the same loop that stores both producers'
			// events. A native copy can arrive while an NVSentinel event is queued.
			if fromNVSentinel {
				pciAddress, _ := pending.nvsEvent.EntityValue("PCI")
				if c.hasStoredXidTwin(pending.xid, deviceID, pciAddress, pending.event.Time) {
					if c.nvsSource != nil {
						c.nvsSource.RecordCoverage(*pending.nvsEvent)
					}
					continue
				}
			}
			if err := c.eventBucket.Insert(c.ctx, *pending.event); err != nil {
				log.Logger.Errorw("failed to create event", "error", err)
				continue
			}
			if fromNVSentinel {
				deviceUUID := convertBusIDToUUID(deviceID, c.devices)
				if strings.HasPrefix(deviceID, "GPU-") {
					deviceUUID = deviceID
				}
				metricXIDErrs.With(prometheus.Labels{
					"uuid": deviceUUID,
					"xid":  strconv.Itoa(pending.xid),
				}).Inc()
			}
			// Coverage is reported only after the insert succeeds: a failed
			// insert must never suppress native detection of this incident.
			if pending.nvsEvent != nil && c.nvsSource != nil {
				c.nvsSource.RecordCoverage(*pending.nvsEvent)
			}
			if err := c.updateCurrentState(); err != nil {
				log.Logger.Errorw("failed to update current state", "error", err)
				continue
			}

		case message, ok := <-kmsgCh:
			if !ok {
				// Resume NVSentinel delivery if the native reader exits.
				kmsgCh = nil
				if c.nvsSource == nil {
					c.monitoring.Store(false)
				}
				continue
			}
			xidErr, err := c.matchKernelMessage(message)
			if err != nil {
				log.Logger.Warnw("failed to parse Xid", "error", err)
				continue
			}
			if xidErr == nil {
				log.Logger.Debugw("not xid event, skip", "kmsg", message)
				continue
			}

			// Apply the same ownership as synchronous checks and event replay.
			if c.rowRemappingOwnsXid(uint64(xidErr.Xid)) {
				log.Logger.Warnw("discarding Xid 63/64 in favor of remapped-rows component", "xid", xidErr.Xid, "deviceUUID", xidErr.DeviceUUID)
				continue
			}

			// When NVSentinel already reported this incident, skip the
			// GPUd-native copy. Both detectors read the same kernel report.
			// Storing both copies would double-count the same incident in
			// thresholds.
			if c.nvsentinelCoversXid(xidErr) {
				log.Logger.Infow("nvsentinel covers this xid data point, skipping gpud-native insert",
					"xid", xidErr.Xid, "deviceUUID", xidErr.DeviceUUID)
				continue
			}

			id := uuid.New()
			var xidName string
			if xidErr.Detail != nil {
				xidName = xidErr.Detail.Description
			}
			logger := log.Logger.With("id", id, "xid", xidErr.Xid, "xidName", xidName, "deviceUUID", xidErr.DeviceUUID)
			logger.Infow("got xid event", "kmsg", message, "kmsgTimestamp", message.Timestamp.Unix())

			xidValue, ok := uint64FromInt(xidErr.Xid)
			if !ok {
				logger.Errorw("invalid negative xid code", "xid", xidErr.Xid)
				continue
			}

			xidPayload := xidErrorEventDetail{
				Time:           metav1.NewTime(message.Timestamp.Time),
				DataSource:     "kmsg",
				DeviceUUID:     xidErr.DeviceUUID,
				Xid:            xidValue,
				RecoveryAction: xidErr.RecoveryAction,
			}
			if xidErr.Detail != nil {
				xidPayload.SubCode = xidErr.Detail.SubCode
				xidPayload.SubCodeDescription = xidErr.Detail.SubCodeDescription
				xidPayload.InvestigatoryHint = xidErr.Detail.InvestigatoryHint
				xidPayload.Description = xidErr.Detail.Description
				xidPayload.ErrorStatus = xidErr.Detail.ErrorStatus
				xidPayload.NVLinkRegistersUnavailable = xidErr.Detail.NVLinkRegistersUnavailable
				xidPayload.SuggestedActionsByGPUd = xidErr.Detail.SuggestedActionsByGPUd
			}

			rawPayload, err := json.Marshal(xidPayload)
			if err != nil {
				logger.Errorw("failed to marshal xid payload", "error", err)
			}

			event := eventstore.Event{
				Time: message.Timestamp.Time,
				Name: EventNameErrorXid,
				ExtraInfo: map[string]string{
					EventKeyDeviceUUID: xidErr.DeviceUUID,
				},
			}
			if xidErr.Xid == 154 {
				// Keep producer precision and identity through SQLite's seconds-only
				// timestamp column, including repeated transitions within a second.
				event.ExtraInfo[eventKeyRecoveryTimestamp] = message.Timestamp.Format(time.RFC3339Nano)
				event.ExtraInfo[eventKeyKmsgSequence] = strconv.Itoa(message.SequenceNumber)
				if message.BootID != "" {
					event.ExtraInfo[eventKeyKmsgBootID] = message.BootID
				}
			}
			// IMPORTANT: Set event.Type from Match() result to preserve precise unit-based severity.
			//
			// Background: Match() calls lookupNVLinkRule() which correctly matches rules by
			// (Xid, Unit, ErrorStatus, IntrinfoPattern) for precise severity determination.
			//
			// Problem: getDetailWithSubCodeAndStatus() (used by addEventDetails) returns pre-built
			// details from buildNVLinkSubCodeDetails() which merges rules with the same
			// (Xid, SubCode, ErrorStatus) using maxEventType(). This causes different units
			// to merge incorrectly. For example:
			//   - XID 145 RLW_REMAP, ErrorStatus 0x00000001 → "Non-fatal"
			//   - XID 145 RLW_SRC_TRACK, ErrorStatus 0x00000001 → "Fatal"
			//   Both have SubCode=0, so they merge to "Fatal" (maxEventType escalates).
			//
			// Fix: By setting event.Type here, addEventDetails() will preserve it (see
			// health_state.go:228-229) instead of overwriting with the incorrectly merged value.
			//
			// See also: health_state.go addEventDetails() comment at lines 224-229.
			if xidErr.Detail != nil && xidErr.Detail.EventType != "" {
				event.Type = string(xidErr.Detail.EventType)
			}
			if len(rawPayload) > 0 {
				event.ExtraInfo[EventKeyErrorXidData] = string(rawPayload)
			} else {
				event.ExtraInfo[EventKeyErrorXidData] = strconv.FormatInt(int64(xidErr.Xid), 10)
			}
			sameEvent, err := c.eventBucket.Find(c.ctx, event)
			if err != nil {
				logger.Errorw("failed to check event existence", "error", err)
				continue
			}
			seen := sameEvent != nil
			if !seen && xidErr.Xid == 154 {
				seen, err = replay.contains(c.ctx, c.eventBucket, message)
				if err != nil {
					logger.Warnw("could not check collector replay, recording recovery event", "error", err)
				}
			}
			if seen {
				logger.Infow("find the same event, skip inserting it")
				continue
			}
			if err = c.eventBucket.Insert(c.ctx, event); err != nil {
				logger.Errorw("failed to create event", "error", err)
				continue
			}
			logger.Infow("inserted the event successfully")
			metricXIDErrs.With(prometheus.Labels{
				"uuid": convertBusIDToUUID(xidErr.DeviceUUID, c.devices),
				"xid":  strconv.Itoa(xidErr.Xid),
			}).Inc()
			if err = c.updateCurrentState(); err != nil {
				logger.Errorw("failed to update current state", "error", err)
				continue
			}
		}
	}
}

func (c *component) updateCurrentState() (retErr error) {
	defer func() {
		if retErr != nil {
			c.mu.Lock()
			c.currState.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
			c.mu.Unlock()
		}
	}()
	if c.rebootEventStore == nil || c.eventBucket == nil {
		return nil
	}

	now := c.getTimeNowFunc()
	rebootThreshold := GetDefaultRebootThreshold()
	thresholds := GetDefaultThresholds()
	if c.getThresholdFunc != nil {
		thresholds = c.getThresholdFunc()
	}

	var rebootErr string
	rebootEvents, err := c.rebootEventStore.GetRebootEvents(c.ctx, now.Add(-GetLookbackPeriod()))
	if err != nil {
		rebootErr = fmt.Sprintf("failed to get reboot events: %v", err)
		log.Logger.Errorw("failed to get reboot events", "error", err)
	}

	localEvents, err := c.eventBucket.Get(c.ctx, now.Add(-GetLookbackPeriod()))
	if err != nil {
		return fmt.Errorf("failed to get all events: %w", err)
	}
	localEvents = trimEventsAfterSetHealthy(localEvents)
	events := mergeEvents(rebootEvents, localEvents)
	events = c.eventsForHealth(events)

	c.mu.Lock()
	c.currState = evolveHealthyStateWithThresholds(events, c.devices, rebootThreshold, thresholds, c.experimentalHealthValidation)
	c.currState.Evaluation = apiv1.Evaluated()
	if !c.monitoring.Load() {
		c.currState.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
	}
	if rebootErr != "" {
		c.currState.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedPartial)
		c.currState.Error = fmt.Sprintf("%s\n%s", rebootErr, c.currState.Error)
	}
	c.mu.Unlock()

	return nil
}

// rowRemappingOwnsXid limits delegation to failures covered by row telemetry.
func (c *component) rowRemappingOwnsXid(code uint64) bool {
	if c.nvmlInstance == nil || !c.nvmlInstance.GetMemoryErrorManagementCapabilities().RowRemapping {
		return false
	}
	// Keep memory recovery owned by the memory component for every family.
	// Rubin bank/channel recovery needs hardware qualification before Xid 64
	// alone can introduce a new reboot or hardware-inspection escalation policy.
	return code == 63 || code == 64
}

// eventsForHealth applies the same ownership as live ingestion to stored events.
// Stored events remain available for diagnostics.
func (c *component) eventsForHealth(events eventstore.Events) eventstore.Events {
	if c.nvmlInstance == nil || !c.nvmlInstance.GetMemoryErrorManagementCapabilities().RowRemapping {
		return events
	}
	filtered := make(eventstore.Events, 0, len(events))
	for _, event := range events {
		if event.Name == EventNameErrorXid {
			raw := event.ExtraInfo[EventKeyErrorXidData]
			var detail xidErrorEventDetail
			if err := json.Unmarshal([]byte(raw), &detail); err != nil {
				// Older stores encode only the numeric Xid.
				detail.Xid, _ = strconv.ParseUint(raw, 10, 64)
			}
			if c.rowRemappingOwnsXid(detail.Xid) {
				continue
			}
		}
		filtered = append(filtered, event)
	}
	return filtered
}

// mergeEvents merges two event slices and returns a time descending sorted new slice
func mergeEvents(a, b eventstore.Events) eventstore.Events {
	totalLen := len(a) + len(b)
	if totalLen == 0 {
		return nil
	}
	result := make(eventstore.Events, 0, totalLen)
	result = append(result, a...)
	result = append(result, b...)
	for i := range result {
		if raw := result[i].ExtraInfo[eventKeyRecoveryTimestamp]; raw != "" {
			if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil && ts.Unix() == result[i].Time.Unix() {
				result[i].Time = ts
			}
		}
	}

	sort.SliceStable(result, func(i, j int) bool {
		return result[i].Time.After(result[j].Time)
	})

	return result
}

func trimEventsAfterSetHealthy(events eventstore.Events) eventstore.Events {
	for idx, event := range events {
		if event.Name == "SetHealthy" {
			if idx == 0 {
				return nil
			}
			trimmed := make(eventstore.Events, idx)
			copy(trimmed, events[:idx])
			return trimmed
		}
	}
	return events
}
