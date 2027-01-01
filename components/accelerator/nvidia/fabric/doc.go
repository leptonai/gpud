// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package fabric evaluates NVML fabric registration independently of NVLink port
// and peer connectivity. The NVLink and fabric-manager components share this
// policy so incomplete registration cannot be mistaken for broken hardware.
package fabric
