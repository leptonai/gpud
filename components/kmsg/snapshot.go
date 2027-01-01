// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"context"

	"github.com/dsx-ai-factory/health-validation/collect/observation"

	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

// ReadMessages reads the retained kernel ring with the caller's deduplication options.
func ReadMessages(ctx context.Context, opts ...rawkmsg.OpOption) ([]rawkmsg.Message, error) {
	batch, err := snapshot(ctx)
	if err != nil {
		return nil, err
	}
	records, err := messagesFromObservations(batch)
	accept := rawkmsg.NewMessageFilter(opts...)
	messages := make([]rawkmsg.Message, 0, len(records))
	for _, record := range records {
		if accept(record) {
			messages = append(messages, record)
		}
	}
	return messages, err
}

// snapshot measures the full retained kernel ring independently of the smaller stream window.
func snapshot(ctx context.Context) (*observation.ObservationBatch, error) {
	if err := checkKernelPath(); err != nil {
		return nil, err
	}
	sensor, err := newSensor(nil)
	if err != nil {
		return nil, err
	}
	return measure(ctx, sensor)
}
