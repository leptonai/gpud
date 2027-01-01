// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package metrics

import "time"

type Op struct {
	Since              time.Time
	SelectedComponents map[string]struct{}
}

type OpOption func(*Op)

func (op *Op) ApplyOpts(opts []OpOption) error {
	for _, opt := range opts {
		opt(op)
	}

	return nil
}

func WithSince(t time.Time) OpOption {
	return func(op *Op) {
		op.Since = t
	}
}

// WithComponents sets the components to be scraped.
// If no components are provided, all components will be scraped.
func WithComponents(components ...string) OpOption {
	return func(op *Op) {
		if len(components) > 0 && op.SelectedComponents == nil {
			op.SelectedComponents = make(map[string]struct{})
		}
		for _, component := range components {
			if component != "" {
				op.SelectedComponents[component] = struct{}{}
			}
		}
	}
}
