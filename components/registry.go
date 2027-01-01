// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package components defines the component interfaces and registry used by gpud.
package components

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	infinibandtypes "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	"github.com/leptonai/gpud/components/kmsg"
	nvidiacommon "github.com/leptonai/gpud/pkg/config/common"
	"github.com/leptonai/gpud/pkg/eventstore"
	pkghost "github.com/leptonai/gpud/pkg/host"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvsentinel"
)

var (
	// ErrAlreadyRegistered is the error returned when a component is already registered.
	ErrAlreadyRegistered = errors.New("component already registered")
)

// GPUdInstance is the instance of the GPUd dependencies.
type GPUdInstance struct {
	RootCtx context.Context

	// ExperimentalHealthValidation selects the opt-in collection library.
	ExperimentalHealthValidation bool

	kernelOnce sync.Once
	kernel     *kmsg.Stream

	// MachineID is either the machine ID assigned from the control plane
	// or the unique UUID of the machine.
	// For example, it is used to identify itself for the NFS checker.
	MachineID string

	KernelModulesToCheck []string

	// One-shot scans use their own NIC inventory. Daemon instances follow live configuration.
	InfinibandExpectedPortStates *infinibandtypes.ExpectedPortStates

	NVMLInstance         nvidianvml.Instance
	NVIDIAToolOverwrites nvidiacommon.ToolOverwrites

	DBRW *sql.DB
	DBRO *sql.DB

	EventStore       eventstore.Store
	RebootEventStore pkghost.RebootEventStore

	MountPoints  []string
	MountTargets []string

	// FindmntCommands overrides how the disk component invokes "findmnt".
	// Empty (the default) preserves the legacy behavior of locating "findmnt" on
	// PATH and running it in the current namespace. When set (e.g.
	// "nsenter --target 1 --mount -- findmnt"), the command runs in the host
	// mount namespace so it reports the host's mounts instead of the container's.
	FindmntCommands string

	// LsblkCommands overrides how the disk component invokes "lsblk".
	// Empty (the default) preserves the legacy behavior. When set (e.g.
	// "nsenter --target 1 --mount -- lsblk"), the command runs in the host mount
	// namespace.
	LsblkCommands string

	// BlockdevUsageCommands overrides how the disk component collects partition
	// usage. Empty (the default) preserves the legacy behavior of enumerating
	// mounts via gopsutil and measuring usage via the statfs syscall. When set
	// (e.g. "nsenter --target 1 --mount -- df"), partitions and usage are read
	// from that command's output in the host mount namespace.
	BlockdevUsageCommands string

	// NFSHostRoot prefixes NFS checker file operations. Empty preserves direct
	// host paths for systemd installations. Containerized gpud can use
	// /proc/1/root to operate on the node's configured NFS paths.
	NFSHostRoot string

	// ContainerdServiceActiveCommands overrides how the containerd component
	// checks whether the containerd service is active. Empty (the default)
	// preserves the legacy in-namespace systemd.IsActive behavior. When set (e.g.
	// "nsenter --target 1 --mount -- systemctl is-active containerd"), the command
	// runs against the host's service manager; exit code 0 means active.
	ContainerdServiceActiveCommands string

	// ContainerdDanglingPodGracePeriod is zero for immediate detection.
	ContainerdDanglingPodGracePeriod time.Duration

	Containerd nvidiacommon.ContainerdConfig

	FailureInjector *FailureInjector

	// NVSentinel is the optional NVSentinel event source. When nil the
	// integration is off. Components check it in their constructors.
	NVSentinel nvsentinel.Source

	// NVSentinelEventDedupWindow controls how long a received NVSentinel
	// event suppresses the component's own detection of the same data point.
	// Zero causes the component to fall back to the default.
	NVSentinelEventDedupWindow time.Duration
}

// FailureInjector configures test-only failure injection for selected components.
type FailureInjector struct {
	GPUUUIDsWithRowRemappingPending               []string
	GPUUUIDsWithRowRemappingFailed                []string
	GPUUUIDsWithHWSlowdown                        []string
	GPUUUIDsWithHWSlowdownThermal                 []string
	GPUUUIDsWithHWSlowdownPowerBrake              []string
	GPUUUIDsWithGPULost                           []string
	GPUUUIDsWithGPURequiresReset                  []string
	GPUUUIDsWithFabricStateHealthSummaryUnhealthy []string

	// GPUProductNameOverride overrides the detected GPU product name.
	// Useful for testing fabric state injection on systems where the actual GPU
	// (e.g., H100-PCIe) doesn't support fabric state monitoring.
	// Set to "H100-SXM" or "H200-SXM" to simulate a fabric-capable system.
	GPUProductNameOverride string

	// NVMLDeviceGetDevicesError when true simulates Device().GetDevices() failure.
	// This is useful for testing the "Unable to determine the device handle for GPU: Unknown Error"
	// scenario that occurs when NVML library loads but device enumeration fails (e.g., Xid 79).
	// ref. https://github.com/leptonai/gpud/pull/1180
	NVMLDeviceGetDevicesError bool

	// ContainerdSocketMissing when true simulates containerd socket file not existing.
	// This is useful for testing the consecutive socket missing threshold logic
	// that reports healthy for the first few checks before reporting unhealthy.
	// ref. https://github.com/leptonai/gpud/pull/1195
	ContainerdSocketMissing bool
}

// InitFunc is the function that initializes a component.
type InitFunc func(*GPUdInstance) (Component, error)

// Registry is the interface for the registry of components.
type Registry interface {
	// MustRegister registers a component with the given initialization function.
	// It panics if the component is already registered.
	// It panics if the initialization function returns an error.
	MustRegister(initFunc InitFunc)

	// Register registers a component with the given initialization function.
	// It returns an error if the component is already registered.
	// It returns an error if the initialization function returns an error.
	Register(initFunc InitFunc) (Component, error)

	// All returns all registered components.
	All() []Component

	// Get returns a component by name.
	// It returns nil if the component is not registered.
	Get(name string) Component

	// Deregister deregisters a component by name, and returns the
	// underlying component if it is registered.
	// It returns nil if the component is not registered.
	// Meaning, it is safe to call it multiple times,
	// and it is also safe to call it with a non-registered name.
	Deregister(name string) Component
}

var _ Registry = &registry{}

type registry struct {
	mu           sync.RWMutex
	gpudInstance *GPUdInstance
	components   map[string]Component
}

// NewRegistry creates a new registry.
func NewRegistry(gpudInstance *GPUdInstance) Registry {
	return &registry{
		gpudInstance: gpudInstance,
		components:   make(map[string]Component),
	}
}

// MustRegister registers a component with the given name and initialization function.
// It panics if the component is already registered.
// It panics if the initialization function returns an error.
func (r *registry) MustRegister(initFunc InitFunc) {
	if _, err := r.Register(initFunc); err != nil {
		panic(err)
	}
}

// registerInit registers an initialization function for a component with the given name.
func (r *registry) Register(initFunc InitFunc) (Component, error) {
	c, err := initFunc(r.gpudInstance)
	if err != nil {
		return nil, err
	}

	if r.hasRegistered(c.Name()) {
		return nil, fmt.Errorf("component %s already registered: %w", c.Name(), ErrAlreadyRegistered)
	}

	r.mu.Lock()
	r.components[c.Name()] = c
	r.mu.Unlock()

	return c, nil
}

// hasRegistered checks if a component with the given name is already registered.
func (r *registry) hasRegistered(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	_, ok := r.components[name]
	return ok
}

// All returns all registered components.
func (r *registry) All() []Component {
	all := r.listAll()
	sort.Slice(all, func(i, j int) bool {
		return all[i].Name() < all[j].Name()
	})
	return all
}

// listAll returns all registered components.
func (r *registry) listAll() []Component {
	r.mu.RLock()
	defer r.mu.RUnlock()

	all := make([]Component, 0, len(r.components))
	for _, c := range r.components {
		all = append(all, c)
	}
	return all
}

func (r *registry) Get(name string) Component {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.components[name]
}

func (r *registry) Deregister(name string) Component {
	r.mu.Lock()
	c := r.components[name]
	if c != nil {
		delete(r.components, name)
	}
	r.mu.Unlock()

	return c
}
