// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package peermem

import "testing"

func TestHasLsmodInfinibandPeerMem(t *testing.T) {
	t.Parallel()

	input := `

	nvidia_peermem         16384  0
	ib_core               434176  9 rdma_cm,ib_ipoib,nvidia_peermem,iw_cm,ib_umad,rdma_ucm,ib_uverbs,mlx5_ib,ib_cm
	nvidia              56717312  447 nvidia_uvm,nvidia_peermem,nvidia_modeset

`

	if !HasLsmodInfinibandPeerMem(input) {
		t.Fatal("expected true, got false")
	}

	input = `

	nvidia_peermem         16384  0
	ib_core               434176  9 rdma_cm,ib_ipoib,iw_cm,ib_umad,rdma_ucm,ib_uverbs,mlx5_ib,ib_cm
	nvidia              56717312  447 nvidia_uvm,nvidia_peermem,nvidia_modeset

`

	if HasLsmodInfinibandPeerMem(input) {
		t.Fatal("expected false, got true")
	}
}

func TestHasLsmodInfinibandPeerMemModuleVariants(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		lsmod     string
		wantCore  bool
		wantVerbs bool
	}{
		{
			name:     "legacy ib_core dependency",
			lsmod:    "nvidia_peermem 16384 0\nib_core 434176 9 rdma_cm,nvidia_peermem,ib_uverbs",
			wantCore: true,
		},
		{
			name:      "ib_uverbs dependency without ib_core dependency",
			lsmod:     "nvidia_peermem 16384 0\nib_uverbs 180224 3 nvidia_peermem,rdma_ucm,mlx5_ib\nib_core 434176 8 rdma_cm,ib_uverbs,mlx5_ib",
			wantVerbs: true,
		},
		{
			name:      "both dependencies",
			lsmod:     "ib_core 434176 9 rdma_cm,nvidia_peermem,ib_uverbs\nib_uverbs 180224 3 nvidia_peermem,rdma_ucm",
			wantCore:  true,
			wantVerbs: true,
		},
		{
			name:  "loaded module alone does not establish RDMA dependency",
			lsmod: "nvidia_peermem 16384 0\nib_core 434176 8 rdma_cm,ib_uverbs",
		},
		{
			name:  "partial module name is not a match",
			lsmod: "ib_uverbs 180224 2 nvidia_peermem_extra,rdma_ucm",
		},
		{
			name:  "zero reference count is not a match",
			lsmod: "ib_uverbs 180224 0 nvidia_peermem",
		},
		{
			name:  "unrelated module dependency does not establish RDMA dependency",
			lsmod: "nvidia 56717312 447 nvidia_uvm,nvidia_peermem,nvidia_modeset",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotCore := hasLsmodPeermemDependent(tt.lsmod, "ib_core")
			gotVerbs := hasLsmodPeermemDependent(tt.lsmod, "ib_uverbs")
			if gotCore != tt.wantCore || gotVerbs != tt.wantVerbs {
				t.Fatalf("got ib_core=%t, ib_uverbs=%t; want ib_core=%t, ib_uverbs=%t",
					gotCore, gotVerbs, tt.wantCore, tt.wantVerbs)
			}
			want := tt.wantCore || tt.wantVerbs
			if got := HasLsmodInfinibandPeerMem(tt.lsmod); got != want {
				t.Fatalf("HasLsmodInfinibandPeerMem() = %t, want %t", got, want)
			}
		})
	}
}
