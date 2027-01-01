// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package persistencemode

import (
	"errors"
	"time"
)

// NVIDIA's persistence daemon and procfs handle inspection are Linux-specific.
func daemonPersistenceModes(string) (map[int]bool, error) { return nil, errors.ErrUnsupported }

func bootElapsed() (time.Duration, error) { return 0, errors.ErrUnsupported }
