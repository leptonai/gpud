// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package persistencemode tracks the NVIDIA persistence mode.
package persistencemode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/olekukonko/tablewriter"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/host"
	"github.com/leptonai/gpud/pkg/log"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

// Name is the ID of the NVIDIA persistence mode component.
const Name = "accelerator-nvidia-persistence-mode"

const checkInterval = 30 * time.Second

const (
	// EventNamePersistenceModeDisabled is emitted when persistence mode is detected as disabled.
	EventNamePersistenceModeDisabled = "persistence_mode_disabled"

	// EventKeyDeviceUUID stores the device UUID associated with the event.
	EventKeyDeviceUUID = "device_uuid"
	// EventKeyDeviceBusID stores the PCI bus ID associated with the event.
	EventKeyDeviceBusID = "device_bus_id"
)

var _ components.Component = &component{}

type component struct {
	ctx    context.Context
	cancel context.CancelFunc

	getTimeNowFunc     func() time.Time
	getBootElapsedFunc func() (time.Duration, error)

	nvmlInstance           nvidianvml.Instance
	getPersistenceModeFunc func(uuid string, dev device.Device) (PersistenceMode, error)

	// daemonPersistenceModesFunc returns GPU minor numbers currently held open
	// by nvidia-persistenced when raw NVML reports disabled.
	daemonPersistenceModesFunc func(string) (map[int]bool, error)
	procRoot                   string

	eventBucket eventstore.Bucket

	checkMu    sync.Mutex
	closed     bool
	inspection inspectionWindow

	lastMu          sync.RWMutex
	lastCheckResult *checkResult
}

// New creates a NVIDIA persistence mode component.
func New(gpudInstance *components.GPUdInstance) (components.Component, error) {
	cctx, ccancel := context.WithCancel(gpudInstance.RootCtx)
	c := &component{
		ctx:                        cctx,
		cancel:                     ccancel,
		getTimeNowFunc:             time.Now,
		getBootElapsedFunc:         bootElapsed,
		nvmlInstance:               gpudInstance.NVMLInstance,
		getPersistenceModeFunc:     GetPersistenceMode,
		daemonPersistenceModesFunc: daemonPersistenceModes,
		procRoot:                   "/proc",
	}
	if gpudInstance.DBRW != nil {
		c.inspection = newInspectionWindow(gpudInstance.DBRW, host.BootID())
	}

	if gpudInstance.EventStore != nil {
		var err error
		c.eventBucket, err = gpudInstance.EventStore.Bucket(Name)
		if err != nil {
			ccancel()
			return nil, err
		}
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
	if c.nvmlInstance == nil || !c.nvmlInstance.NVMLExists() {
		return false
	}
	// Failed device enumeration leaves the product name empty. Callers still
	// need the initialization error and recovery action reported by Check.
	return c.nvmlInstance.InitError() != nil || c.nvmlInstance.ProductName() != ""
}

func (c *component) Start() error {
	go func() {
		ticker := time.NewTicker(checkInterval)
		defer ticker.Stop()

		for {
			_ = c.Check()

			select {
			case <-c.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return nil
}

func (c *component) LastHealthStates() apiv1.HealthStates {
	c.lastMu.RLock()
	lastCheckResult := c.lastCheckResult
	c.lastMu.RUnlock()
	return lastCheckResult.HealthStates()
}

func (c *component) Events(ctx context.Context, since time.Time) (apiv1.Events, error) {
	if c.eventBucket == nil {
		return nil, nil
	}

	evs, err := c.eventBucket.Get(ctx, since)
	if err != nil {
		return nil, err
	}
	return evs.Events(), nil
}

func (c *component) Close() error {
	log.Logger.Debugw("closing component")

	c.cancel()
	c.checkMu.Lock()
	defer c.checkMu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true

	if c.eventBucket != nil {
		c.eventBucket.Close()
	}

	return c.inspection.close(context.WithoutCancel(c.ctx))
}

func (c *component) Check() components.CheckResult {
	c.checkMu.Lock()
	defer c.checkMu.Unlock()
	if c.closed {
		c.lastMu.RLock()
		defer c.lastMu.RUnlock()
		if c.lastCheckResult == nil {
			return &checkResult{ts: c.getTimeNowFunc().UTC(), Evaluation: apiv1.NotEvaluated(apiv1.NotEvaluatedNoData), health: apiv1.HealthStateTypeHealthy, reason: "no data yet"}
		}
		return c.lastCheckResult
	}
	log.Logger.Infow("checking nvidia gpu persistence mode")

	now := c.getTimeNowFunc()
	var uptime time.Duration
	var disabled []string
	cr := &checkResult{
		Evaluation: apiv1.Evaluated(),
		ts:         now.UTC(),
	}
	defer func() {
		if cr.err != nil && cr.Evaluated != nil && *cr.Evaluated {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
		}
		inspect := c.inspection.observe(uptime, disabled)
		if len(inspect) > 0 {
			previous := cr.suggestedActions
			cr.suggestedActions = &apiv1.SuggestedActions{
				Description:   fmt.Sprintf("Persistence mode has been disabled for at least one hour on %s. Check the host driver or driver container and nvidia-persistenced. If the host requires persistence, run nvidia-smi -i <GPU UUID> -pm 1 as root for each listed GPU and verify recovery.", strings.Join(inspect, ", ")),
				RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeHardwareInspection},
			}
			if previous != nil {
				cr.suggestedActions.RepairActions = append(cr.suggestedActions.RepairActions, previous.RepairActions...)
				cr.suggestedActions.Description += " " + previous.Description
			}
		}
		c.lastMu.Lock()
		c.lastCheckResult = cr
		c.lastMu.Unlock()
	}()

	// Consume the checkpoint before observing devices. A transient storage error
	// leaves this check retryable without stopping other GPUd components.
	if err := c.inspection.restore(c.ctx, now); err != nil {
		cr.err = fmt.Errorf("consume persistence mode checkpoint: %w", err)
		cr.reason = "persistence mode check unavailable"
		cr.health = apiv1.HealthStateTypeDegraded
		return cr
	}

	inst, release := nvidianvml.Acquire(c.nvmlInstance)
	defer release()
	if inst == nil {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML instance is nil"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		return cr
	}
	if !inst.NVMLExists() {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML library is not loaded"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		return cr
	}
	// Check for NVML initialization errors first.
	// This handles cases like "error getting device handle for index 'N': Unknown Error"
	// which corresponds to nvidia-smi showing "Unable to determine the device handle for GPU".
	if err := inst.InitError(); err != nil {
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
	if inst.ProductName() == "" {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML is loaded but GPU is not detected (missing product name)"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
		return cr
	}

	devs := inst.Devices()
	if len(devs) == 0 {
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
	}
	var queryErrors []error
	for _, uuid := range slices.Sorted(maps.Keys(devs)) {
		persistenceMode, err := c.getPersistenceModeFunc(uuid, devs[uuid])
		if err != nil {
			log.Logger.Warnw("error getting persistence mode", "uuid", uuid, "error", err)
			queryErrors = append(queryErrors, fmt.Errorf("%s: %w", uuid, err))
			continue
		}

		cr.PersistenceModes = append(cr.PersistenceModes, persistenceMode)
	}

	// NVML can report DISABLED while nvidia-persistenced holds that GPU
	// open on daemon-managed platforms. Inspect the daemon's file descriptors
	// once, only when needed, and match the open /dev/nvidiaN handle to the
	// device's NVML minor number.
	var daemonModes map[int]bool
	var daemonModesErr error
	daemonModesChecked := false
	for i := range cr.PersistenceModes {
		pm := &cr.PersistenceModes[i]
		if !pm.Supported || pm.Enabled || c.daemonPersistenceModesFunc == nil {
			continue
		}
		if !daemonModesChecked {
			daemonModes, daemonModesErr = c.daemonPersistenceModesFunc(c.procRoot)
			daemonModesChecked = true
			if daemonModesErr != nil {
				log.Logger.Debugw("nvidia-persistenced device scan", "error", daemonModesErr)
			}
		}
		if !daemonModes[pm.minorNumber] {
			// A complete, empty scan rules out daemon persistence for
			// every GPU, even if NVML could not supply its minor number.
			if daemonModesErr == nil && (len(daemonModes) == 0 || pm.minorNumber >= 0) {
				disabled = append(disabled, pm.UUID)
			}
			continue
		}
		rawEnabled := pm.Enabled
		pm.NVMLReportedEnabled = &rawEnabled
		pm.Enabled = true
		pm.EffectiveStateSource = "nvidia-persistenced"
		log.Logger.Infow("verified daemon-managed persistence from open GPU device handle",
			"uuid", pm.UUID, "busID", pm.BusID, "minorNumber", pm.minorNumber)
	}

	if len(disabled) > 0 {
		cr.disabledMessage = "Persistence mode disabled on " + strings.Join(disabled, ", ")
		var err error
		uptime, err = c.getBootElapsedFunc()
		if err != nil {
			log.Logger.Warnw("failed to time persistence mode observations", "error", err)
			disabled = nil
		}
	}

	notEnabled := []string{}
	for _, pm := range cr.PersistenceModes {
		if pm.Supported && !pm.Enabled {
			notEnabled = append(notEnabled, fmt.Sprintf("%s persistence mode supported but not enabled", pm.UUID))

			if c.eventBucket != nil {
				ev := eventstore.Event{
					Component: Name,
					Time:      cr.ts,
					Name:      EventNamePersistenceModeDisabled,
					Type:      string(apiv1.EventTypeWarning),
					Message:   fmt.Sprintf("GPU %s (%s) persistence mode is supported but not enabled", pm.UUID, pm.BusID),
					ExtraInfo: map[string]string{
						EventKeyDeviceUUID:  pm.UUID,
						EventKeyDeviceBusID: pm.BusID,
					},
				}

				findCtx, findCancel := context.WithTimeout(c.ctx, 15*time.Second)
				found, findErr := c.eventBucket.Find(findCtx, ev)
				findCancel()
				if findErr != nil {
					log.Logger.Warnw("error finding persistence mode event", "uuid", pm.UUID, "error", findErr)
				} else if found == nil {
					insertCtx, insertCancel := context.WithTimeout(c.ctx, 15*time.Second)
					insertErr := c.eventBucket.Insert(insertCtx, ev)
					insertCancel()
					if insertErr != nil {
						log.Logger.Warnw("error inserting persistence mode event", "uuid", pm.UUID, "error", insertErr)
					} else {
						log.Logger.Infow("recorded persistence mode disabled event", "uuid", pm.UUID, "bus_id", pm.BusID)
					}
				}
			}
		}
	}

	if len(queryErrors) > 0 {
		cr.err = errors.Join(queryErrors...)
		cr.health = apiv1.HealthStateTypeUnhealthy
		cr.reason = "error getting persistence mode"
		for _, rebootErr := range []error{nvmlerrors.ErrGPULost, nvmlerrors.ErrGPURequiresReset} {
			if errors.Is(cr.err, rebootErr) {
				cr.reason = rebootErr.Error()
				cr.suggestedActions = &apiv1.SuggestedActions{
					Description:   cr.reason,
					RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem},
				}
				break
			}
		}
		cr.reason = strings.Join(append(notEnabled, cr.reason), ", ")
		return cr
	}
	if len(notEnabled) > 0 {
		cr.health = apiv1.HealthStateTypeUnhealthy
		if len(notEnabled) == len(cr.PersistenceModes) {
			cr.reason = fmt.Sprintf("all %d GPU(s) disabled persistence mode", len(devs))
		} else {
			cr.reason = strings.Join(notEnabled, ", ")
		}
	} else {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = fmt.Sprintf("all %d GPU(s) were checked, no persistence mode issue found", len(devs))
		daemonManagedCount := 0
		for _, pm := range cr.PersistenceModes {
			if pm.EffectiveStateSource == "nvidia-persistenced" && pm.Enabled {
				daemonManagedCount++
			}
		}
		if daemonManagedCount > 0 {
			cr.reason = fmt.Sprintf("%s (%d GPU(s) verified via nvidia-persistenced)", cr.reason, daemonManagedCount)
		}
	}

	return cr
}

var _ components.CheckResult = &checkResult{}

type checkResult struct {
	apiv1.Evaluation

	PersistenceModes []PersistenceMode `json:"persistence_modes,omitempty"`

	// timestamp of the last check
	ts time.Time
	// error from the last check
	err error

	// tracks the healthy evaluation result of the last check
	health apiv1.HealthStateType
	// tracks the suggested actions for the last check
	suggestedActions *apiv1.SuggestedActions
	// tracks the reason of the last check
	reason          string
	disabledMessage string
}

func (cr *checkResult) ComponentName() string {
	return Name
}

func (cr *checkResult) String() string {
	if cr == nil {
		return ""
	}
	if len(cr.PersistenceModes) == 0 {
		return "no data"
	}

	buf := bytes.NewBuffer(nil)
	table := tablewriter.NewWriter(buf)
	table.SetAlignment(tablewriter.ALIGN_CENTER)
	table.SetHeader([]string{"GPU UUID", "GPU Bus ID", "Persistence Mode Enabled", "Persistence Mode Supported"})
	for _, persistenceMode := range cr.PersistenceModes {
		table.Append([]string{persistenceMode.UUID, persistenceMode.BusID, fmt.Sprintf("%t", persistenceMode.Enabled), fmt.Sprintf("%t", persistenceMode.Supported)})
	}
	table.Render()

	return buf.String()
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
		Evaluation: cr.Evaluation,
		Time:       metav1.NewTime(cr.ts),
		Component:  Name,
		Name:       Name,
		Reason:     cr.reason,
		Error:      cr.getError(),
		Health:     cr.health,
	}

	if cr.disabledMessage != "" {
		if state.Error == "" {
			state.Error = cr.disabledMessage
		} else {
			state.Error = cr.disabledMessage + "; " + state.Error
		}
	}

	// propagate suggested actions to health state if present
	if cr.suggestedActions != nil {
		state.SuggestedActions = cr.suggestedActions
	}

	if len(cr.PersistenceModes) > 0 {
		b, _ := json.Marshal(cr)
		state.ExtraInfo = map[string]string{"data": string(b)}
	}
	return apiv1.HealthStates{state}
}
