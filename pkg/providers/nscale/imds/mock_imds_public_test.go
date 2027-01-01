// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imds

import (
	"context"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"
)

func TestFetchMetadata_Public_WithMockey(t *testing.T) {
	mockey.PatchConvey("FetchMetadata prepends path and uses default URL", t, func() {
		mockey.Mock(fetchMetadataByPath).To(func(ctx context.Context, metadataURL string) (string, error) {
			require.Equal(t, imdsMetadataURL+"/instance-id", metadataURL)
			return "meta-ok", nil
		}).Build()

		got, err := FetchMetadata(context.Background(), "instance-id")
		require.NoError(t, err)
		require.Equal(t, "meta-ok", got)
	})
}

func TestFetchPublicIPv4_Public_WithMockey(t *testing.T) {
	mockey.PatchConvey("FetchPublicIPv4 forwards default metadata URL", t, func() {
		mockey.Mock(fetchPublicIPv4).To(func(ctx context.Context, metadataURL string) (string, error) {
			require.Equal(t, imdsMetadataURL, metadataURL)
			return "203.0.113.10", nil
		}).Build()

		got, err := FetchPublicIPv4(context.Background())
		require.NoError(t, err)
		require.Equal(t, "203.0.113.10", got)
	})
}

func TestFetchOpenStackMetadata_Public_WithMockey(t *testing.T) {
	mockey.PatchConvey("FetchOpenStackMetadata and FetchOpenStackMetadataWithStatusCode forward default OpenStack metadata URL", t, func() {
		mockey.Mock(fetchOpenStackMetadataWithStatusCode).To(func(ctx context.Context, metadataURL string) (*OpenStackMetadataResponse, int, error) {
			require.Equal(t, openStackMetadataJSONURL, metadataURL)
			return &OpenStackMetadataResponse{UUID: "uuid-1"}, 200, nil
		}).Build()

		got, err := FetchOpenStackMetadata(context.Background())
		require.NoError(t, err)
		require.Equal(t, "uuid-1", got.UUID)

		gotWithCode, code, err := FetchOpenStackMetadataWithStatusCode(context.Background())
		require.NoError(t, err)
		require.Equal(t, 200, code)
		require.Equal(t, "uuid-1", gotWithCode.UUID)
	})
}

func TestFetchLocalIPv4_Public_WithMockey(t *testing.T) {
	mockey.PatchConvey("FetchLocalIPv4 forwards default metadata URL with /local-ipv4 path", t, func() {
		mockey.Mock(fetchMetadataByPath).To(func(ctx context.Context, metadataURL string) (string, error) {
			require.Equal(t, imdsMetadataURL+"/local-ipv4", metadataURL)
			return "10.0.0.42", nil
		}).Build()

		got, err := FetchLocalIPv4(context.Background())
		require.NoError(t, err)
		require.Equal(t, "10.0.0.42", got)
	})
}

func TestFetchInstanceID_Public_WithMockey(t *testing.T) {
	mockey.PatchConvey("FetchInstanceID forwards default metadata URL with /instance-id path", t, func() {
		mockey.Mock(fetchMetadataByPath).To(func(ctx context.Context, metadataURL string) (string, error) {
			require.Equal(t, imdsMetadataURL+"/instance-id", metadataURL)
			return "i-abc123", nil
		}).Build()

		got, err := FetchInstanceID(context.Background())
		require.NoError(t, err)
		require.Equal(t, "i-abc123", got)
	})
}

func TestFetchRegion_Public_WithMockey(t *testing.T) {
	mockey.PatchConvey("FetchRegion forwards default OpenStack metadata URL", t, func() {
		mockey.Mock(fetchRegion).To(func(ctx context.Context, metadataURL string) (string, error) {
			require.Equal(t, openStackMetadataJSONURL, metadataURL)
			return "eu-north-1", nil
		}).Build()

		region, err := FetchRegion(context.Background())
		require.NoError(t, err)
		require.Equal(t, "eu-north-1", region)
	})
}
