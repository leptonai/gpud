// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package common

// IMEXConfig controls a read-only snapshot of the configured IMEX domain.
type IMEXConfig struct {
	// Required enables continuous monitoring for a deployment that runs persistent IMEX.
	Required *bool `json:"required,omitempty"`
	// Command is an argv prefix, for example ["nsenter","-t","1","-m","-n","--","nvidia-imex-ctl"].
	Command    []string `json:"command,omitempty"`
	ConfigFile string   `json:"config_file,omitempty"`
	// ServiceCommand optionally overrides systemctl is-active nvidia-imex.
	ServiceCommand []string `json:"service_command,omitempty"`
	// ExpectedAddresses optionally validates domain membership against inventory.
	ExpectedAddresses []string `json:"expected_addresses,omitempty"`
}
