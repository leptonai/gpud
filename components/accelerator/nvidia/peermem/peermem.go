// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package peermem

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/process"
)

const peerMemModule = "nvidia_peermem"

// CheckLsmodPeermemModule checks whether the InfiniBand stack references `nvidia_peermem`.
func CheckLsmodPeermemModule(ctx context.Context) (*LsmodPeermemModuleOutput, error) {
	return checkLsmodPeermemModule(ctx, os.Geteuid, process.New)
}

func checkLsmodPeermemModule(ctx context.Context, getEuid func() int, newProcess func(opts ...process.OpOption) (process.Process, error)) (*LsmodPeermemModuleOutput, error) {
	if getEuid() != 0 {
		return nil, errors.New("requires sudo/root access to check if the InfiniBand stack is using nvidia_peermem")
	}

	proc, err := newProcess(
		process.WithCommand("sudo lsmod"),
		process.WithRunAsBashScript(),
		process.WithRunBashInline(),
		process.WithRestartConfig(
			process.RestartConfig{
				OnError:  true,
				Limit:    10,
				Interval: 5 * time.Second,
			},
		))
	if err != nil {
		return nil, err
	}
	if err := proc.Start(ctx); err != nil {
		return nil, err
	}
	defer func() {
		if err := proc.Close(ctx); err != nil {
			log.Logger.Warnw("failed to abort command", "err", err)
		}
	}()

	// e.g.,
	// sudo lsmod | grep nvidia_peermem
	lines := make([]string, 0, 10)
	if err := process.Read(
		ctx,
		proc,
		process.WithReadStdout(),
		process.WithReadStderr(),
		process.WithProcessLine(func(line string) {
			s := strings.TrimSpace(line)
			if s == "" {
				return
			}
			if !strings.Contains(s, peerMemModule) {
				return
			}
			lines = append(lines, s)
		}),
		process.WithWaitForCmd(),
	); err != nil {
		return nil, fmt.Errorf("failed to read lsmod output: %w\n\noutput:\n%s", err, strings.Join(lines, "\n"))
	}

	o := &LsmodPeermemModuleOutput{
		Raw: strings.Join(lines, "\n"),
	}
	o.IbcoreUsingPeermemModule = hasLsmodPeermemDependent(o.Raw, "ib_core")
	o.PeermemDependsOnIbUverbs = hasLsmodPeermemDependent(o.Raw, "ib_uverbs")

	return o, nil
}

// HasLsmodInfinibandPeerMem reports whether either `ib_core` or `ib_uverbs`
// lists `nvidia_peermem` as a dependent module.
func HasLsmodInfinibandPeerMem(lsmodOutput string) bool {
	return hasLsmodPeermemDependent(lsmodOutput, "ib_core") ||
		hasLsmodPeermemDependent(lsmodOutput, "ib_uverbs")
}

func hasLsmodPeermemDependent(lsmodOutput, moduleName string) bool {
	for line := range strings.SplitSeq(lsmodOutput, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != moduleName || fields[2] == "0" {
			continue
		}
		for dependent := range strings.SplitSeq(fields[3], ",") {
			if dependent == peerMemModule {
				return true
			}
		}
	}
	return false
}

// LsmodPeermemModuleOutput captures filtered `lsmod` output for peermem detection.
type LsmodPeermemModuleOutput struct {
	Raw                      string `json:"raw"`
	IbcoreUsingPeermemModule bool   `json:"ibcore_using_peermem_module"`
	PeermemDependsOnIbUverbs bool   `json:"peermem_depends_on_ib_uverbs"`
}
