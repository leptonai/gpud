// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package processes tracks the NVIDIA per-GPU processes.
package processes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/olekukonko/tablewriter"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/log"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

const (
	// Name is the component name for NVIDIA GPU process monitoring.
	Name = "accelerator-nvidia-processes"

	getProcessesErrorConsecutiveThreshold = 5
)

var _ components.Component = &component{}

type component struct {
	ctx    context.Context
	cancel context.CancelFunc

	getTimeNowFunc func() time.Time

	nvmlInstance     nvidianvml.Instance
	getProcessesFunc func(uuid string, dev device.Device) (Processes, error)

	getProcessesErrorMu    sync.Mutex
	getProcessesErrorCount int

	lastMu          sync.RWMutex
	lastCheckResult *checkResult
}

// New returns the NVIDIA processes component.
func New(gpudInstance *components.GPUdInstance) (components.Component, error) {
	cctx, ccancel := context.WithCancel(gpudInstance.RootCtx)
	c := &component{
		ctx:    cctx,
		cancel: ccancel,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
		nvmlInstance:     gpudInstance.NVMLInstance,
		getProcessesFunc: GetProcesses,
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
	log.Logger.Infow("checking nvidia gpu processes")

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
		c.recordGetProcessesError(false)
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML instance is nil"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		return cr
	}
	if !inst.NVMLExists() {
		c.recordGetProcessesError(false)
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
		c.recordGetProcessesError(false)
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
		c.recordGetProcessesError(false)
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML is loaded but GPU is not detected (missing product name)"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
		return cr
	}

	devs := inst.Devices()
	if len(devs) == 0 {
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
	}
	uuids := make([]string, 0, len(devs))
	for uuid := range devs {
		uuids = append(uuids, uuid)
	}
	sort.Strings(uuids)

	var genericErr error
	var unsupportedUUIDs []string
	for _, uuid := range uuids {
		dev := devs[uuid]
		procs, err := c.getProcessesFunc(uuid, dev)
		if err != nil {
			if procs.UtilizationError != "" {
				// Process enumeration succeeded independently of the utilization query.
				cr.Processes = append(cr.Processes, procs)
				metricRunningProcesses.WithLabelValues(uuid).Set(float64(len(procs.RunningProcesses)))
			} else {
				metricRunningProcesses.DeleteLabelValues(uuid)
			}
			if errors.Is(err, nvmlerrors.ErrGPURequiresReset) {
				c.recordGetProcessesError(false)
				cr.affectedGPUUUIDs = []string{uuid}
				cr.err = err
				cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
				cr.health = apiv1.HealthStateTypeUnhealthy
				cr.reason = nvmlerrors.ErrGPURequiresReset.Error()
				cr.suggestedActions = &apiv1.SuggestedActions{
					Description: nvmlerrors.ErrGPURequiresReset.Error(),
					RepairActions: []apiv1.RepairActionType{
						apiv1.RepairActionTypeRebootSystem,
					},
				}
				log.Logger.Warnw(cr.reason, "uuid", uuid, "error", err)
				return cr
			}

			if errors.Is(err, nvmlerrors.ErrGPULost) {
				c.recordGetProcessesError(false)
				cr.affectedGPUUUIDs = []string{uuid}
				cr.err = err
				cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
				cr.health = apiv1.HealthStateTypeUnhealthy
				cr.reason = nvmlerrors.ErrGPULost.Error()
				cr.suggestedActions = &apiv1.SuggestedActions{
					Description: nvmlerrors.ErrGPULost.Error(),
					RepairActions: []apiv1.RepairActionType{
						apiv1.RepairActionTypeRebootSystem,
					},
				}
				log.Logger.Warnw(cr.reason, "uuid", uuid, "error", err)
				return cr
			}

			if genericErr == nil {
				genericErr = err
			}
			cr.affectedGPUUUIDs = append(cr.affectedGPUUUIDs, uuid)
			log.Logger.Warnw("error getting processes", "uuid", uuid, "error", err)
			// Keep scanning other GPUs so a transient query error on one GPU does
			// not hide a later GPU lost/reset error in the same component check;
			// the consecutive counter is evaluated only after this full scan.
			continue
		}

		cr.Processes = append(cr.Processes, procs)

		if !procs.GetComputeRunningProcessesSupported {
			unsupportedUUIDs = append(unsupportedUUIDs, uuid)
			metricRunningProcesses.DeleteLabelValues(uuid)
			continue
		}
		metricRunningProcesses.With(prometheus.Labels{"uuid": uuid}).Set(float64(len(procs.RunningProcesses)))
	}

	if genericErr != nil {
		cr.err = genericErr
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
		if len(cr.Processes) > 0 {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedPartial)
		}
		// Count one generic process-query failure per complete component check,
		// regardless of how many GPUs returned that generic error.
		consecutive := c.recordGetProcessesError(true)
		if consecutive < getProcessesErrorConsecutiveThreshold {
			cr.health = apiv1.HealthStateTypeHealthy
			cr.reason = fmt.Sprintf(
				"error getting processes (detected %d/%d consecutive checks)",
				consecutive,
				getProcessesErrorConsecutiveThreshold,
			)
			log.Logger.Warnw(cr.reason, "uuids", cr.affectedGPUUUIDs, "error", genericErr)
			return cr
		}

		cr.health = apiv1.HealthStateTypeUnhealthy
		cr.reason = fmt.Sprintf("error getting processes (failed continuously for %d checks)", getProcessesErrorConsecutiveThreshold)
		log.Logger.Warnw(cr.reason, "uuids", cr.affectedGPUUUIDs, "error", genericErr)
		return cr
	}

	// A clean full scan resets the counter, so generic process-query errors must
	// be uninterrupted across checks before this component becomes unhealthy.
	c.recordGetProcessesError(false)
	cr.health = apiv1.HealthStateTypeHealthy
	cr.reason = fmt.Sprintf("all %d GPU(s) were checked, no process issue found", len(devs))
	if unsupported := len(unsupportedUUIDs); unsupported > 0 {
		cr.affectedGPUUUIDs = unsupportedUUIDs
		cr.reason = fmt.Sprintf("compute process enumeration unsupported on %d/%d GPUs", unsupported, len(devs))
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedPartial)
		if unsupported == len(devs) {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		}
	}

	return cr
}

func (c *component) recordGetProcessesError(failed bool) int {
	c.getProcessesErrorMu.Lock()
	defer c.getProcessesErrorMu.Unlock()

	if !failed {
		c.getProcessesErrorCount = 0
		return 0
	}

	c.getProcessesErrorCount++
	return c.getProcessesErrorCount
}

var _ components.CheckResult = &checkResult{}

type checkResult struct {
	apiv1.Evaluation

	Processes        []Processes `json:"processes,omitempty"`
	affectedGPUUUIDs []string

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
	if len(cr.Processes) == 0 {
		return "no data"
	}

	buf := bytes.NewBuffer(nil)
	table := tablewriter.NewWriter(buf)
	table.SetAlignment(tablewriter.ALIGN_CENTER)
	table.SetHeader([]string{"GPU UUID", "Processes"})
	for _, proc := range cr.Processes {
		table.Append([]string{
			proc.UUID,
			fmt.Sprintf("%d", len(proc.RunningProcesses)),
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

	if len(cr.Processes) > 0 {
		b, _ := json.Marshal(cr)
		state.ExtraInfo = map[string]string{"data": string(b)}
	}
	state.SetAffectedGPUs(cr.affectedGPUUUIDs...)
	return apiv1.HealthStates{state}
}
