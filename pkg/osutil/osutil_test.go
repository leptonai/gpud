// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package osutil

import (
	"os"
	"testing"

	"github.com/bytedance/mockey"
)

func TestRequireRoot(t *testing.T) {
	// We can't modify os.Geteuid, but we can test the error message
	// when not running as root
	if os.Geteuid() == 0 {
		t.Skip("Test requires non-root user")
	}

	err := RequireRoot()
	if err == nil {
		t.Error("Expected error when not running as root, got nil")
	}
	if err.Error() != "this command needs to be run as root" {
		t.Errorf("Unexpected error message: %v", err)
	}
}

func TestRequireRootEffectiveUIDZero(t *testing.T) {
	mockey.PatchConvey("effective UID zero", t, func() {
		mockey.Mock(os.Geteuid).To(func() int { return 0 }).Build()

		if err := RequireRoot(); err != nil {
			t.Errorf("RequireRoot() = %v, want nil", err)
		}
	})
}
