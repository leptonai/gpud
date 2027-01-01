// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"errors"
	"strings"

	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
)

var gpuPortConfigs = map[string]types.ExpectedPortStates{
	// "NVIDIA ConnectX-6 or ConnectX-7 Single Port InfiniBand (default): Up to 200Gbps"
	// ref. https://docs.nvidia.com/dgx/dgxa100-user-guide/introduction-to-dgxa100.html
	"a100": {AtLeastPorts: 1, AtLeastRate: 200},

	// "NDR (Next Data Rate) 400 Gb/s InfiniBand networking acceleration"
	// "InfiniBand (default): Up to 400Gbps"
	// ref. https://docs.nvidia.com/dgx/dgxh100-user-guide/introduction-to-dgxh100.html
	// ref. https://docs.nvidia.com/launchpad/ai/h100-mig/latest/h100-mig-gpu.html
	"h100": {AtLeastPorts: 8, AtLeastRate: 400},
	"h200": {AtLeastPorts: 8, AtLeastRate: 400},

	// "InfiniBand (default): Up to 400Gbps"
	// ref. https://docs.nvidia.com/dgx/dgxb200-user-guide/introduction-to-dgxb200.html
	"b200": {AtLeastPorts: 8, AtLeastRate: 400},

	// DGX GB200 NVL72 has four single-port ConnectX-7 cluster NICs per tray.
	// Storage and management DPUs are a separate network.
	// https://docs.nvidia.com/dgx/dgxgb200-user-guide/hardware.html
	"gb200": {AtLeastPorts: 4, AtLeastRate: 400},
}

// ErrNoExpectedPortStates reports that the GPU product does not have a known InfiniBand profile.
var ErrNoExpectedPortStates = errors.New("no expected port states found (not supported)")

// SupportsInfinibandPortRate returns the expected InfiniBand port thresholds for a GPU product.
func SupportsInfinibandPortRate(gpuProductName string) (types.ExpectedPortStates, error) {
	// Rubin has no qualified default NIC inventory. Require explicit thresholds.
	p := strings.ToLower(gpuProductName)

	longestMatch := ""
	for gpuType := range gpuPortConfigs {
		if strings.Contains(p, gpuType) {
			if len(gpuType) > len(longestMatch) {
				longestMatch = gpuType
			}
		}
	}
	if longestMatch == "" {
		return types.ExpectedPortStates{}, ErrNoExpectedPortStates
	}

	return gpuPortConfigs[longestMatch], nil
}

// Defaults require explicit InfiniBand intent; zero legacy thresholds also
// describe Ethernet installations. Never replace a partially specified profile.
func resolveExpectedPortStates(product string, configured types.ExpectedPortStates) types.ExpectedPortStates {
	product = strings.ToLower(product)
	gb300 := strings.Contains(product, "gb300")
	if configured.Enabled == nil {
		// A complete Blackwell tray profile requires operational InfiniBand ports.
		if (gb300 || strings.Contains(product, "gb200")) && !configured.IsZero() {
			enabled := true
			configured.Enabled = &enabled
		}
		return configured
	}
	if !*configured.Enabled {
		return types.ExpectedPortStates{}
	}
	if configured.AtLeastPorts == 0 && configured.AtLeastRate == 0 {
		// GB300 also supports Ethernet and dual-plane ports. Only a deployment
		// requesting the reference IB profile should use four 800 Gb/s ports.
		if gb300 {
			configured.AtLeastPorts, configured.AtLeastRate = 4, 800
			return configured
		}
		if defaults, err := SupportsInfinibandPortRate(product); err == nil {
			defaults.Enabled = configured.Enabled
			return defaults
		}
	}
	return configured
}
