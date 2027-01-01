// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"

	"github.com/leptonai/gpud/pkg/providers"
	"github.com/leptonai/gpud/pkg/providers/azure/imds"
)

const Name = "azure"

func New() providers.Detector {
	return providers.NewIMDSWithRegion(Name, detectProvider, imds.FetchPublicIPv4, nil, imds.FetchRegion, imds.FetchAZEnvironment, imds.FetchInstanceID, providers.WithInstanceType(imds.FetchInstanceType))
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
