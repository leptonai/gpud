// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package components

import (
	"context"

	componentkmsg "github.com/leptonai/gpud/components/kmsg"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/kmsg"
)

// NewKernelSyncer selects the kernel record source for this daemon.
// The caller supplies the same matcher and event policy in both modes.
func (g *GPUdInstance) NewKernelSyncer(ctx context.Context, match kmsg.MatchFunc, bucket eventstore.Bucket, opts ...kmsg.OpOption) (*kmsg.Syncer, error) {
	if g.ExperimentalHealthValidation {
		return componentkmsg.NewSyncer(ctx, bucket, g.KernelStream().Subscribe, match, opts...)
	}
	return kmsg.NewSyncer(ctx, match, bucket, opts...)
}

// KernelStream returns the shared stream for this daemon instance.
func (g *GPUdInstance) KernelStream() *componentkmsg.Stream {
	g.kernelOnce.Do(func() { g.kernel = componentkmsg.New(g.RootCtx) })
	return g.kernel
}

// NewKernelWatcher opens the selected stream with the component's deduplication policy.
func (g *GPUdInstance) NewKernelWatcher(ctx context.Context, opts ...kmsg.OpOption) (kmsg.Watcher, error) {
	if g.ExperimentalHealthValidation {
		return componentkmsg.NewWatcher(ctx, g.KernelStream().Subscribe, opts...)
	}
	return kmsg.NewWatcher(opts...)
}

// KernelReader selects a snapshot reader at component construction.
func (g *GPUdInstance) KernelReader(opts ...kmsg.OpOption) func(context.Context) ([]kmsg.Message, error) {
	if g.ExperimentalHealthValidation {
		return func(ctx context.Context) ([]kmsg.Message, error) { return componentkmsg.ReadMessages(ctx, opts...) }
	}
	if len(opts) == 0 {
		return kmsg.ReadAll
	}
	return func(ctx context.Context) ([]kmsg.Message, error) { return kmsg.ReadAllWithOptions(ctx, opts...) }
}
