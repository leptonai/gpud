// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	kmsgsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/kmsg"
	kmsgsignals "github.com/dsx-ai-factory/health-validation/collect/signals/kmsg"
	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
)

func checkKernelPath() error {
	if path := strings.TrimSpace(os.Getenv("KMSG_FILE_PATH")); path != "" && path != "/dev/kmsg" {
		return fmt.Errorf("health-validation reads /dev/kmsg; KMSG_FILE_PATH=%q is unsupported", path)
	}
	return nil
}

func newSensor(read func(context.Context) ([]kmsgsource.Message, error)) (collect.Sensor, error) {
	// Include continuation lines and empty bodies for stateful component matchers.
	return kmsgsensor.New(read, map[string]string{"gpud.kernel_record": `(?s).*`})
}

// measure collects raw kernel message and priority observations for a GPUd cycle.
func measure(ctx context.Context, sensor collect.Sensor) (*observation.ObservationBatch, error) {
	now := time.Now()
	cycle, err := collect.NewCycle("gpud."+sensor.ID()+"."+now.Format(time.RFC3339Nano), now)
	if err != nil {
		return nil, err
	}
	batch, err := sensor.Measure(ctx, collect.WithCycle(cycle), collect.WithSignalID(kmsgsignals.Message.ID(), kmsgsignals.Priority.ID()))
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if batch == nil {
		return nil, fmt.Errorf("sensor %s returned no observations", sensor.ID())
	}
	return batch, nil
}
