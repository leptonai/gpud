// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg

// WithWatcherFactory supplies an alternate source to NewSyncer. The factory
// receives the same raw-record deduplication options as the native watcher.
func WithWatcherFactory(newWatcher func(...OpOption) (Watcher, error)) OpOption {
	return func(op *Op) { op.newWatcher = newWatcher }
}

// NewMessageFilter applies the native watcher's raw-record deduplication to an
// alternate stream or snapshot. Each caller owns its own filter.
func NewMessageFilter(opts ...OpOption) func(Message) bool {
	dedup := newDeduper(defaultCacheExpiration, defaultCachePurgeInterval, opts...)
	return func(message Message) bool { return dedup == nil || dedup.addCache(message) == 1 }
}
