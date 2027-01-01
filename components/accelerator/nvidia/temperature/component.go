// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package temperature tracks the NVIDIA per-GPU temperatures.
package temperature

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
	"github.com/leptonai/gpud/pkg/log"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

// Name is the ID of the NVIDIA temperature component.
const Name = "accelerator-nvidia-temperature"

var _ components.Component = &component{}

type component struct {
	ctx    context.Context
	cancel context.CancelFunc

	getTimeNowFunc func() time.Time

	nvmlInstance       nvidianvml.Instance
	getTemperatureFunc func(uuid string, dev device.Device) (Temperature, error)

	lastMu          sync.RWMutex
	lastCheckResult *checkResult
}

// New creates a NVIDIA temperature component.
func New(gpudInstance *components.GPUdInstance) (components.Component, error) {
	if gpudInstance == nil {
		return nil, errors.New("gpud instance is nil")
	}
	cctx, ccancel := context.WithCancel(gpudInstance.RootCtx)
	c := &component{
		ctx:    cctx,
		cancel: ccancel,
		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},
		nvmlInstance:       gpudInstance.NVMLInstance,
		getTemperatureFunc: GetTemperature,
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
	log.Logger.Infow("checking nvidia gpu temperature")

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

	marginThreshold := GetDefaultThresholds()
	caps := inst.Capabilities()
	blackwell := !caps.Rubin && (caps.ExternalFabricCandidate || inst.Architecture() == "blackwell")

	gpuTempThresholdExceeded := make([]string, 0)
	hbmTempThresholdExceeded := make([]string, 0)
	marginThresholdExceeded := make([]string, 0)

	devs := inst.Devices()
	if len(devs) == 0 {
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
	}
	var withoutThresholds []string
	for _, uuid := range slices.Sorted(maps.Keys(devs)) {
		dev := devs[uuid]
		temp, err := c.getTemperatureFunc(uuid, dev)
		if err != nil {
			clearTemperatureGauges(uuid)
			cr.err = errors.Join(cr.err, fmt.Errorf("%s: %w", uuid, err))
			cr.affectedGPUUUIDs = append(cr.affectedGPUUUIDs, uuid)
			cr.reason = "error getting temperature"
			log.Logger.Warnw(cr.reason, "uuid", uuid, "error", err)
			continue
		}

		// Blackwell's signed margin is meaningful at and below zero, even
		// when the independent absolute slowdown threshold is unavailable.
		// Retain the existing nonpositive-reading workaround on older GPUs.
		checkMargin := temp.MarginTemperatureSupported && marginThreshold.CelsiusSlowdownMargin > 0 &&
			(blackwell || (temp.ThresholdCelsiusSlowdown > 0 && temp.ThresholdCelsiusSlowdownMargin > 0))
		checkCore := temp.ThresholdCelsiusGPUMax > 0 && temp.GPUCoreReadError == ""
		checkHBM := temp.ThresholdCelsiusMemMax > 0 && temp.HBMTemperatureSupported
		if temp.GPUCoreReadError != "" || temp.HBMReadError != "" || len(temp.ThresholdReadErrors) > 0 || (temp.ThresholdCelsiusMemMax > 0 && !checkHBM) || (blackwell && marginThreshold.CelsiusSlowdownMargin > 0 && !checkMargin) {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedPartial)
			cr.affectedGPUUUIDs = append(cr.affectedGPUUUIDs, uuid)
		} else if !checkMargin && !checkCore && !checkHBM {
			withoutThresholds = append(withoutThresholds, uuid)
		}
		if checkMargin {
			// margin left less than the threshold, indicating the GPU is approaching the slowdown threshold
			// e.g.,
			// 5°C margin left means the GPU is approaching the slowdown threshold at 82°C
			// when the slowdown threshold is 87°C
			if temp.ThresholdCelsiusSlowdownMargin <= marginThreshold.CelsiusSlowdownMargin {
				// e.g.,
				// 5°C margin left, when we set the threshold to 10°C
				// so that we can alert in advance before it's too late,
				// before the slowdown already happened
				cr.affectedGPUUUIDs = append(cr.affectedGPUUUIDs, uuid)
				marginThresholdExceeded = append(marginThresholdExceeded,
					fmt.Sprintf("%s has only %d °C margin left to slowdown (threshold %d °C)",
						uuid,
						temp.ThresholdCelsiusSlowdownMargin,
						marginThreshold.CelsiusSlowdownMargin,
					),
				)
			}
		}

		if checkCore && temp.CurrentCelsiusGPUCore > temp.ThresholdCelsiusGPUMax {
			cr.affectedGPUUUIDs = append(cr.affectedGPUUUIDs, uuid)
			gpuTempThresholdExceeded = append(gpuTempThresholdExceeded,
				fmt.Sprintf("%s current temperature is %d °C exceeding the threshold %d °C",
					uuid,
					temp.CurrentCelsiusGPUCore,
					temp.ThresholdCelsiusGPUMax,
				),
			)
		}

		// same logic as DCGM "VerifyHBMTemperature" that alerts "DCGM_FR_TEMP_VIOLATION",
		// use "DCGM_FI_DEV_MEM_MAX_OP_TEMP" to get the max HBM temperature threshold "NVML_TEMPERATURE_THRESHOLD_MEM_MAX"
		if checkHBM && temp.CurrentCelsiusHBM > temp.ThresholdCelsiusMemMax {
			cr.affectedGPUUUIDs = append(cr.affectedGPUUUIDs, uuid)
			hbmTempThresholdExceeded = append(hbmTempThresholdExceeded,
				fmt.Sprintf("%s HBM temperature is %d °C exceeding the threshold %d °C",
					uuid,
					temp.CurrentCelsiusHBM,
					temp.ThresholdCelsiusMemMax,
				),
			)
		}

		cr.Temperatures = append(cr.Temperatures, temp)

		setTemperatureGauge(metricCurrentCelsius, uuid, float64(temp.CurrentCelsiusGPUCore), temp.GPUCoreReadError == "")
		setTemperatureGauge(metricCurrentHBMCelsius, uuid, float64(temp.CurrentCelsiusHBM), temp.HBMTemperatureSupported)
		setTemperatureGauge(metricThresholdSlowdownCelsius, uuid, float64(temp.ThresholdCelsiusSlowdown), temp.ThresholdCelsiusSlowdown > 0)
		setTemperatureGauge(metricThresholdMemMaxCelsius, uuid, float64(temp.ThresholdCelsiusMemMax), temp.ThresholdCelsiusMemMax > 0)
		setTemperatureGauge(metricMarginCelsius, uuid, float64(temp.ThresholdCelsiusSlowdownMargin), temp.MarginTemperatureSupported)

		slowdownPct, err := temp.GetUsedPercentSlowdown()
		if err != nil {
			metricSlowdownUsedPercent.DeleteLabelValues(uuid)
			cr.err = errors.Join(cr.err, fmt.Errorf("%s: %w", uuid, err))
			cr.affectedGPUUUIDs = append(cr.affectedGPUUUIDs, uuid)
			cr.reason = "error getting used percent for slowdown"
			log.Logger.Warnw(cr.reason, "uuid", uuid, "error", err)
		} else {
			setTemperatureGauge(metricSlowdownUsedPercent, uuid, slowdownPct, temp.GPUCoreReadError == "" && temp.ThresholdCelsiusSlowdown > 0)
		}
		if checkHBM {
			metricMemMaxUsedPercent.WithLabelValues(uuid).Set(float64(temp.CurrentCelsiusHBM) / float64(temp.ThresholdCelsiusMemMax) * 100)
		} else {
			metricMemMaxUsedPercent.DeleteLabelValues(uuid)
		}
	}

	if len(withoutThresholds) > 0 {
		cr.affectedGPUUUIDs = append(cr.affectedGPUUUIDs, withoutThresholds...)
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedPartial)
		if len(withoutThresholds) == len(devs) {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedExpectedValues)
		}
	}

	var anomalies []string
	if len(marginThresholdExceeded) > 0 {
		anomalies = append(anomalies, "margin threshold exceeded: "+strings.Join(marginThresholdExceeded, ", "))
	}
	if len(gpuTempThresholdExceeded) > 0 {
		anomalies = append(anomalies, "GPU temperature anomalies detected: "+strings.Join(gpuTempThresholdExceeded, ", "))
	}
	if len(hbmTempThresholdExceeded) > 0 {
		anomalies = append(anomalies, "HBM temperature anomalies detected: "+strings.Join(hbmTempThresholdExceeded, ", "))
	}

	switch {
	case cr.err != nil:
		cr.health = apiv1.HealthStateTypeUnhealthy
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedPartial)
		if len(cr.Temperatures) == 0 {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
		}
		for _, fault := range []error{nvmlerrors.ErrGPULost, nvmlerrors.ErrGPURequiresReset} {
			if errors.Is(cr.err, fault) {
				cr.reason = fault.Error()
				cr.suggestedActions = &apiv1.SuggestedActions{
					Description:   cr.reason,
					RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem},
				}
				break
			}
		}
		if len(anomalies) > 0 {
			cr.reason += "; " + strings.Join(anomalies, "; ")
		}
	case len(anomalies) > 0:
		cr.health = apiv1.HealthStateTypeDegraded
		cr.reason = strings.Join(anomalies, "; ")
	case !*cr.Evaluated:
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = fmt.Sprintf("temperature evaluation incomplete for %d visible GPU(s)", len(devs))
	default:
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = fmt.Sprintf("all %d GPU(s) were checked, no temperature issue found", len(devs))
	}

	return cr
}

var _ components.CheckResult = &checkResult{}

type checkResult struct {
	affectedGPUUUIDs []string
	apiv1.Evaluation

	Temperatures []Temperature `json:"temperatures,omitempty"`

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
	if len(cr.Temperatures) == 0 {
		return "no data"
	}

	buf := bytes.NewBuffer(nil)
	table := tablewriter.NewWriter(buf)
	table.SetHeader([]string{"GPU UUID", "GPU Bus ID", "GPU temp", "HBM temp", "HBM temp threshold", "HBM used %", "Margin to slowdown"})
	for _, temp := range cr.Temperatures {
		coreTemp := "n/a"
		if temp.GPUCoreReadError == "" {
			coreTemp = fmt.Sprintf("%d °C", temp.CurrentCelsiusGPUCore)
		}
		hbmLimit, hbmPercent := "n/a", "n/a"
		if temp.ThresholdCelsiusMemMax > 0 {
			hbmLimit = fmt.Sprintf("%d °C", temp.ThresholdCelsiusMemMax)
			if temp.HBMTemperatureSupported {
				hbmPercent = fmt.Sprintf("%s %%", temp.UsedPercentMemMax)
			}
		}
		hbmTemp := "n/a"
		if temp.HBMTemperatureSupported {
			hbmTemp = fmt.Sprintf("%d °C", temp.CurrentCelsiusHBM)
		}
		marginTemp := "n/a"
		if temp.MarginTemperatureSupported {
			marginTemp = fmt.Sprintf("%d °C", temp.ThresholdCelsiusSlowdownMargin)
		}
		table.Append([]string{
			temp.UUID,
			temp.BusID,
			coreTemp,
			hbmTemp,
			hbmLimit,
			hbmPercent,
			marginTemp,
		})
	}
	table.Render()

	return buf.String()
}

func (cr *checkResult) Summary() string {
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

	if len(cr.Temperatures) > 0 {
		b, _ := json.Marshal(cr)
		state.ExtraInfo = map[string]string{"data": string(b)}
	}
	state.SetAffectedGPUs(cr.affectedGPUUUIDs...)
	return apiv1.HealthStates{state}
}
