// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"context"

	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/kmsg"
)

// NewSyncer feeds raw observations to the component's existing event syncer.
func NewSyncer(ctx context.Context, bucket eventstore.Bucket, observe Observer, match kmsg.MatchFunc, opts ...kmsg.OpOption) (*kmsg.Syncer, error) {
	open := func(rawOpts ...kmsg.OpOption) (kmsg.Watcher, error) {
		return NewWatcher(ctx, observe, rawOpts...)
	}
	return kmsg.NewSyncer(ctx, match, bucket, append(opts, kmsg.WithWatcherFactory(open))...)
}
