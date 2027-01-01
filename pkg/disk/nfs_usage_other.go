// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package disk

import "context"

func probeNativeNFSUsage(ctx context.Context, part Partition) (*Usage, error) {
	return GetUsage(ctx, part.MountPoint)
}
