// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package peermem monitors the peermem module status.
// Optional, enabled if the host has NVIDIA GPUs.
package peermem

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/log"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
)

const (
	// Name is the ID of the NVIDIA peermem component.
	Name                    = "accelerator-nvidia-peermem"
	peermemEventDedupWindow = 5 * time.Minute
)

var _ components.Component = &component{}

type component struct {
	ctx    context.Context
	cancel context.CancelFunc

	nvmlInstance nvidianvml.Instance

	eventBucket eventstore.Bucket
	kmsgSyncer  *kmsg.Syncer

	checkLsmodPeermemModuleFunc func(ctx context.Context) (*LsmodPeermemModuleOutput, error)

	lastMu          sync.RWMutex
	lastCheckResult *checkResult
}

// New creates a NVIDIA peermem component.
func New(gpudInstance *components.GPUdInstance) (components.Component, error) {
	cctx, ccancel := context.WithCancel(gpudInstance.RootCtx)
	c := &component{
		ctx:    cctx,
		cancel: ccancel,

		nvmlInstance: gpudInstance.NVMLInstance,

		checkLsmodPeermemModuleFunc: CheckLsmodPeermemModule,
	}

	if gpudInstance.EventStore != nil {
		var err error
		c.eventBucket, err = gpudInstance.EventStore.Bucket(Name)
		if err != nil {
			ccancel()
			return nil, err
		}

		if os.Geteuid() == 0 {
			c.kmsgSyncer, err = gpudInstance.NewKernelSyncer(
				cctx,
				Match,
				c.eventBucket,
				// Peermem errors can spam during transient GPU/NIC issues; coalesce within 5 minutes to reduce event noise.
				kmsg.WithEventDedupWindowFunc(func(event eventstore.Event) (time.Duration, bool) {
					return peermemEventDedupWindow, event.Name == eventPeermemInvalidContext
				}),
			)
			if err != nil {
				c.eventBucket.Close()
				ccancel()
				return nil, err
			}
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

	if c.kmsgSyncer != nil {
		c.kmsgSyncer.Close()
	}
	if c.eventBucket != nil {
		c.eventBucket.Close()
	}

	return nil
}

func (c *component) Check() components.CheckResult {
	log.Logger.Infow("checking nvidia gpu peermem")

	cr := &checkResult{
		Evaluation: apiv1.Evaluated(),
		ts:         time.Now().UTC(),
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

	cctx, ccancel := context.WithTimeout(c.ctx, 30*time.Second)
	cr.PeerMemModuleOutput, cr.err = c.checkLsmodPeermemModuleFunc(cctx)
	ccancel()
	if cr.err != nil {
		cr.health = apiv1.HealthStateTypeUnhealthy
		cr.reason = "error checking peermem"
		log.Logger.Warnw(cr.reason, "error", cr.err)
		return cr
	}

	cr.health = apiv1.HealthStateTypeHealthy
	if cr.PeerMemModuleOutput != nil && cr.PeerMemModuleOutput.IbcoreUsingPeermemModule {
		cr.reason = "ibcore successfully loaded peermem module"
	} else if cr.PeerMemModuleOutput != nil && cr.PeerMemModuleOutput.PeermemDependsOnIbUverbs {
		cr.reason = "nvidia_peermem depends on ib_uverbs"
	} else {
		cr.reason = "ibcore is not using peermem module"
	}

	return cr
}

var _ components.CheckResult = &checkResult{}

type checkResult struct {
	apiv1.Evaluation

	PeerMemModuleOutput *LsmodPeermemModuleOutput `json:"peer_mem_module_output,omitempty"`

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
	if cr.PeerMemModuleOutput == nil {
		return "no data"
	}

	if cr.PeerMemModuleOutput.PeermemDependsOnIbUverbs {
		return fmt.Sprintf("ibcore using peermem module: %t, nvidia_peermem depends on ib_uverbs: true",
			cr.PeerMemModuleOutput.IbcoreUsingPeermemModule)
	}
	return fmt.Sprintf("ibcore using peermem module: %t", cr.PeerMemModuleOutput.IbcoreUsingPeermemModule)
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

	if cr.PeerMemModuleOutput != nil {
		b, _ := json.Marshal(cr)
		state.ExtraInfo = map[string]string{"data": string(b)}
	}
	return apiv1.HealthStates{state}
}
