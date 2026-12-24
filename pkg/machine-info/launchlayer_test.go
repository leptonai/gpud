// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package machineinfo

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/netutil"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/providers"
)

const (
	testInstanceID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	testProviderID = "launchlayer://aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa/instance/" + testInstanceID
)

func TestLaunchLayerLogin(t *testing.T) {
	const hostIP = "192.0.2.10"
	nodeFile := filepath.Join(t.TempDir(), "node-labels.env")
	t.Setenv("GPUD_NODE_METADATA_FILE", nodeFile)
	const snapshot = "lepton.ai/machine-id=machine-1\nexample.org/physical-id=physical-host\n" +
		"#providerID=\"" + testProviderID + "\"\n#internalIP=\"2001:db8::1\"\n#internalIP=\"" + hostIP + "\"\n"
	require.NoError(t, os.WriteFile(nodeFile, []byte(snapshot), 0600))

	for _, tt := range []struct {
		name     string
		otherNIC apiv1.MachineNetworkInterface
		provider providers.Info
		egress   string
		route    func() (netutil.InterfaceAddr, error)
		wantID   string
		wantIP   string
	}{
		{
			name: "GPU with separate fabric and pod networks", otherNIC: nic("eth1", "10.0.1.2"),
			route: defaultRouteHostIPv4("br0", hostIP), wantID: testInstanceID, wantIP: hostIP,
		},
		{
			name: "CPU with pod network", otherNIC: nic("ovn-k8s-mp0", "192.168.1.2"),
			route: defaultRouteHostIPv4("br0", hostIP), wantID: testInstanceID, wantIP: hostIP,
		},
		{
			name: "configured instance ID wins independently of network selection", otherNIC: nic("eth1", "10.0.1.2"),
			provider: providers.Info{InstanceID: "operator-selected"},
			route:    defaultRouteHostIPv4("br0", hostIP), wantID: "operator-selected", wantIP: hostIP,
		},
		{
			name: "provider private IP wins without IMDS", otherNIC: nic("eth1", "10.0.1.2"),
			provider: providers.Info{PrivateIP: "172.16.1.1"},
			route:    defaultRouteHostIPv4("br0", hostIP), wantID: testInstanceID, wantIP: "172.16.1.1",
		},
		{
			name: "provider metadata wins", otherNIC: nic("eth1", "10.0.1.2"),
			provider: providers.Info{IMDSDetected: true, InstanceID: "imds", PrivateIP: "172.16.1.1", Region: "region"},
			route:    defaultRouteHostIPv4("br0", hostIP), wantID: "imds", wantIP: "172.16.1.1",
		},
		{
			name: "IMDS host without a private IP keeps the normal order", otherNIC: nic("eth1", "10.0.1.2"),
			provider: providers.Info{IMDSDetected: true, InstanceID: "imds", Region: "region"},
			route:    defaultRouteHostIPv4("br0", hostIP), wantID: "imds", wantIP: "10.0.1.2",
		},
		{
			name: "stale InternalIP does not promote another route", otherNIC: nic("eth1", "10.0.1.2"),
			route: defaultRouteHostIPv4("br0", "192.0.2.11"), wantID: testInstanceID, wantIP: "10.0.1.2",
		},
		{
			name: "assigned public IP is excluded", otherNIC: nic("eth1", "10.0.1.2"),
			provider: providers.Info{PublicIP: hostIP},
			route:    defaultRouteHostIPv4("br0", hostIP), wantID: testInstanceID, wantIP: "10.0.1.2",
		},
		{
			name: "egress IP is excluded without public metadata", otherNIC: nic("eth1", "10.0.1.2"),
			egress: hostIP, route: defaultRouteHostIPv4("br0", hostIP), wantID: testInstanceID, wantIP: "10.0.1.2",
		},
		{
			name: "no route still uses the original fallback", otherNIC: nic("eth1", "10.0.1.2"),
			route: noDefaultRouteHostIPv4, wantID: testInstanceID, wantIP: "10.0.1.2",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req, err := createLoginRequest(
				"token", "machine-1", "", "0", &mockNvmlInstance{},
				func() (string, error) { return tt.egress, nil },
				func() *apiv1.MachineLocation { return &apiv1.MachineLocation{Region: "region"} },
				func(nvidianvml.Instance) (*apiv1.MachineInfo, error) {
					return &apiv1.MachineInfo{
						CPUInfo:    &apiv1.MachineCPUInfo{LogicalCores: 8},
						MemoryInfo: &apiv1.MachineMemoryInfo{TotalBytes: 1024},
						NICInfo: &apiv1.MachineNICInfo{PrivateIPInterfaces: []apiv1.MachineNetworkInterface{
							tt.otherNIC, nic("lepton0", "10.50.0.1"),
						}},
					}, nil
				},
				func(string) *providers.Info { return &tt.provider },
				func() (string, error) { return "100Gi", nil },
				func(nvidianvml.Instance) (string, error) { return "0", nil },
				tt.route,
			)
			require.NoError(t, err)
			require.Equal(t, "machine-1", req.MachineID)
			require.Equal(t, tt.wantIP, req.Network.PrivateIP)
			require.Equal(t, tt.wantID, req.ProviderInstanceID)
			require.Equal(t, tt.provider.PublicIP, req.Network.PublicIP)
		})
	}
}

func TestLaunchLayerInstanceID(t *testing.T) {
	const prefix = "launchlayer://aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa/instance/"
	const nilID = "00000000-0000-0000-0000-000000000000"
	require.Equal(t, testInstanceID, launchLayerInstanceID(testProviderID))
	require.Equal(t, testInstanceID, launchLayerInstanceID(prefix+strings.ToUpper(testInstanceID)))
	for _, value := range []string{
		"", "iid-datasource-none", "aws:///us-west-2a/i-123", "other://" + testInstanceID,
		"other://" + testInstanceID + "/instance/" + testInstanceID,
		"launchlayer:///instance/" + testInstanceID,
		"launchlayer://bad/instance/" + testInstanceID,
		"launchlayer://" + nilID + "/instance/" + testInstanceID,
		"launchlayer://" + testInstanceID + "/machine/" + testInstanceID,
		prefix, prefix + nilID, prefix + "physical-host", prefix + strings.Repeat("z", 36),
		prefix + strings.ReplaceAll(testInstanceID, "-", ""),
		testProviderID + "/", testProviderID + "?query", testProviderID + "#fragment",
		" " + testProviderID, testProviderID + "\n",
	} {
		require.Empty(t, launchLayerInstanceID(value), "%q", value)
	}
}

func TestLaunchLayerSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "labels")
	require.Empty(t, readLaunchLayerNode(""))
	require.Empty(t, readLaunchLayerNode(path))
	const provider = "#providerID=\"" + testProviderID + "\"\n"
	const ip = "#internalIP=\"192.0.2.10\"\n"
	for _, contents := range []string{
		"", ip, "providerID=" + testProviderID + "\n" + ip,
		"#providerID=\"aws:///us-west-2a/i-1\"\n" + ip,
		"#providerID=broken\n" + ip, provider + provider + ip,
	} {
		require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
		require.Empty(t, readLaunchLayerNode(path))
	}
	contents := provider + "#internalIP=broken\n"
	for _, value := range []string{"", "invalid", "127.0.0.1", "0.0.0.0", "169.254.1.1", "224.0.0.1", "255.255.255.255", "::1", "2001:db8::1"} {
		contents += "#internalIP=" + strconv.Quote(value) + "\n"
	}
	require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
	require.Equal(t, launchLayerNode{instanceID: testInstanceID}, readLaunchLayerNode(path))
}
