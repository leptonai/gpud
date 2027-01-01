// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLoginRequestNodeLabelsJSON(t *testing.T) {
	t.Run("omits nodeLabels when nil", func(t *testing.T) {
		req := LoginRequest{
			Token:              "token",
			Provider:           "aws",
			ProviderInstanceID: "i-123",
		}

		b, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		if strings.Contains(string(b), `"nodeLabels"`) {
			t.Fatalf("Marshal() unexpectedly included nodeLabels: %s", string(b))
		}
	})

	t.Run("round trips populated nodeLabels", func(t *testing.T) {
		req := LoginRequest{
			Token:              "token",
			MachineID:          "machine-123",
			NodeGroup:          "group-a",
			NodeLabels:         map[string]string{"team": "ml", "rack": "r42"},
			Provider:           "aws",
			ProviderInstanceID: "i-123",
		}

		b, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}

		var got LoginRequest
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("Unmarshal() error = %v", err)
		}

		if got.NodeLabels["team"] != "ml" || got.NodeLabels["rack"] != "r42" {
			t.Fatalf("unexpected nodeLabels after round trip: %#v", got.NodeLabels)
		}
	})

	t.Run("keeps explicit empty nodeLabels", func(t *testing.T) {
		req := LoginRequest{
			Token:              "token",
			NodeLabels:         map[string]string{},
			Provider:           "aws",
			ProviderInstanceID: "i-123",
		}

		b, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		if !strings.Contains(string(b), `"nodeLabels":{}`) {
			t.Fatalf("Marshal() did not preserve explicit empty nodeLabels: %s", string(b))
		}
	})
}

func TestLoginRequestOptionalFieldsJSON(t *testing.T) {
	t.Run("includes populated fields", func(t *testing.T) {
		req := LoginRequest{
			Network:     &MachineNetwork{PublicIP: "203.0.113.1", PrivateIP: "10.0.0.1"},
			Location:    &MachineLocation{Region: "us-east-1", Zone: "us-east-1a"},
			MachineInfo: &MachineInfo{Hostname: "node-a"},
			Resources:   map[string]string{"gpu": "8"},
		}
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatalf("Unmarshal() error = %v", err)
		}
		for _, key := range []string{"network", "location", "machineInfo", "resources"} {
			if _, ok := raw[key]; !ok {
				t.Fatalf("Marshal() omitted %s: %s", key, b)
			}
		}

		var network MachineNetwork
		if err := json.Unmarshal(raw["network"], &network); err != nil {
			t.Fatalf("Unmarshal(network) error = %v", err)
		}
		if network.PublicIP != "203.0.113.1" || network.PrivateIP != "10.0.0.1" {
			t.Errorf("unexpected network: %#v", network)
		}
		var location MachineLocation
		if err := json.Unmarshal(raw["location"], &location); err != nil {
			t.Fatalf("Unmarshal(location) error = %v", err)
		}
		if location.Region != "us-east-1" || location.Zone != "us-east-1a" {
			t.Errorf("unexpected location: %#v", location)
		}
		var machineInfo MachineInfo
		if err := json.Unmarshal(raw["machineInfo"], &machineInfo); err != nil {
			t.Fatalf("Unmarshal(machineInfo) error = %v", err)
		}
		if machineInfo.Hostname != "node-a" {
			t.Errorf("unexpected hostname: %q", machineInfo.Hostname)
		}
		var resources map[string]string
		if err := json.Unmarshal(raw["resources"], &resources); err != nil {
			t.Fatalf("Unmarshal(resources) error = %v", err)
		}
		if len(resources) != 1 || resources["gpu"] != "8" {
			t.Errorf("unexpected resources: %#v", resources)
		}
	})

	t.Run("omits absent fields and empty resources", func(t *testing.T) {
		req := LoginRequest{Resources: map[string]string{}}
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatalf("Unmarshal() error = %v", err)
		}
		for _, key := range []string{"network", "location", "machineInfo", "resources"} {
			if _, ok := raw[key]; ok {
				t.Errorf("Marshal() unexpectedly included %s: %s", key, b)
			}
		}
	})
}
