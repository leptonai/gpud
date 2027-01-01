// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package memory

import (
	"errors"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/prometheus/procfs"
)

func TestGetCurrentProcessRSSInBytes_ProcfsErrors(t *testing.T) {
	t.Run("self error", func(t *testing.T) {
		mockey.PatchConvey("procfs.Self error", t, func() {
			wantErr := errors.New("self failed")
			mockey.Mock(procfs.Self).To(func() (procfs.Proc, error) {
				return procfs.Proc{}, wantErr
			}).Build()

			got, err := GetCurrentProcessRSSInBytes()
			if got != 0 || err != wantErr {
				t.Errorf("GetCurrentProcessRSSInBytes() = (%d, %v), want (0, %v)", got, err, wantErr)
			}
		})
	})

	t.Run("stat error", func(t *testing.T) {
		mockey.PatchConvey("proc.Stat error", t, func() {
			wantErr := errors.New("stat failed")
			mockey.Mock(procfs.Self).To(func() (procfs.Proc, error) {
				return procfs.Proc{}, nil
			}).Build()
			mockey.Mock((procfs.Proc).Stat).To(func() (procfs.ProcStat, error) {
				return procfs.ProcStat{}, wantErr
			}).Build()

			got, err := GetCurrentProcessRSSInBytes()
			if got != 0 || err != wantErr {
				t.Errorf("GetCurrentProcessRSSInBytes() = (%d, %v), want (0, %v)", got, err, wantErr)
			}
		})
	})
}
