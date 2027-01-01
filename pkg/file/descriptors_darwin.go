// SPDX-FileCopyrightText: Copyright (c) 2024-2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin
// +build darwin

package file

func CheckFDLimitSupported() bool {
	return false
}

// No easy way to get the system-wide file descriptor limit on darwin.
func GetLimit() (uint64, error) {
	return 0, nil
}

// Returns true if the file handles are supported.
func CheckFileHandlesSupported() bool {
	return false
}

// No easy way to get the system-wide file descriptor limit on darwin.
func GetFileHandles() (uint64, uint64, error) {
	return 0, 0, nil
}

// may fail for mac
// e.g.,
// stat /proc: no such file or directory
func GetUsage() (uint64, error) {
	return 0, nil
}

// Returns the number of allocated file handles for the current process.
// Not implemented for this architecture.
func GetCurrentProcessUsage() (uint64, error) {
	return 0, nil
}
