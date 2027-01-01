// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package distsign

import (
	"embed"
	"errors"
	"io/fs"
	"testing"
)

func TestParseRootsMissingKeysDirectory(t *testing.T) {
	original := rootsFS
	rootsFS = embed.FS{}
	defer func() { rootsFS = original }()

	keys, err := parseRoots()
	if keys != nil {
		t.Errorf("parseRoots returned keys %v, want nil", keys)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("parseRoots error = %v, want fs.ErrNotExist", err)
	}
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("parseRoots error = %v, want *fs.PathError", err)
	}
	if pathErr.Path != "keys" {
		t.Errorf("error path = %q, want keys", pathErr.Path)
	}
}
