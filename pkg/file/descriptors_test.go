// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package file

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestGetLimit(t *testing.T) {
	limit, err := GetLimit()
	if err != nil {
		t.Fatalf("failed to get limit: %v", err)
	}
	t.Logf("limit: %v", limit)
}

func Test_getLimit(t *testing.T) {
	limit, err := getLimit("./testdata/file-max")
	if err != nil {
		t.Fatalf("failed to get limit: %v", err)
	}

	if limit != 1000000 {
		t.Fatalf("limit is not 1000000: %v", limit)
	}
}

func Test_getFileHandles(t *testing.T) {
	allocated, unused, err := getFileHandles("./testdata/file-nr")
	if err != nil {
		t.Fatalf("failed to get file handles: %v", err)
	}
	t.Logf("allocated: %v, unused: %v", allocated, unused)

	if allocated != 1002592 {
		t.Fatalf("allocated is not 1002592: %v", allocated)
	}
	if unused != 0 {
		t.Fatalf("unused is not 0: %v", unused)
	}
}

func Test_getFileHandles_missingPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	allocated, unused, err := getFileHandles(path)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("getFileHandles error = %v, want file-not-found error", err)
	}
	if allocated != 0 || unused != 0 {
		t.Fatalf("getFileHandles counts = (%d, %d), want (0, 0)", allocated, unused)
	}
}

func TestGetCurrentProcessUsage(t *testing.T) {
	usage, err := GetCurrentProcessUsage()
	if err != nil {
		t.Fatalf("failed to get current process usage: %v", err)
	}
	t.Logf("usage: %v", usage)
}
