// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package machineinfo

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/bytedance/mockey"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	nvidiamemory "github.com/leptonai/gpud/components/accelerator/nvidia/memory"
	pkghost "github.com/leptonai/gpud/pkg/host"
	"github.com/leptonai/gpud/pkg/netutil"
	nvidiadevice "github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

// fabricMachineInfoDevice overrides the fabric state of the coverage device.
type fabricMachineInfoDevice struct {
	*machineInfoCoverageDevice
	fabricState  nvidiadevice.FabricState
	fabricErr    error
	platformInfo nvml.PlatformInfo
	platformRet  nvml.Return
}

func (d *fabricMachineInfoDevice) GetFabricState() (nvidiadevice.FabricState, error) {
	return d.fabricState, d.fabricErr
}

func (d *fabricMachineInfoDevice) GetPlatformInfo() (nvml.PlatformInfo, nvml.Return) {
	return d.platformInfo, d.platformRet
}

func newFabricMachineInfoDevice(fabricState nvidiadevice.FabricState, fabricErr error) *fabricMachineInfoDevice {
	return &fabricMachineInfoDevice{
		machineInfoCoverageDevice: newMachineInfoCoverageDevice(),
		fabricState:               fabricState,
		fabricErr:                 fabricErr,
		platformRet:               nvml.ERROR_NOT_SUPPORTED,
	}
}

func completedFabricState(clusterUUID string, cliqueID uint32) nvidiadevice.FabricState {
	return nvidiadevice.FabricState{
		CliqueID:    cliqueID,
		ClusterUUID: clusterUUID,
		State:       nvml.GPU_FABRIC_STATE_COMPLETED,
		Status:      nvml.SUCCESS,
	}
}

func newFabricMachineInfoInstance(states ...nvidiadevice.FabricState) *mockNvmlInstanceForMockey {
	devices := make(map[string]nvidiadevice.Device, len(states))
	for i, state := range states {
		dev := newFabricMachineInfoDevice(state, nil)
		dev.uuid = fmt.Sprintf("GPU-test-uuid-%d", i)
		devices[dev.uuid] = dev
	}
	return &mockNvmlInstanceForMockey{devices: devices}
}

func TestGetGPUFabricIdentifiers(t *testing.T) {
	t.Run("returns identifiers when all devices agree", func(t *testing.T) {
		nvmlInstance := newFabricMachineInfoInstance(
			completedFabricState("cluster-uuid-123", 32766),
			completedFabricState("cluster-uuid-123", 32766),
			completedFabricState("cluster-uuid-123", 32766),
			completedFabricState("cluster-uuid-123", 32766),
		)

		clusterUUID, cliqueID, _ := getGPUFabricIdentifiers(nvmlInstance)
		assert.Equal(t, "cluster-uuid-123", clusterUUID)
		assert.Equal(t, ptr.To(uint32(32766)), cliqueID)
	})

	t.Run("omits identifiers unless all devices agree on a completed registration", func(t *testing.T) {
		tests := []struct {
			name   string
			states []nvidiadevice.FabricState
		}{
			{
				// While a rack's NVLink partition is down, each GPU reports a clique of its own.
				name: "different clique ids",
				states: []nvidiadevice.FabricState{
					completedFabricState("cluster-uuid-123", 101),
					completedFabricState("cluster-uuid-123", 102),
					completedFabricState("cluster-uuid-123", 103),
					completedFabricState("cluster-uuid-123", 104),
				},
			},
			{
				name: "different cluster uuids",
				states: []nvidiadevice.FabricState{
					completedFabricState("cluster-uuid-123", 32766),
					completedFabricState("cluster-uuid-456", 32766),
				},
			},
			{
				name: "registration in progress on one device",
				states: []nvidiadevice.FabricState{
					completedFabricState("cluster-uuid-123", 32766),
					{CliqueID: 32766, ClusterUUID: "cluster-uuid-123", State: nvml.GPU_FABRIC_STATE_IN_PROGRESS, Status: nvml.SUCCESS},
				},
			},
			{
				name: "registration failed on one device",
				states: []nvidiadevice.FabricState{
					completedFabricState("cluster-uuid-123", 32766),
					{CliqueID: 32766, ClusterUUID: "cluster-uuid-123", State: nvml.GPU_FABRIC_STATE_COMPLETED, Status: nvml.ERROR_UNKNOWN},
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				nvmlInstance := newFabricMachineInfoInstance(tt.states...)

				// Devices are iterated in random map order; no order may produce a value.
				for i := 0; i < 20; i++ {
					clusterUUID, cliqueID, _ := getGPUFabricIdentifiers(nvmlInstance)
					assert.Empty(t, clusterUUID)
					assert.Nil(t, cliqueID)
				}
			})
		}
	})

	t.Run("returns identifiers of a single fabric device", func(t *testing.T) {
		dev := newFabricMachineInfoDevice(nvidiadevice.FabricState{
			CliqueID:    42,
			ClusterUUID: "cluster-uuid-123",
			State:       nvml.GPU_FABRIC_STATE_COMPLETED,
			Status:      nvml.SUCCESS,
		}, nil)
		nvmlInstance := &mockNvmlInstanceForMockey{
			devices: map[string]nvidiadevice.Device{dev.uuid: dev},
		}

		clusterUUID, cliqueID, _ := getGPUFabricIdentifiers(nvmlInstance)
		assert.Equal(t, "cluster-uuid-123", clusterUUID)
		assert.Equal(t, ptr.To(uint32(42)), cliqueID)
	})

	t.Run("omits identifiers if any device cannot be queried", func(t *testing.T) {
		devErr := newFabricMachineInfoDevice(nvidiadevice.FabricState{}, errors.New("fabric state telemetry not supported"))
		devOK := newFabricMachineInfoDevice(nvidiadevice.FabricState{
			CliqueID:    7,
			ClusterUUID: "cluster-uuid-456",
			State:       nvml.GPU_FABRIC_STATE_COMPLETED,
			Status:      nvml.SUCCESS,
		}, nil)
		devOK.uuid = "GPU-test-uuid-2"
		nvmlInstance := &mockNvmlInstanceForMockey{
			devices: map[string]nvidiadevice.Device{
				devErr.uuid: devErr,
				devOK.uuid:  devOK,
			},
		}

		clusterUUID, cliqueID, _ := getGPUFabricIdentifiers(nvmlInstance)
		assert.Empty(t, clusterUUID)
		assert.Nil(t, cliqueID)
	})

	t.Run("returns empty values when no device supports fabric state", func(t *testing.T) {
		dev := newFabricMachineInfoDevice(nvidiadevice.FabricState{}, errors.New("fabric state telemetry not supported"))
		nvmlInstance := &mockNvmlInstanceForMockey{
			devices: map[string]nvidiadevice.Device{dev.uuid: dev},
		}

		clusterUUID, cliqueID, _ := getGPUFabricIdentifiers(nvmlInstance)
		assert.Empty(t, clusterUUID)
		assert.Nil(t, cliqueID)
	})

	t.Run("omits clique id when the fabric state has no cluster uuid", func(t *testing.T) {
		// A non-fabric GPU can report SUCCESS with a zeroed fabric state instead
		// of an error; the empty cluster UUID marks the node as non-fabric and the
		// clique id must stay unreported (LEP-6676).
		dev := newFabricMachineInfoDevice(nvidiadevice.FabricState{
			CliqueID: 0,
			Status:   nvml.SUCCESS,
		}, nil)
		nvmlInstance := &mockNvmlInstanceForMockey{
			devices: map[string]nvidiadevice.Device{dev.uuid: dev},
		}

		clusterUUID, cliqueID, _ := getGPUFabricIdentifiers(nvmlInstance)
		assert.Empty(t, clusterUUID)
		assert.Nil(t, cliqueID)
	})

	t.Run("keeps an explicit clique zero on a fabric node", func(t *testing.T) {
		dev := newFabricMachineInfoDevice(nvidiadevice.FabricState{
			CliqueID:    0,
			ClusterUUID: "cluster-uuid-789",
			State:       nvml.GPU_FABRIC_STATE_COMPLETED,
			Status:      nvml.SUCCESS,
		}, nil)
		nvmlInstance := &mockNvmlInstanceForMockey{
			devices: map[string]nvidiadevice.Device{dev.uuid: dev},
		}

		clusterUUID, cliqueID, _ := getGPUFabricIdentifiers(nvmlInstance)
		assert.Equal(t, "cluster-uuid-789", clusterUUID)
		assert.Equal(t, ptr.To(uint32(0)), cliqueID)
	})

	t.Run("returns empty values without devices", func(t *testing.T) {
		nvmlInstance := &mockNvmlInstanceForMockey{
			devices: map[string]nvidiadevice.Device{},
		}

		clusterUUID, cliqueID, _ := getGPUFabricIdentifiers(nvmlInstance)
		assert.Empty(t, clusterUUID)
		assert.Nil(t, cliqueID)
	})
}

// TestGetMachineInfo_GPUFabricIdentifiers tests that GetMachineInfo surfaces
// the GPU fabric identifiers and chassis serial number.
func TestGetMachineInfo_GPUFabricIdentifiers(t *testing.T) {
	mockey.PatchConvey("GetMachineInfo surfaces fabric identifiers and chassis serial", t, func() {
		mockey.Mock(pkghost.KernelVersion).To(func() string { return "5.15.0-generic" }).Build()
		mockey.Mock(pkghost.OSName).To(func() string { return "Ubuntu 22.04.2 LTS" }).Build()
		mockey.Mock(cpu.CountsWithContext).To(func(ctx context.Context, logical bool) (int, error) { return 16, nil }).Build()
		mockey.Mock(mem.VirtualMemoryWithContext).To(func(ctx context.Context) (*mem.VirtualMemoryStat, error) {
			return &mem.VirtualMemoryStat{Total: 64 * 1024 * 1024 * 1024}, nil
		}).Build()
		mockey.Mock(netutil.GetPrivateIPs).To(func(opts ...netutil.OpOption) (netutil.InterfaceAddrs, error) {
			return netutil.InterfaceAddrs{}, nil
		}).Build()
		mockey.Mock(nvidiamemory.GetMemory).To(
			func(uuid string, dev nvidiadevice.Device, productName string, getVirtualMemoryFunc nvidiamemory.GetVirtualMemoryFunc) (nvidiamemory.Memory, error) {
				return nvidiamemory.Memory{TotalBytes: 186 * 1024 * 1024 * 1024}, nil
			},
		).Build()
		dev := newFabricMachineInfoDevice(nvidiadevice.FabricState{
			CliqueID:    42,
			ClusterUUID: "cluster-uuid-123",
			State:       nvml.GPU_FABRIC_STATE_COMPLETED,
			Status:      nvml.SUCCESS,
		}, nil)
		copy(dev.platformInfo.ChassisSerialNumber[:], "3136434J5234567")
		dev.platformRet = nvml.SUCCESS
		nvmlInstance := &mockNvmlInstanceForMockey{
			driverMajor:  570,
			productName:  "NVIDIA GB200",
			brand:        "NVIDIA",
			architecture: "blackwell",
			devices:      map[string]nvidiadevice.Device{dev.uuid: dev},
			nvmlExists:   true,
		}

		info, err := GetMachineInfo(nvmlInstance)
		require.NoError(t, err)
		require.NotNil(t, info)
		require.NotNil(t, info.GPUInfo)
		assert.Equal(t, "cluster-uuid-123", info.GPUInfo.ClusterUUID)
		assert.Equal(t, ptr.To(uint32(42)), info.GPUInfo.CliqueID)
		assert.Equal(t, "3136434J5234567", info.GPUInfo.ChassisSerial)
	})

	mockey.PatchConvey("GetMachineInfo tolerates NVML platform info failure", t, func() {
		mockey.Mock(pkghost.KernelVersion).To(func() string { return "5.15.0-generic" }).Build()
		mockey.Mock(pkghost.OSName).To(func() string { return "Ubuntu 22.04.2 LTS" }).Build()
		mockey.Mock(cpu.CountsWithContext).To(func(ctx context.Context, logical bool) (int, error) { return 16, nil }).Build()
		mockey.Mock(mem.VirtualMemoryWithContext).To(func(ctx context.Context) (*mem.VirtualMemoryStat, error) {
			return &mem.VirtualMemoryStat{Total: 64 * 1024 * 1024 * 1024}, nil
		}).Build()
		mockey.Mock(netutil.GetPrivateIPs).To(func(opts ...netutil.OpOption) (netutil.InterfaceAddrs, error) {
			return netutil.InterfaceAddrs{}, nil
		}).Build()
		mockey.Mock(nvidiamemory.GetMemory).To(
			func(uuid string, dev nvidiadevice.Device, productName string, getVirtualMemoryFunc nvidiamemory.GetVirtualMemoryFunc) (nvidiamemory.Memory, error) {
				return nvidiamemory.Memory{TotalBytes: 186 * 1024 * 1024 * 1024}, nil
			},
		).Build()
		dev := newFabricMachineInfoDevice(nvidiadevice.FabricState{}, errors.New("fabric state telemetry not supported"))
		nvmlInstance := &mockNvmlInstanceForMockey{
			driverMajor:  570,
			productName:  "NVIDIA H100 80GB HBM3",
			brand:        "Tesla",
			architecture: "hopper",
			devices:      map[string]nvidiadevice.Device{dev.uuid: dev},
			nvmlExists:   true,
		}

		info, err := GetMachineInfo(nvmlInstance)
		require.NoError(t, err)
		require.NotNil(t, info)
		require.NotNil(t, info.GPUInfo)
		assert.Empty(t, info.GPUInfo.ClusterUUID)
		assert.Nil(t, info.GPUInfo.CliqueID)
		assert.Empty(t, info.GPUInfo.ChassisSerial)
	})
}

func (d *fabricMachineInfoDevice) GetModuleId() (int, nvml.Return) {
	return 0, nvml.ERROR_NOT_SUPPORTED
}
