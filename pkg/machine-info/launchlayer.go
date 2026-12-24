// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package machineinfo

import (
	"net/netip"
	"os"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/leptonai/gpud/pkg/log"
)

type launchLayerNode struct {
	instanceID  string
	internalIPs []netip.Addr
}

// The authority identifies the cluster. Only the final UUID identifies an instance.
func launchLayerInstanceID(providerID string) string {
	path, ok := strings.CutPrefix(providerID, "launchlayer://")
	if !ok {
		return ""
	}
	cluster, instance, ok := strings.Cut(path, "/instance/")
	if !ok || len(cluster) != 36 || len(instance) != 36 {
		return ""
	}
	if id, err := uuid.Parse(cluster); err != nil || id == uuid.Nil {
		return ""
	}
	id, err := uuid.Parse(instance)
	if err != nil || id == uuid.Nil {
		return ""
	}
	return id.String()
}

// node-label-init writes quoted Node fields under keys that cannot be labels.
// Never log the snapshot, which may also contain enrollment credentials.
func readLaunchLayerNode(path string) launchLayerNode {
	if path == "" {
		return launchLayerNode{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		log.Logger.Warnw("cannot read node metadata", "error", err)
		return launchLayerNode{}
	}

	var node launchLayerNode
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "#providerID":
			providerID, err := strconv.Unquote(value)
			if err != nil || node.instanceID != "" {
				return launchLayerNode{}
			}
			node.instanceID = launchLayerInstanceID(providerID)
			if node.instanceID == "" {
				return launchLayerNode{}
			}
		case "#internalIP":
			address, err := strconv.Unquote(value)
			if err != nil {
				continue
			}
			if ip, err := netip.ParseAddr(address); err == nil && ip.Is4() && ip.IsGlobalUnicast() {
				node.internalIPs = append(node.internalIPs, ip)
			}
		}
	}
	if node.instanceID == "" {
		return launchLayerNode{}
	}
	return node
}
