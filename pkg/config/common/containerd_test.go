// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package common

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContainerdConfig(t *testing.T) {
	var zero ContainerdConfig
	require.True(t, zero.IsZero())
	require.NoError(t, zero.Validate())
	resolved := zero.WithDefaults()
	require.Equal(t, DefaultContainerdEndpoint, resolved.Endpoint)
	require.Equal(t, DefaultContainerdConfigPath, resolved.ConfigPath)
	require.Equal(t, "containerd", resolved.ServiceName)
	p, err := zero.SocketPath()
	require.NoError(t, err)
	require.Equal(t, "/run/containerd/containerd.sock", p)
	for _, endpoint := range []string{"tcp://localhost:1234", "unix://host/socket", "unix:relative", "unix:///", "unix:///socket?query", "unix:///socket#fragment", "unix:///foo%2fbar", "unix:/socket"} {
		t.Run(endpoint, func(t *testing.T) { require.Error(t, (ContainerdConfig{Endpoint: endpoint}).Validate()) })
	}
	t.Run("malformed endpoint escape", func(t *testing.T) {
		cfg := ContainerdConfig{Endpoint: "unix:///run/containerd/%zz.sock"}
		path, err := cfg.SocketPath()
		require.Empty(t, path)
		require.ErrorContains(t, err, "invalid containerd endpoint")
		require.ErrorContains(t, err, "invalid URL escape")
		err = cfg.Validate()
		require.ErrorContains(t, err, "invalid containerd endpoint")
	})
	require.Error(t, (ContainerdConfig{ConfigPath: "relative.toml"}).Validate())
	require.Error(t, (ContainerdConfig{ServiceName: "--help"}).Validate())
	require.Error(t, (ContainerdConfig{ServiceName: "rke2-agent; exit 0"}).Validate())
	require.Error(t, (ContainerdConfig{ServiceName: "rke2-agent,"}).Validate())
	require.Error(t, (ContainerdConfig{ServiceName: "rke2-agent,--help"}).Validate())
	units := ContainerdConfig{ServiceName: "rke2-agent, rke2-server"}
	require.NoError(t, units.Validate())
	require.Equal(t, []string{"rke2-agent", "rke2-server"}, units.ServiceNames())
	require.Equal(t, []string{"containerd"}, zero.ServiceNames())
	cfg := ContainerdConfig{Endpoint: "unix:///run/k3s/containerd/containerd.sock", ServiceName: "rke2-agent.service"}
	require.NoError(t, cfg.Validate())
	require.False(t, cfg.IsZero())
	p, err = cfg.SocketPath()
	require.NoError(t, err)
	require.Equal(t, "/run/k3s/containerd/containerd.sock", p)
}
