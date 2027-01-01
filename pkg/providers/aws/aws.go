// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"

	"github.com/leptonai/gpud/pkg/providers"
	"github.com/leptonai/gpud/pkg/providers/aws/imds"
)

const Name = "aws"

func New() providers.Detector {
	return providers.NewIMDSWithRegion(Name, detectProvider, imds.FetchPublicIPv4, imds.FetchLocalIPv4, imds.FetchRegion, nil, imds.FetchInstanceID, providers.WithInstanceType(imds.FetchInstanceType))
}

func detectProvider(ctx context.Context) (string, error) {
	zone, err := imds.FetchAvailabilityZone(ctx)
	if err != nil {
		return "", err
	}
	if zone != "" {
		return Name, nil
	}
	return "", nil
}
