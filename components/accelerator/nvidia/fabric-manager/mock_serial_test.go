// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fabricmanager

import (
	"sync"
	"testing"
)

var mockeyPatchMu sync.Mutex

func lockMockeyPatch(t *testing.T) {
	t.Helper()
	mockeyPatchMu.Lock()
	t.Cleanup(func() {
		mockeyPatchMu.Unlock()
	})
}
