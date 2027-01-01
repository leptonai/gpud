// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package host

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/host"

	"github.com/leptonai/gpud/pkg/log"
)

var (
	currentHostID              string
	currentArch                string
	currentVendorID            string
	currentCPUModelName        string
	currentCPUModel            string
	currentCPUFamily           string
	currentCPULogicalCores     int
	currentKernelVersion       string
	currentPlatform            string
	currentPlatformFamily      string
	currentPlatformVersion     string
	currentBootTimeUnixSeconds uint64
	currentBootID              string
	currentMachineID           string
	currentDmidecodeUUID       string
	currentVirtEnv             VirtualizationEnvironment
	currentSystemManufacturer  string
	currentOSMachineID         string
	currentOSName              string
	currentSystemUUID          string
)

// Probe the host on first use so callers can configure logging before discovery.
var ensureHostInfo = sync.OnceFunc(loadInfo)

func loadInfo() {
	var err error

	currentHostID, err = host.HostID()
	if err != nil {
		log.Logger.Errorw("failed to get host id", "error", err)
	}

	currentArch, err = host.KernelArch()
	if err != nil {
		log.Logger.Errorw("failed to get kernel arch", "error", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	infos, err := cpu.InfoWithContext(ctx)
	cancel()
	if err != nil {
		log.Logger.Errorw("failed to get cpu info", "error", err)
	}
	if len(infos) == 0 {
		log.Logger.Errorw("no cpu info found")
	} else {
		currentVendorID = infos[0].VendorID      // e.g., "AuthenticAMD"
		currentCPUModelName = infos[0].ModelName // e.g., "AMD EPYC Processor"
		currentCPUModel = infos[0].Model
		currentCPUFamily = infos[0].Family
	}

	if strings.Contains(strings.ToLower(currentCPUModelName), "undefined") {
		log.Logger.Warnw("undefined cpu model name", "model", currentCPUModel, "model_name", currentCPUModelName)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	logicalCores, err := cpu.CountsWithContext(ctx, true)
	cancel()
	if err != nil {
		log.Logger.Errorw("failed to get cpu logical cores", "error", err)
	} else {
		currentCPULogicalCores = logicalCores
	}

	currentKernelVersion, err = host.KernelVersion()
	if err != nil {
		log.Logger.Errorw("failed to get kernel version", "error", err)
	}
	currentPlatform, currentPlatformFamily, currentPlatformVersion, err = host.PlatformInformation()
	if err != nil {
		log.Logger.Errorw("failed to get platform information", "error", err)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	currentBootTimeUnixSeconds, err = host.BootTimeWithContext(ctx)
	cancel()
	if err != nil {
		log.Logger.Errorw("failed to get boot time", "error", err)
	}

	if runtime.GOOS != "linux" {
		return
	}

	currentBootID, err = GetBootID()
	if err != nil {
		log.Logger.Errorw("failed to get boot id", "error", err)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	currentMachineID, err = GetMachineID(ctx)
	cancel()
	if err != nil {
		log.Logger.Errorw("failed to get machine id", "error", err)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	currentDmidecodeUUID, err = GetDmidecodeUUID(ctx)
	cancel()
	if err != nil {
		log.Logger.Errorw("failed to get UUID from dmidecode", "error", err)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	currentVirtEnv, err = GetSystemdDetectVirt(ctx)
	cancel()
	if err != nil {
		log.Logger.Errorw("failed to detect virtualization environment", "error", err)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	currentSystemManufacturer, err = GetSystemManufacturer(ctx)
	cancel()
	if err != nil {
		log.Logger.Errorw("failed to detect system manufacturer", "error", err)
	}

	currentOSMachineID, err = GetOSMachineID()
	if err != nil {
		log.Logger.Errorw("failed to get machine id", "error", err)
	}

	currentOSName, err = GetOSName()
	if err != nil {
		log.Logger.Errorw("failed to get os name", "error", err)
	}

	currentSystemUUID, err = GetSystemUUID()
	if err != nil {
		log.Logger.Errorw("failed to get system uuid", "error", err)
	}
}

func HostID() string {
	ensureHostInfo()
	return currentHostID
}

func Arch() string {
	ensureHostInfo()
	return currentArch
}

func CPUVendorID() string {
	ensureHostInfo()
	return currentVendorID
}

func CPUModelName() string {
	ensureHostInfo()
	return currentCPUModelName
}

func CPUModel() string {
	ensureHostInfo()
	return currentCPUModel
}

func CPUFamily() string {
	ensureHostInfo()
	return currentCPUFamily
}

func CPULogicalCores() int {
	ensureHostInfo()
	return currentCPULogicalCores
}

func KernelVersion() string {
	ensureHostInfo()
	return currentKernelVersion
}

func Platform() string {
	ensureHostInfo()
	return currentPlatform
}

func PlatformFamily() string {
	ensureHostInfo()
	return currentPlatformFamily
}

func PlatformVersion() string {
	ensureHostInfo()
	return currentPlatformVersion
}

func BootTimeUnixSeconds() uint64 {
	ensureHostInfo()
	return currentBootTimeUnixSeconds
}

// BootTime returns the host boot time in UTC. A zero value indicates the boot
// time could not be determined during initialization.
func BootTime() time.Time {
	seconds := BootTimeUnixSeconds()
	if seconds == 0 {
		return time.Time{}
	}

	return time.Unix(int64(seconds), 0).UTC()
}

func BootID() string {
	ensureHostInfo()
	return currentBootID
}

func MachineID() string {
	ensureHostInfo()
	return currentMachineID
}

func DmidecodeUUID() string {
	ensureHostInfo()
	return currentDmidecodeUUID
}

func VirtualizationEnv() VirtualizationEnvironment {
	ensureHostInfo()
	return currentVirtEnv
}

func SystemManufacturer() string {
	ensureHostInfo()
	return currentSystemManufacturer
}

func OSMachineID() string {
	ensureHostInfo()
	return currentOSMachineID
}

func OSName() string {
	ensureHostInfo()
	return currentOSName
}

func SystemUUID() string {
	ensureHostInfo()
	return currentSystemUUID
}
