// Package persistencemode tracks the NVIDIA persistence mode.
package persistencemode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	getTimeNowFunc func() time.Time

	nvmlInstance           nvidianvml.Instance
	getPersistenceModeFunc func(uuid string, dev device.Device) (PersistenceMode, error)

	// daemonPersistenceModesFunc returns GPU minor numbers currently held open
	// by nvidia-persistenced when raw NVML reports disabled.
	daemonPersistenceModesFunc func(string) (map[int]bool, error)
	procRoot                   string

	eventBucket eventstore.Bucket

	checkMu    sync.Mutex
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
		nvmlInstance:               gpudInstance.NVMLInstance,
		getPersistenceModeFunc:     GetPersistenceMode,
		daemonPersistenceModesFunc: daemonPersistenceModes,
		procRoot:                   "/proc",
	}
	c.inspection.restore(cctx, gpudInstance.DBRW, host.BootID())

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
	if c.nvmlInstance == nil {
		return false
	}
	return c.nvmlInstance.NVMLExists() && c.nvmlInstance.ProductName() != ""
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

	if c.eventBucket != nil {
		c.eventBucket.Close()
	}

	return nil
}

func (c *component) Check() components.CheckResult {
	c.checkMu.Lock()
	defer c.checkMu.Unlock()
	log.Logger.Infow("checking nvidia gpu persistence mode")

	now := c.getTimeNowFunc()
	var disabled []string
	cr := &checkResult{
		ts: now.UTC(),
	}
	defer func() {
		if c.inspection.observe(c.ctx, now, disabled) {
			cr.suggestedActions = &apiv1.SuggestedActions{
				Description:   "GPU persistence mode has been disabled for at least one hour. Inspect the driver and nvidia-persistenced, enable persistence mode on affected GPUs, and verify recovery.",
				RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeHardwareInspection},
			}
		}
		c.lastMu.Lock()
		c.lastCheckResult = cr
		c.lastMu.Unlock()
	}()

	if c.nvmlInstance == nil {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML instance is nil"
		return cr
	}
	if !c.nvmlInstance.NVMLExists() {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML library is not loaded"
		return cr
	}
	// Check for NVML initialization errors first.
	// This handles cases like "error getting device handle for index 'N': Unknown Error"
	// which corresponds to nvidia-smi showing "Unable to determine the device handle for GPU".
	if err := c.nvmlInstance.InitError(); err != nil {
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
		return cr
	}

	devs := c.nvmlInstance.Devices()
	for uuid, dev := range devs {
		persistenceMode, err := c.getPersistenceModeFunc(uuid, dev)
		if err != nil {
			cr.err = err
			cr.health = apiv1.HealthStateTypeUnhealthy
			cr.reason = "error getting persistence mode"

			if errors.Is(err, nvmlerrors.ErrGPURequiresReset) {
				cr.reason = nvmlerrors.ErrGPURequiresReset.Error()
				cr.suggestedActions = &apiv1.SuggestedActions{
					Description: nvmlerrors.ErrGPURequiresReset.Error(),
					RepairActions: []apiv1.RepairActionType{
						apiv1.RepairActionTypeRebootSystem,
					},
				}
			}

			if errors.Is(err, nvmlerrors.ErrGPULost) {
				cr.reason = nvmlerrors.ErrGPULost.Error()
				cr.suggestedActions = &apiv1.SuggestedActions{
					Description: nvmlerrors.ErrGPULost.Error(),
					RepairActions: []apiv1.RepairActionType{
						apiv1.RepairActionTypeRebootSystem,
					},
				}
			}

			log.Logger.Warnw(cr.reason, "uuid", uuid, "error", cr.err)
			return cr
		}

		cr.PersistenceModes = append(cr.PersistenceModes, persistenceMode)
	}

	// Effective persistence fallback (LEP-6504): on daemon-managed platforms,
	// nvmlDeviceGetPersistenceMode can report DISABLED while the persistence
	// daemon actively holds that GPU open. Inspect the daemon's file descriptors
	// once, only when needed, and match the open /dev/nvidiaN handle to the
	// device's NVML minor number.
	var daemonModes map[int]bool
	var daemonModesErr error
	daemonModesChecked := false
	for i := range cr.PersistenceModes {
		pm := &cr.PersistenceModes[i]
		if !pm.Supported || pm.Enabled {
			continue
		}
		if !daemonModesChecked && c.daemonPersistenceModesFunc != nil {
			daemonModes, daemonModesErr = c.daemonPersistenceModesFunc(c.procRoot)
			daemonModesChecked = true
			if daemonModesErr != nil {
				log.Logger.Debugw("failed to inspect nvidia-persistenced device handles; retaining NVML result", "error", daemonModesErr)
			}
		}
		if errors.Is(daemonModesErr, errDaemonNotFound) {
			disabled = append(disabled, pm.UUID)
			continue
		}
		if !daemonModesChecked || daemonModesErr != nil || pm.minorNumber < 0 {
			continue // An inconclusive snapshot cannot advance the inspection timer.
		}
		if !daemonModes[pm.minorNumber] {
			disabled = append(disabled, pm.UUID)
			continue
		}
		rawEnabled := pm.Enabled
		pm.NVMLReportedEnabled = &rawEnabled
		pm.Enabled = true
		pm.EffectiveStateSource = "nvidia-persistenced"
		log.Logger.Infow("verified daemon-managed persistence from open GPU device handle",
			"uuid", pm.UUID, "busID", pm.BusID, "minorNumber", pm.minorNumber)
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
	reason string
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
				Time:      metav1.NewTime(time.Now().UTC()),
				Component: Name,
				Name:      Name,
				Health:    apiv1.HealthStateTypeHealthy,
				Reason:    "no data yet",
			},
		}
	}

	state := apiv1.HealthState{
		Time:      metav1.NewTime(cr.ts),
		Component: Name,
		Name:      Name,
		Reason:    cr.reason,
		Error:     cr.getError(),
		Health:    cr.health,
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
