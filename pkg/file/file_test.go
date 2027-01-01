// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package file

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocateExecutable(t *testing.T) {
	execPath, err := LocateExecutable("ls")
	require.NoError(t, err, "LocateExecutable() should not fail")
	assert.NotEmpty(t, execPath, "executable path should not be empty")
	t.Logf("found executable %q", execPath)
}

func TestCheckExecutable_MissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	err := CheckExecutable(path)
	assert.ErrorIs(t, err, os.ErrNotExist)
}
