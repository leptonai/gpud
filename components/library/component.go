// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package library provides a component that returns healthy if and only if all the specified libraries exist.
package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/file"
	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/nvidia/driverroot"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	nvidiapci "github.com/leptonai/gpud/pkg/nvidia/pci"
)

// Name is the name of the library component.
const Name = "library"

var (
	defaultNVIDIALibraries = map[string][]string{
		// core library for NVML
		// typically symlinked to "libnvidia-ml.so.1" or "libnvidia-ml.so.535.183.06" (or other driver versions)
		// some latest drivers do not have this symlink, only "libnvidia-ml.so.1"
		"libnvidia-ml.so": {
			// core library for NVML
			// typically symlinked to "libnvidia-ml.so.565.57.01" (or other driver versions)
			// some latest drivers do not have this "libnvidia-ml.so" symlink, only "libnvidia-ml.so.1"
			"libnvidia-ml.so.1",
		},

		// core library for CUDA support
		// typically symlinked to "libcuda.so.1" or "libcuda.so.535.183.06"
		"libcuda.so": {
			"libcuda.so.1",
		},
	}

	defaultNVIDIALibrariesSearchDirs = []string{
		// ref. https://github.com/NVIDIA/nvidia-container-toolkit/blob/main/internal/lookup/library.go#L33-L62
		"/",

		"/usr/lib64",
		"/usr/lib/x86_64-linux-gnu",
		"/usr/lib/aarch64-linux-gnu",
		"/usr/lib/x86_64-linux-gnu/nvidia/current",
		"/usr/lib/aarch64-linux-gnu/nvidia/current",

		"/lib64",
		"/lib/x86_64-linux-gnu",
		"/lib/aarch64-linux-gnu",
		"/lib/x86_64-linux-gnu/nvidia/current",
		"/lib/aarch64-linux-gnu/nvidia/current",

		// e.g.,
		// /cm/local/apps/cuda/libs/current/lib64/libnvidia-ml.so.1
		// /cm/local/apps/cuda/libs/current/lib64/libcuda.so.1
		"/cm/local/apps/cuda/libs/current/lib64/",

		// Note(Yangqing): the following path is added to support the case of Jetson Orin where
		// the libraries are installed in /usr/lib/aarch64-linux-gnu/nvidia without the "current" symlink.
		"/usr/lib/aarch64-linux-gnu/nvidia",

		// Note(Yangqing): similar to the "/usr/lib/aarch64-linux-gnu/nvidia" above.
		"/lib/aarch64-linux-gnu/nvidia",
	}
)

var _ components.Component = &component{}

type component struct {
	ctx    context.Context
	cancel context.CancelFunc

	nvmlInstance nvidianvml.Instance

	libraries   map[string][]string
	searchOpts  []file.OpOption
	findLibrary func(string, ...file.OpOption) (string, error)

	// hasNVIDIAGPUFunc reports whether the node has NVIDIA GPU hardware,
	// used to distinguish a real NVML/library problem on a GPU node from a
	// legitimate CPU-only node. Injectable for tests.
	hasNVIDIAGPUFunc func() (bool, error)

	lastMu          sync.RWMutex
	lastCheckResult *checkResult
}

// New creates a library component.
func New(gpudInstance *components.GPUdInstance) (components.Component, error) {
	cctx, ccancel := context.WithCancel(context.Background())
	c := &component{
		ctx:          cctx,
		cancel:       ccancel,
		nvmlInstance: gpudInstance.NVMLInstance,
		findLibrary:  file.FindLibrary,
		hasNVIDIAGPUFunc: func() (bool, error) {
			return nvidiapci.HasNVIDIAGPU(nvidiapci.DefaultSysfsPCIDevicesDir)
		},
	}

	searchDirs := make(map[string]any)
	if c.nvmlInstance != nil && c.nvmlInstance.NVMLExists() {
		c.libraries = defaultNVIDIALibraries
		for _, dir := range defaultNVIDIALibrariesSearchDirs {
			searchDirs[dir] = struct{}{}
		}
		// Also probe the well-known driver roots that the gpud DaemonSet mounts
		// by default (helm values gpud.mountHostRoot and gpud.mountNVIDIADriverRoot).
		// Without these, containerized gpud cannot see libnvidia-ml/libcuda installed
		// by the GPU Operator (/run/nvidia/driver/usr/lib/...) or pre-installed on the
		// host (/host/usr/lib/...), producing false "library does not exist" unhealthy
		// reports even though gpud's own NVML loader already loads them from those
		// trees (LEP-6440, observed on GPU Operator-managed clusters with GPU Operator 26.3.2:
		// nodes reported 'library "libcuda.so" does not exist;
		// library "libnvidia-ml.so" does not exist' while
		// /run/nvidia/driver/usr/lib/x86_64-linux-gnu/libcuda.so and
		// libnvidia-ml.so were present inside the same pod).
		for _, dir := range driverroot.LibraryDirs(driverroot.Existing()...) {
			searchDirs[dir] = struct{}{}
		}
	}

	searchOpts := []file.OpOption{}
	for dir := range searchDirs {
		searchOpts = append(searchOpts, file.WithSearchDirs(dir))
	}
	c.searchOpts = searchOpts

	return c, nil
}

func (c *component) Name() string { return Name }

func (c *component) Tags() []string {
	return []string{
		Name,
	}
}

func (c *component) IsSupported() bool {
	return true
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
	log.Logger.Infow("checking libraries")

	cr := &checkResult{
		ts: time.Now().UTC(),
	}
	defer func() {
		c.lastMu.Lock()
		c.lastCheckResult = cr
		c.lastMu.Unlock()
	}()

	// When NVML is absent, no libraries are configured for checking. On a
	// CPU-only node that is correct ("nothing to check"), but on a node with
	// NVIDIA GPU hardware it means gpud cannot monitor its GPUs at all --
	// report it instead of vacuously passing with "all libraries exist".
	// (LEP-6440: this silent gap is how an empty gpuInfo on GPU Operator clusters
	// can go unnoticed; the control plane records empty GPU fields with no
	// unhealthy signal from gpud. CPU-only nodes report Healthy "all libraries exist"
	// vacuously when the libraries map is nil.)
	if len(c.libraries) == 0 {
		hasGPU := false
		if c.hasNVIDIAGPUFunc != nil {
			var err error
			hasGPU, err = c.hasNVIDIAGPUFunc()
			if err != nil {
				log.Logger.Warnw("failed to detect NVIDIA GPU devices for library check", "error", err)
				hasGPU = false
			}
		}
		if hasGPU {
			cr.health = apiv1.HealthStateTypeUnhealthy
			cr.reason = "NVIDIA GPU detected but the NVIDIA NVML library is not loaded; cannot verify NVIDIA libraries"
			return cr
		}
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVML not loaded; no NVIDIA libraries to check"
		return cr
	}

	driverRootOpts := []file.OpOption{}
	for _, dir := range driverroot.LibraryDirs(driverroot.Existing()...) {
		driverRootOpts = append(driverRootOpts, file.WithSearchDirs(dir))
	}

	notFounds := []string{}
	for lib, alternatives := range c.libraries {
		opts := []file.OpOption{}
		opts = append(opts, c.searchOpts...)
		opts = append(opts, driverRootOpts...)
		for _, alt := range alternatives {
			opts = append(opts, file.WithAlternativeLibraryName(alt))
		}
		resolved, err := c.findLibrary(lib, opts...)
		if resolved == "" && errors.Is(err, file.ErrLibraryNotFound) {
			notFounds = append(notFounds, fmt.Sprintf("library %q does not exist", lib))
			continue
		}
		if err != nil {
			cr.health = apiv1.HealthStateTypeUnhealthy
			cr.err = err
			return cr
		}

		cr.ResolvedLibraries = append(cr.ResolvedLibraries, resolved)
		log.Logger.Debugw("found library", "library", lib, "resolved", resolved)
	}
	sort.Strings(cr.ResolvedLibraries)
	sort.Strings(notFounds)

	if len(notFounds) > 0 {
		cr.health = apiv1.HealthStateTypeUnhealthy
		cr.reason = strings.Join(notFounds, "; ")
		return cr
	}

	cr.health = apiv1.HealthStateTypeHealthy
	cr.reason = "all libraries exist"
	return cr
}

var _ components.CheckResult = &checkResult{}

type checkResult struct {
	ResolvedLibraries []string `json:"resolved_libraries"`

	// timestamp of the last check
	ts time.Time
	// error from the last check
	err error

	// tracks the healthy evaluation result of the last check
	health apiv1.HealthStateType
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

	b, err := yaml.Marshal(cr)
	if err != nil {
		return fmt.Sprintf("error marshaling data: %v", err)
	}
	return string(b)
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

	if len(cr.ResolvedLibraries) > 0 {
		b, _ := json.Marshal(cr)
		state.ExtraInfo = map[string]string{"data": string(b)}
	}
	return apiv1.HealthStates{state}
}
