// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build windows
// +build windows

package uptime

func GetCurrentProcessStartTimeInUnixTime() (uint64, error) {
	return 0, nil
}
