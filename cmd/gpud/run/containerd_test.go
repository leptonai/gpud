// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
)

func TestContainerdConfigFromCLI(t *testing.T) {
	set := flag.NewFlagSet("run", flag.ContinueOnError)
	for _, name := range []string{"containerd-endpoint", "containerd-config-path", "containerd-service-name", "containerd-systemctl-commands"} {
		set.String(name, "", "")
	}
	ctx := cli.NewContext(nil, set, nil)
	cfg, err := containerdConfigFromCLI(ctx)
	require.NoError(t, err)
	require.True(t, cfg.IsZero())
	require.NoError(t, set.Parse([]string{
		"--containerd-endpoint=unix:///run/k3s/containerd/containerd.sock",
		"--containerd-config-path=/var/lib/rancher/rke2/agent/etc/containerd/config.toml",
		"--containerd-service-name=rke2-agent",
		"--containerd-systemctl-commands=nsenter --target 1 --mount -- systemctl",
	}))
	cfg, err = containerdConfigFromCLI(ctx)
	require.NoError(t, err)
	require.Equal(t, "unix:///run/k3s/containerd/containerd.sock", cfg.Endpoint)
	require.Equal(t, "/var/lib/rancher/rke2/agent/etc/containerd/config.toml", cfg.ConfigPath)
	require.Equal(t, "rke2-agent", cfg.ServiceName)
	require.Equal(t, "nsenter --target 1 --mount -- systemctl", cfg.SystemctlCommands)
	require.NoError(t, set.Set("containerd-endpoint", "tcp://localhost:1234"))
	_, err = containerdConfigFromCLI(ctx)
	require.Error(t, err)
}

func TestCommandRejectsNegativeDanglingPodGrace(t *testing.T) {
	set := flag.NewFlagSet("run", flag.ContinueOnError)
	set.String("log-level", "info", "")
	set.Duration("containerd-dangling-pod-grace-period", -time.Second, "")
	err := Command(cli.NewContext(nil, set, nil))
	require.ErrorContains(t, err, "containerd-dangling-pod-grace-period must not be negative")
}

func TestCommandRejectsInvalidContainerdEndpoint(t *testing.T) {
	t.Setenv("GPUD_TOKEN", "")
	set := flag.NewFlagSet("run", flag.ContinueOnError)
	set.String("log-level", "info", "")
	set.String("containerd-endpoint", "tcp://localhost:1234", "")

	err := Command(cli.NewContext(nil, set, nil))
	require.ErrorContains(t, err, "containerd endpoint must be unix:///absolute/socket/path")
	require.ErrorContains(t, err, "tcp://localhost:1234")
}
