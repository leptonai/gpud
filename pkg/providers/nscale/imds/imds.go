// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package imds provides functions for interacting with the nscale instance metadata service.
package imds

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	imdsMetadataURL          = "http://169.254.169.254/latest/meta-data"
	openStackMetadataJSONURL = "http://169.254.169.254/openstack/latest/meta_data.json"
)

type OpenStackMetadataResponse struct {
	UUID             string                `json:"uuid"`
	AvailabilityZone string                `json:"availability_zone"`
	Meta             OpenStackMetadataMeta `json:"meta"`
}

type OpenStackMetadataMeta struct {
	OrganizationID string `json:"organizationID"`
	ProjectID      string `json:"projectID"`
	// RegionID may be a human-readable region or an opaque provider UUID.
	// ref. https://docs.openstack.org/nova/latest/user/metadata.html
	RegionID string `json:"regionID"`
}

// FetchMetadata fetches metadata from the nscale metadata service at the specified path.
// e.g., http://169.254.169.254/latest/meta-data/instance-id
func FetchMetadata(ctx context.Context, path string) (string, error) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return fetchMetadataByPath(ctx, imdsMetadataURL+path)
}

func fetchMetadataByPath(ctx context.Context, metadataURL string) (string, error) {
	s, _, err := fetchMetadataByPathWithStatusCode(ctx, metadataURL)
	if err != nil {
		return "", err
	}
	return s, nil
}

func fetchMetadataByPathWithStatusCode(ctx context.Context, metadataURL string) (string, int, error) {
	client := &http.Client{
		// The first TCP connection to the metadata service after an idle
		// period can take several seconds to establish on nscale (observed
		// >5s on production nodes; warm connects are sub-millisecond).
		// A 5s timeout loses that race; 10s covers the cold connect while
		// staying well within the caller's overall detection budget.
		Timeout: 10 * time.Second,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return "", 0, fmt.Errorf("failed to create metadata request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("failed to fetch metadata: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, fmt.Errorf("failed to fetch metadata: received status code %d", resp.StatusCode)
	}

	metadataBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", resp.StatusCode, fmt.Errorf("failed to read metadata response body: %w", err)
	}

	return strings.TrimSpace(string(metadataBytes)), resp.StatusCode, nil
}

func FetchPublicIPv4(ctx context.Context) (string, error) {
	return fetchPublicIPv4(ctx, imdsMetadataURL)
}

func fetchPublicIPv4(ctx context.Context, metadataURL string) (string, error) {
	s, code, err := fetchMetadataByPathWithStatusCode(ctx, metadataURL+"/public-ipv4")
	if err != nil {
		if code == http.StatusNotFound {
			return "", nil
		}
		return "", err
	}
	return s, nil
}

func FetchLocalIPv4(ctx context.Context) (string, error) {
	return fetchMetadataByPath(ctx, imdsMetadataURL+"/local-ipv4")
}

func FetchInstanceID(ctx context.Context) (string, error) {
	return fetchMetadataByPath(ctx, imdsMetadataURL+"/instance-id")
}

func FetchOpenStackMetadata(ctx context.Context) (*OpenStackMetadataResponse, error) {
	resp, _, err := FetchOpenStackMetadataWithStatusCode(ctx)
	return resp, err
}

func FetchOpenStackMetadataWithStatusCode(ctx context.Context) (*OpenStackMetadataResponse, int, error) {
	return fetchOpenStackMetadataWithStatusCode(ctx, openStackMetadataJSONURL)
}

func fetchOpenStackMetadata(ctx context.Context, metadataURL string) (*OpenStackMetadataResponse, error) {
	resp, _, err := fetchOpenStackMetadataWithStatusCode(ctx, metadataURL)
	return resp, err
}

func fetchOpenStackMetadataWithStatusCode(ctx context.Context, metadataURL string) (*OpenStackMetadataResponse, int, error) {
	d, code, err := fetchMetadataByPathWithStatusCode(ctx, metadataURL)
	if err != nil {
		return nil, code, err
	}

	resp := &OpenStackMetadataResponse{}
	if err := json.Unmarshal([]byte(d), resp); err != nil {
		return nil, code, fmt.Errorf("failed to parse OpenStack metadata: %w", err)
	}
	return resp, code, nil
}

// FetchRegion returns a human-readable nscale region from OpenStack metadata,
// or an empty string with no error when metadata only contains an opaque
// region UUID or the generic "nova" availability zone.
// ref. https://docs.openstack.org/nova/latest/user/metadata.html
func FetchRegion(ctx context.Context) (string, error) {
	return fetchRegion(ctx, openStackMetadataJSONURL)
}

// fetchRegion retrieves the nscale region from the OpenStack metadata JSON
// at the specified URL. It is separated from FetchRegion so that unit tests
// can supply an httptest server URL.
func fetchRegion(ctx context.Context, metadataURL string) (string, error) {
	resp, err := fetchOpenStackMetadata(ctx, metadataURL)
	if err != nil {
		return "", err
	}
	for _, candidate := range []string{resp.Meta.RegionID, resp.AvailabilityZone} {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || strings.EqualFold(candidate, "unknown") || strings.EqualFold(candidate, "nova") {
			continue
		}
		if _, err := uuid.Parse(candidate); err == nil {
			continue
		}
		return candidate, nil
	}
	return "", nil
}
