// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package power tracks the NVIDIA per-GPU power usage.
package power

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/olekukonko/tablewriter"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/log"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

// Name is the name of the NVIDIA power component.
const Name = "accelerator-nvidia-power"

var _ components.Component = &component{}

type component struct {
	ctx    context.Context
	cancel context.CancelFunc

	getTimeNowFunc func() time.Time

	nvmlInstance nvidianvml.Instance
	getPowerFunc func(uuid string, dev device.Device) (Power, error)

	lastMu          sync.RWMutex
	lastCheckResult *checkResult
}

// New creates a NVIDIA power component.
func New(gpudInstance *components.GPUdInstance) (components.Component, error) {
	cctx, ccancel := context.WithCancel(gpudInstance.RootCtx)
	c := &component{
		ctx:    cctx,
		cancel: ccancel,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
		nvmlInstance: gpudInstance.NVMLInstance,
		getPowerFunc: GetPower,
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
		ticker := time.NewTicker(time.Minute)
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

func (c *component) Events(_ context.Context, _ time.Time) (apiv1.Events, error) {
	return nil, nil
}

func (c *component) Close() error {
	log.Logger.Debugw("closing component")

	c.cancel()

	return nil
}

func (c *component) Check() components.CheckResult {
	log.Logger.Infow("checking nvidia gpu power")

	cr := &checkResult{
		Evaluation: apiv1.Evaluated(),
		ts:         c.getTimeNowFunc(),
	}
	defer func() {
		if cr.err != nil && cr.Evaluated != nil && *cr.Evaluated {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
		}
		c.lastMu.Lock()
		c.lastCheckResult = cr
		c.lastMu.Unlock()
	}()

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
	for uuid, dev := range devs {
		power, err := c.getPowerFunc(uuid, dev)
		if err != nil {
			metricCurrentUsageMilliWatts.DeleteLabelValues(uuid)
			metricEnforcedLimitMilliWatts.DeleteLabelValues(uuid)
			metricUsedPercent.DeleteLabelValues(uuid)
			cr.err = err
			cr.affectedGPUUUIDs = append(cr.affectedGPUUUIDs, uuid)
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
			cr.health = apiv1.HealthStateTypeUnhealthy
			cr.reason = "error getting power"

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

			log.Logger.Warnw(cr.reason, "error", err)
			return cr
		}
		cr.Powers = append(cr.Powers, power)

		if power.GetPowerUsageSupported {
			metricCurrentUsageMilliWatts.WithLabelValues(uuid).Set(float64(power.UsageMilliWatts))
		} else {
			metricCurrentUsageMilliWatts.DeleteLabelValues(uuid)
		}
		if power.GetPowerLimitSupported {
			metricEnforcedLimitMilliWatts.WithLabelValues(uuid).Set(float64(power.EnforcedLimitMilliWatts))
		} else {
			metricEnforcedLimitMilliWatts.DeleteLabelValues(uuid)
		}

		usedPct, err := power.GetUsedPercent()
		if err != nil {
			metricUsedPercent.DeleteLabelValues(uuid)
			cr.err = err
			cr.affectedGPUUUIDs = append(cr.affectedGPUUUIDs, uuid)
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
			cr.health = apiv1.HealthStateTypeUnhealthy
			cr.reason = "error getting used percent"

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

			log.Logger.Warnw(cr.reason, "error", err)
			return cr
		}
		hasLimit := power.GetPowerLimitSupported && power.EnforcedLimitMilliWatts > 0 ||
			power.GetPowerManagementLimitSupported && power.ManagementLimitMilliWatts > 0
		if power.GetPowerUsageSupported && hasLimit {
			metricUsedPercent.WithLabelValues(uuid).Set(usedPct)
		} else {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
			metricUsedPercent.DeleteLabelValues(uuid)
		}
	}

	cr.health = apiv1.HealthStateTypeHealthy
	cr.reason = fmt.Sprintf("all %d GPU(s) were checked, no power issue found", len(devs))

	return cr
}

var _ components.CheckResult = &checkResult{}

type checkResult struct {
	affectedGPUUUIDs []string
	apiv1.Evaluation

	Powers []Power `json:"powers,omitempty"`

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
	if len(cr.Powers) == 0 {
		return "no data"
	}

	buf := bytes.NewBuffer(nil)
	table := tablewriter.NewWriter(buf)
	table.SetAlignment(tablewriter.ALIGN_CENTER)
	table.SetHeader([]string{"GPU UUID", "GPU Bus ID", "Current usage", "Enforced limit", "Used %"})
	for _, power := range cr.Powers {
		table.Append([]string{
			power.UUID,
			power.BusID,
			fmt.Sprintf("%d", power.UsageMilliWatts),
			fmt.Sprintf("%d", power.EnforcedLimitMilliWatts),
			power.UsedPercent,
		})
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

	// propagate suggested actions to health state if present
	if cr.suggestedActions != nil {
		state.SuggestedActions = cr.suggestedActions
	}

	if len(cr.Powers) > 0 {
		b, _ := json.Marshal(cr)
		state.ExtraInfo = map[string]string{"data": string(b)}
	}
	state.SetAffectedGPUs(cr.affectedGPUUUIDs...)
	return apiv1.HealthStates{state}
}
