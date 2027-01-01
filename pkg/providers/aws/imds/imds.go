// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package imds provides functions for interacting with the AWS Instance Metadata Service.
package imds

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	imdsTokenURL    = "http://169.254.169.254/latest/api/token"
	imdsMetadataURL = "http://169.254.169.254/latest/meta-data"

	headerToken = "X-aws-ec2-metadata-token"
	headerTTL   = "X-aws-ec2-metadata-token-ttl-seconds"

	defaultTokenTTL = 21600 // 6 hours in seconds
)

// FetchToken fetches a session token for instance metadata service v2.
// ref. https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/configuring-instance-metadata-service.html
// e.g., curl -X PUT "http://169.254.169.254/latest/api/token" -H "X-aws-ec2-metadata-token-ttl-seconds: 21600"
func FetchToken(ctx context.Context) (string, error) {
	return fetchToken(ctx, imdsTokenURL)
}

// fetchToken retrieves a session token from the IMDSv2 endpoint.
func fetchToken(ctx context.Context, url string) (string, error) {
	client := &http.Client{
		Timeout: 5 * time.Second, // Set a reasonable timeout
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create IMDS token request: %w", err)
	}
	req.Header.Set(headerTTL, fmt.Sprintf("%d", defaultTokenTTL))

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to fetch IMDS token: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to fetch IMDS token: received status code %d", resp.StatusCode)
	}

	tokenBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read IMDS token response body: %w", err)
	}

	return strings.TrimSpace(string(tokenBytes)), nil
}

// FetchMetadata fetches EC2 instance metadata using IMDSv2 at the specified path.
// ref. https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/instancedata-data-retrieval.html
// e.g., curl -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/instance-id
func FetchMetadata(ctx context.Context, path string) (string, error) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return fetchMetadataByPath(ctx, imdsTokenURL, imdsMetadataURL+path)
}

// fetchMetadataByPath retrieves EC2 instance metadata from the specified path using IMDSv2.
func fetchMetadataByPath(ctx context.Context, tokenURL string, metadataURL string) (string, error) {
	s, _, err := fetchMetadataByPathWithStatusCode(ctx, tokenURL, metadataURL)
	if err != nil {
		return "", err
	}
	return s, nil
}

// fetchMetadataByPathWithStatusCode retrieves EC2 instance metadata from the specified path using IMDSv2.
func fetchMetadataByPathWithStatusCode(ctx context.Context, tokenURL string, metadataURL string) (string, int, error) {
	token, err := fetchToken(ctx, tokenURL)
	if err != nil {
		return "", 0, err
	}

	client := &http.Client{
		Timeout: 5 * time.Second, // Set a reasonable timeout
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return "", 0, fmt.Errorf("failed to create metadata request: %w", err)
	}
	req.Header.Set(headerToken, token)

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

// FetchAvailabilityZone fetches EC2 instance availability zone using IMDSv2.
// ref. https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-instance-metadata.html#instancedata-data-categories
// e.g., curl -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/placement/availability-zone
func FetchAvailabilityZone(ctx context.Context) (string, error) {
	return fetchAvailabilityZone(ctx, imdsTokenURL, imdsMetadataURL)
}

// fetchAvailabilityZone retrieves EC2 instance availability zone from the specified path using IMDSv2.
func fetchAvailabilityZone(ctx context.Context, tokenURL string, metadataURL string) (string, error) {
	// ref. https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-instance-metadata.html#instancedata-data-categories
	return fetchMetadataByPath(ctx, tokenURL, metadataURL+"/placement/availability-zone")
}

// FetchRegion fetches the EC2 instance region using IMDSv2.
// ref. https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-instance-metadata.html#instancedata-data-categories
// e.g., curl -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/placement/region
func FetchRegion(ctx context.Context) (string, error) {
	return fetchRegion(ctx, imdsTokenURL, imdsMetadataURL)
}

// fetchRegion retrieves EC2 instance region from IMDSv2, falling back to the
// availability zone when the explicit region metadata category is unavailable.
func fetchRegion(ctx context.Context, tokenURL string, metadataURL string) (string, error) {
	region, regionErr := fetchMetadataByPath(ctx, tokenURL, metadataURL+"/placement/region")
	if regionErr == nil {
		return region, nil
	}

	az, azErr := fetchAvailabilityZone(ctx, tokenURL, metadataURL)
	if azErr != nil {
		return "", fmt.Errorf("failed to fetch region: %v; failed to fetch availability zone fallback: %w", regionErr, azErr)
	}
	region = regionFromAvailabilityZone(az)
	if region == "" {
		return "", fmt.Errorf("failed to derive region from availability zone %q", az)
	}
	return region, nil
}

func regionFromAvailabilityZone(az string) string {
	az = strings.TrimSpace(az)
	if az == "" {
		return ""
	}

	base := strings.TrimRightFunc(az, func(r rune) bool {
		return r >= 'a' && r <= 'z'
	})
	parts := strings.Split(base, "-")
	if len(parts) < 3 || !isNumeric(parts[len(parts)-1]) {
		return ""
	}

	regionParts := 3
	if len(parts) >= 4 && isExtendedAWSPartition(parts[1]) {
		regionParts = 4
	}
	if len(parts) < regionParts {
		return ""
	}
	return strings.Join(parts[:regionParts], "-")
}

func isExtendedAWSPartition(part string) bool {
	switch part {
	case "gov", "iso", "isob", "isoe", "isof":
		return true
	default:
		return false
	}
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// FetchPublicIPv4 fetches EC2 instance public IPv4 using IMDSv2.
// ref. https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-instance-metadata.html#instancedata-data-categories
// e.g., curl -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/public-ipv4
func FetchPublicIPv4(ctx context.Context) (string, error) {
	return fetchPublicIPv4(ctx, imdsTokenURL, imdsMetadataURL)
}

// fetchPublicIPv4 retrieves EC2 instance public IPv4 from the specified path using IMDSv2.
func fetchPublicIPv4(ctx context.Context, tokenURL string, metadataURL string) (string, error) {
	s, code, err := fetchMetadataByPathWithStatusCode(ctx, tokenURL, metadataURL+"/public-ipv4")
	if err != nil {
		// machine with no public IP will return status code 404
		if code == http.StatusNotFound {
			return "", nil
		}
		return "", err
	}
	return s, nil
}

// FetchLocalIPv4 fetches EC2 instance private IPv4 using IMDSv2.
// ref. https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-instance-metadata.html#instancedata-data-categories
// e.g., curl -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/local-ipv4
func FetchLocalIPv4(ctx context.Context) (string, error) {
	return fetchLocalIPv4(ctx, imdsTokenURL, imdsMetadataURL)
}

// fetchLocalIPv4 retrieves EC2 instance private IPv4 from the specified path using IMDSv2.
func fetchLocalIPv4(ctx context.Context, tokenURL string, metadataURL string) (string, error) {
	return fetchMetadataByPath(ctx, tokenURL, metadataURL+"/local-ipv4")
}

// FetchInstanceID fetches EC2 instance ID using IMDSv2.
// ref. https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-instance-metadata.html#instancedata-data-categories
// e.g., curl -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/instance-id
func FetchInstanceID(ctx context.Context) (string, error) {
	return fetchMetadataByPath(ctx, imdsTokenURL, imdsMetadataURL+"/instance-id")
}
