// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package common

import "strings"

// ParseInfinibandExcludeDevices returns the device names to skip before reading sysfs.
func ParseInfinibandExcludeDevices(raw string) []string {
	var devices []string
	for name := range strings.SplitSeq(raw, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			devices = append(devices, name)
		}
	}
	return devices
}

// ParseGPUUUIDs parses a comma-separated string of GPU UUIDs and returns a slice of trimmed UUIDs.
// Empty strings and strings with only spaces are filtered out.
func ParseGPUUUIDs(raw string) []string {
	uuids := make([]string, 0)
	for _, split := range strings.Split(raw, ",") {
		split = strings.TrimSpace(split)
		if split != "" {
			uuids = append(uuids, split)
		}
	}
	return uuids
}
