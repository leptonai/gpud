// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1

// GossipRequest is the request for the gossip request.
type GossipRequest struct {
	MachineID            string       `json:"machineID"`
	ProviderInstanceType string       `json:"providerInstanceType,omitempty"`
	MachineInfo          *MachineInfo `json:"machineInfo,omitempty"`
}

// GossipResponse is the response for the gossip request.
type GossipResponse struct {
	Status string `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}
