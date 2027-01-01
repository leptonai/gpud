// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package command

import (
	"flag"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
)

func TestAppRunContainerdFlags(t *testing.T) {
	app := App()
	for _, cmd := range app.Commands {
		if cmd.Name != "run" {
			continue
		}
		set := flag.NewFlagSet("run", flag.ContinueOnError)
		for _, f := range cmd.Flags {
			f.Apply(set)
		}
		for _, name := range []string{"containerd-endpoint", "containerd-config-path", "containerd-service-name", "containerd-systemctl-commands"} {
			require.NotNil(t, set.Lookup(name))
			require.Empty(t, set.Lookup(name).DefValue)
		}
		ctx := cli.NewContext(app, set, nil)
		require.Zero(t, ctx.Duration("containerd-dangling-pod-grace-period"))
		require.NoError(t, set.Set("containerd-dangling-pod-grace-period", "10m"))
		require.Equal(t, 10*time.Minute, ctx.Duration("containerd-dangling-pod-grace-period"))
		require.Error(t, set.Set("containerd-dangling-pod-grace-period", "invalid"))
		require.NoError(t, set.Parse([]string{"--containerd-endpoint=unix:///run/k3s/containerd/containerd.sock", "--containerd-service-name=rke2-agent"}))
		return
	}
	t.Fatal("run command missing")
}

func TestAppRunAndUpHaveSessionProtocolFlag(t *testing.T) {
	t.Parallel()

	app := App()
	wantCommands := map[string]bool{"run": false, "up": false}
	for _, cmd := range app.Commands {
		if _, ok := wantCommands[cmd.Name]; !ok {
			continue
		}
		wantCommands[cmd.Name] = true

		var protocolFlag cli.Flag
		for _, candidate := range cmd.Flags {
			if candidate.GetName() == "session-protocol" {
				protocolFlag = candidate
				break
			}
		}
		require.NotNilf(t, protocolFlag, "command %q is missing --session-protocol", cmd.Name)

		set := flag.NewFlagSet(cmd.Name, flag.ContinueOnError)
		protocolFlag.Apply(set)
		ctx := cli.NewContext(app, set, nil)
		require.Equal(t, "auto", ctx.String("session-protocol"))

		require.NoError(t, set.Parse([]string{"--session-protocol", "v2"}))
		ctx = cli.NewContext(app, set, nil)
		require.Equal(t, "v2", ctx.String("session-protocol"))
	}

	for cmdName, found := range wantCommands {
		require.Truef(t, found, "expected command %q to exist", cmdName)
	}
}

func TestAppRunAndUpRefreshSessionTokenDefaultsToFalse(t *testing.T) {
	t.Parallel()

	app := App()
	wantCommands := map[string]bool{"run": false, "up": false}
	for _, cmd := range app.Commands {
		if _, ok := wantCommands[cmd.Name]; !ok {
			continue
		}
		wantCommands[cmd.Name] = true

		var refreshFlag cli.Flag
		for _, candidate := range cmd.Flags {
			if candidate.GetName() == "refresh-session-token" {
				refreshFlag = candidate
				break
			}
		}
		require.NotNilf(t, refreshFlag, "command %q is missing --refresh-session-token", cmd.Name)

		set := flag.NewFlagSet(cmd.Name, flag.ContinueOnError)
		refreshFlag.Apply(set)
		ctx := cli.NewContext(app, set, nil)
		require.False(t, ctx.Bool("refresh-session-token"))

		require.NoError(t, set.Parse([]string{"--refresh-session-token"}))
		ctx = cli.NewContext(app, set, nil)
		require.True(t, ctx.Bool("refresh-session-token"))
	}

	for cmdName, found := range wantCommands {
		require.Truef(t, found, "expected command %q to exist", cmdName)
	}
}

func TestAppRunAndUpHaveRegionFlag(t *testing.T) {
	t.Parallel()

	app := App()
	wantCommands := map[string]bool{"run": false, "up": false}
	for _, cmd := range app.Commands {
		if _, ok := wantCommands[cmd.Name]; !ok {
			continue
		}
		wantCommands[cmd.Name] = true

		var regionFlag cli.Flag
		for _, candidate := range cmd.Flags {
			if candidate.GetName() == "region" {
				regionFlag = candidate
				break
			}
		}
		require.NotNilf(t, regionFlag, "command %q is missing --region", cmd.Name)

		set := flag.NewFlagSet(cmd.Name, flag.ContinueOnError)
		regionFlag.Apply(set)
		ctx := cli.NewContext(app, set, nil)
		require.Empty(t, ctx.String("region"))

		require.NoError(t, set.Parse([]string{"--region", "eu-north-1"}))
		ctx = cli.NewContext(app, set, nil)
		require.Equal(t, "eu-north-1", ctx.String("region"))
	}

	for cmdName, found := range wantCommands {
		require.Truef(t, found, "expected command %q to exist", cmdName)
	}
}

func TestAppHasInfinibandExcludeDevicesFlag(t *testing.T) {
	t.Parallel()

	app := App()

	wantCommands := map[string]bool{
		"run":            false,
		"scan":           false,
		"custom-plugins": false,
	}

	for _, cmd := range app.Commands {
		if _, ok := wantCommands[cmd.Name]; !ok {
			continue
		}

		foundFlag := false
		for _, f := range cmd.Flags {
			if f.GetName() == "infiniband-exclude-devices" {
				foundFlag = true
				break
			}
		}
		require.Truef(t, foundFlag, "command %q is missing --infiniband-exclude-devices", cmd.Name)
		wantCommands[cmd.Name] = true
	}

	for cmdName, foundCmd := range wantCommands {
		require.Truef(t, foundCmd, "expected command %q to exist", cmdName)
	}
}

func TestAppHasOutputFormatFlag(t *testing.T) {
	t.Parallel()

	app := App()

	wantCommands := map[string]bool{
		"machine-info": false,
		"metadata":     false,
		"scan":         false,
	}

	for _, cmd := range app.Commands {
		if _, ok := wantCommands[cmd.Name]; !ok {
			continue
		}

		foundFlag := false
		for _, f := range cmd.Flags {
			if f.GetName() == "output-format" {
				foundFlag = true
				break
			}
		}
		require.Truef(t, foundFlag, "command %q is missing --output-format", cmd.Name)
		wantCommands[cmd.Name] = true
	}

	for cmdName, foundCmd := range wantCommands {
		require.Truef(t, foundCmd, "expected command %q to exist", cmdName)
	}
}

func TestAppUpHasNodeLabelsFlag(t *testing.T) {
	t.Parallel()

	app := App()

	foundUp := false
	for _, cmd := range app.Commands {
		if cmd.Name != "up" {
			continue
		}

		foundUp = true
		require.Contains(t, cmd.UsageText, "--node-labels")

		foundFlag := false
		for _, f := range cmd.Flags {
			if f.GetName() != "node-labels" {
				continue
			}

			foundFlag = true
			usage := nodeLabelsFlagUsage(f)
			require.Contains(t, usage, "JSON object")
			require.Contains(t, usage, "user.node.lepton.ai/")
			require.Contains(t, usage, "{}")
		}

		require.True(t, foundFlag, "up command is missing --node-labels")
	}

	require.True(t, foundUp, "expected command %q to exist", "up")
}

func nodeLabelsFlagUsage(flag cli.Flag) string {
	switch typed := flag.(type) {
	case cli.StringFlag:
		return typed.Usage
	case *cli.StringFlag:
		return typed.Usage
	default:
		return strings.TrimSpace(flag.String())
	}
}

func TestExperimentalHealthValidationFlag(t *testing.T) {
	for _, name := range []string{"up", "run", "scan"} {
		for _, args := range [][]string{nil, {"--experimental-health-validation"}, {"--experimental-health-validation=false"}} {
			app := App()
			found := false
			for _, command := range app.Commands {
				if command.Name != name {
					continue
				}
				found = true
				set := flag.NewFlagSet(name, flag.ContinueOnError)
				for _, f := range command.Flags {
					f.Apply(set)
				}
				require.NotNil(t, set.Lookup("experimental-health-validation"))
				require.Equal(t, "false", set.Lookup("experimental-health-validation").DefValue)
				require.NoError(t, set.Parse(args))
				require.Equal(t, len(args) == 1 && args[0] == "--experimental-health-validation", cli.NewContext(app, set, nil).Bool("experimental-health-validation"))
			}
			require.True(t, found)
		}
	}
}
