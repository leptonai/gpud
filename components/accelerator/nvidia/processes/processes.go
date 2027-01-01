// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package processes

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/dustin/go-humanize"
	"github.com/shirou/gopsutil/v4/process"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"

	"github.com/leptonai/gpud/pkg/log"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
)

// Processes records the compute processes that NVML reports for one GPU.
type Processes struct {
	// Represents the GPU UUID.
	UUID string `json:"uuid"`

	// BusID is the GPU bus ID from the nvml API.
	//  e.g., "0000:0f:00.0"
	BusID string `json:"bus_id"`

	// A list of running processes.
	RunningProcesses []Process `json:"running_processes"`

	// GetComputeRunningProcessesSupported is true if the device supports the getComputeRunningProcesses API.
	GetComputeRunningProcessesSupported bool `json:"get_compute_running_processes_supported"`

	// GetProcessUtilizationSupported is true if the device supports the getProcessUtilization API.
	GetProcessUtilizationSupported bool   `json:"get_process_utilization_supported"`
	UtilizationError               string `json:"utilization_error,omitempty"`
}

// Process describes a single GPU-backed process observed through NVML.
type Process struct {
	PID    uint32   `json:"pid"`
	Status []string `json:"status,omitempty"`

	// ZombieStatus is set to true if the process is defunct
	// (terminated but not reaped by its parent).
	ZombieStatus bool `json:"zombie_status,omitempty"`

	// BadEnvVarsForCUDA is a map of environment variables that are known to hurt CUDA
	// that is set for this specific process.
	// Empty if there is no bad environment variable found for this process.
	// This implements "DCGM_FR_BAD_CUDA_ENV" logic in DCGM.
	BadEnvVarsForCUDA map[string]string `json:"bad_env_vars_for_cuda,omitempty"`

	CmdArgs                     []string    `json:"cmd_args,omitempty"`
	CreateTime                  metav1.Time `json:"create_time,omitzero"`
	GPUUsedPercent              uint32      `json:"gpu_used_percent,omitempty"`
	GPUUsedMemoryBytes          uint64      `json:"gpu_used_memory_bytes,omitempty"`
	GPUUsedMemoryBytesHumanized string      `json:"gpu_used_memory_bytes_humanized,omitempty"`
}

// processInspector abstracts process querying methods used by getProcesses.
// *process.Process satisfies this interface.
type processInspector interface {
	CmdlineSlice() ([]string, error)
	CreateTime() (int64, error)
	Status() ([]string, error)
	Environ() ([]string, error)
}

// GetProcesses returns the running GPU processes observed for the given device.
func GetProcesses(uuid string, dev device.Device) (Processes, error) {
	return getProcesses(uuid, dev, func(pid int32) (processInspector, error) {
		return process.NewProcess(pid)
	})
}

func getProcesses(uuid string, dev device.Device, newProcessFunc func(pid int32) (processInspector, error)) (Processes, error) {
	procs := Processes{
		UUID:  uuid,
		BusID: dev.PCIBusID(),

		GetComputeRunningProcessesSupported: true,
		GetProcessUtilizationSupported:      true,
	}

	// ref. https://docs.nvidia.com/deploy/nvml-api/group__nvmlDeviceQueries.html#group__nvmlDeviceQueries_1g34afcba3d32066db223265aa022a6b80
	computeProcs, ret := dev.GetComputeRunningProcesses()
	if nvmlerrors.IsNotSupportError(ret) {
		procs.GetComputeRunningProcessesSupported = false
		return procs, nil
	}
	if nvmlerrors.IsGPULostError(ret) {
		return procs, nvmlerrors.ErrGPULost
	}
	if nvmlerrors.IsGPURequiresReset(ret) {
		return procs, nvmlerrors.ErrGPURequiresReset
	}
	if ret != nvml.SUCCESS { // not a "not supported" error, not a success return, thus return an error here
		return procs, fmt.Errorf("failed to get device compute processes: %v", nvml.ErrorString(ret))
	}

	if len(computeProcs) == 0 {
		return procs, nil
	}

	// NVML accepts a timestamp and returns samples for all PIDs on this GPU.
	// https://docs.nvidia.com/deploy/nvml-api/latest/api/group__nvmlDeviceQueries.html
	var latest map[uint32]nvml.ProcessUtilizationSample
	var utilizationErr error
	samples, ret := dev.GetProcessUtilization(0)
	switch {
	case ret == nvml.SUCCESS:
		latest = make(map[uint32]nvml.ProcessUtilizationSample)
		for _, sample := range samples {
			if previous, ok := latest[sample.Pid]; !ok || previous.TimeStamp < sample.TimeStamp {
				latest[sample.Pid] = sample
			}
		}
	case nvmlerrors.IsNotFoundError(ret):
		// Idle processes can have no recent utilization sample.
	case nvmlerrors.IsNotSupportError(ret):
		procs.GetProcessUtilizationSupported = false
	case nvmlerrors.IsGPULostError(ret):
		return procs, nvmlerrors.ErrGPULost
	case nvmlerrors.IsGPURequiresReset(ret):
		return procs, nvmlerrors.ErrGPURequiresReset
	default:
		utilizationErr = fmt.Errorf("failed to get process utilization: %w", ret)
	}

	for _, proc := range computeProcs {
		pid, ok := int32FromUint32(proc.Pid)
		if !ok {
			return Processes{}, fmt.Errorf("process pid %d exceeds int32 range", proc.Pid)
		}

		procObject, err := newProcessFunc(pid)
		if err != nil {
			// ref. process does not exist
			if errors.Is(err, process.ErrorProcessNotRunning) {
				log.Logger.Debugw("process not running -- skipping", "pid", proc.Pid, "error", err)
				continue
			}
			if nvmlerrors.IsNoSuchFileOrDirectoryError(err) {
				log.Logger.Debugw("process not running -- skipping", "pid", proc.Pid, "error", err)
				continue
			}
			return Processes{}, fmt.Errorf("failed to get process %d: %w", proc.Pid, err)
		}

		args, err := procObject.CmdlineSlice()
		if err != nil {
			if nvmlerrors.IsNoSuchFileOrDirectoryError(err) {
				log.Logger.Debugw("process not running -- skipping", "pid", proc.Pid, "error", err)
				continue
			}
			return Processes{}, fmt.Errorf("failed to get process %d args: %w", proc.Pid, err)
		}
		createTimeUnixMS, err := procObject.CreateTime()
		if err != nil {
			if nvmlerrors.IsNoSuchFileOrDirectoryError(err) {
				log.Logger.Debugw("process not running -- skipping", "pid", proc.Pid, "error", err)
				continue
			}
			return Processes{}, fmt.Errorf("failed to get process %d create time: %w", proc.Pid, err)
		}
		createTime := metav1.Unix(createTimeUnixMS/1000, 0)

		status, err := procObject.Status()
		if err != nil {
			if nvmlerrors.IsNoSuchFileOrDirectoryError(err) {
				continue
			}
			return procs, fmt.Errorf("failed to get process %d status: %w", proc.Pid, err)
		}
		isZombie := slices.Contains(status, process.Zombie)

		envs, err := procObject.Environ()
		if err != nil {
			if nvmlerrors.IsNoSuchFileOrDirectoryError(err) {
				continue
			}
			return procs, fmt.Errorf("failed to get process %d environ: %w", proc.Pid, err)
		}

		badEnvVars := make(map[string]string)
		for _, env := range envs {
			parts := strings.SplitN(env, "=", 2)
			if len(parts) == 2 {
				key, value := parts[0], parts[1]

				// implementing "DCGM_FR_BAD_CUDA_ENV"
				if _, ok := badCUDAEnvKeys[key]; ok {
					badEnvVars[key] = value
				}
			}
		}
		if len(badEnvVars) == 0 {
			badEnvVars = nil
		}

		entry := Process{
			PID: proc.Pid,

			Status:       status,
			ZombieStatus: isZombie,

			BadEnvVarsForCUDA: badEnvVars,

			CmdArgs:    args,
			CreateTime: createTime,

			GPUUsedPercent: latest[proc.Pid].SmUtil,
		}
		// NVML_VALUE_NOT_AVAILABLE is all ones in the unsigned memory field.
		if proc.UsedGpuMemory != math.MaxUint64 {
			entry.GPUUsedMemoryBytes = proc.UsedGpuMemory
			entry.GPUUsedMemoryBytesHumanized = humanize.IBytes(proc.UsedGpuMemory)
		}
		procs.RunningProcesses = append(procs.RunningProcesses, entry)
	}

	if utilizationErr != nil {
		procs.UtilizationError = utilizationErr.Error()
	}
	return procs, utilizationErr
}
