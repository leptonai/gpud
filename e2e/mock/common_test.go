// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mock

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGetMockDirInitializationAndCache(t *testing.T) {
	mu.Lock()
	prevMockDir := mockDir
	mockDir = ""
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		mockDir = prevMockDir
		mu.Unlock()
	})

	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	const originalPath = "/known/path"
	t.Setenv("PATH", originalPath)

	dir, err := GetMockDir()
	if err != nil {
		t.Fatalf("GetMockDir() error: %v", err)
	}
	if filepath.Dir(dir) != tmpDir {
		t.Fatalf("GetMockDir() = %q, want a directory directly under %q", dir, tmpDir)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat mock directory: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("mock path %q is not a directory", dir)
	}
	wantPath := dir + ":" + originalPath
	if got := os.Getenv("PATH"); got != wantPath {
		t.Errorf("PATH after initialization = %q, want %q", got, wantPath)
	}

	cachedDir, err := GetMockDir()
	if err != nil {
		t.Fatalf("cached GetMockDir() error: %v", err)
	}
	if cachedDir != dir {
		t.Errorf("cached GetMockDir() = %q, want %q", cachedDir, dir)
	}
	if got := os.Getenv("PATH"); got != wantPath {
		t.Errorf("PATH after cached call = %q, want %q", got, wantPath)
	}
}
