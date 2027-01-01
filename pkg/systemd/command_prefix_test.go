// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package systemd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestServiceCommandPrefix(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "systemctl")
	// Both operations must address the selected unit through the supplied prefix.
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
case "$1" in
is-active)
  [ "$2" = rke2-agent ] || exit 1
  printf 'active\n'
  ;;
show)
  [ "$2" = --property=InactiveExitTimestamp ] && [ "$3" = rke2-agent ] || exit 1
  printf 'InactiveExitTimestamp=Mon 2020-01-06 15:04:05 UTC\n'
  ;;
*) exit 1 ;;
esac
`), 0700))
	prefix := "sh '" + script + "'"
	active, err := IsActiveWithCommand("rke2-agent", prefix)
	require.NoError(t, err)
	require.True(t, active)
	uptime, err := GetUptimeWithCommand("rke2-agent", prefix)
	require.NoError(t, err)
	require.NotNil(t, uptime)
	require.Greater(t, *uptime, time.Hour)
	_, err = IsActiveWithCommand("containerd", prefix)
	require.Error(t, err)
	_, err = GetUptimeWithCommand("containerd", prefix)
	require.Error(t, err)
}

func TestSystemdCommandOutput(t *testing.T) {
	dir := t.TempDir()
	systemd := filepath.Join(dir, "systemd")
	require.NoError(t, os.WriteFile(systemd, []byte(`#!/bin/sh
[ "$#" -eq 1 ] && [ "$1" = --version ] || exit 1
printf 'systemd 252\n+PAM +AUDIT\n'
`), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	version, extra, err := GetVersion()
	require.NoError(t, err)
	require.Equal(t, "systemd 252", version)
	require.Equal(t, []string{"+PAM +AUDIT"}, extra)

	systemctl := filepath.Join(dir, "systemctl")
	require.NoError(t, os.WriteFile(systemctl, []byte(`#!/bin/sh
[ "$#" -eq 3 ] && [ "$1" = show ] && [ "$2" = --property=InactiveExitTimestamp ] && [ "$3" = test-service ] || exit 1
printf 'InactiveExitTimestamp=invalid timestamp\n'
`), 0700))
	prefix := "sh '" + strings.ReplaceAll(systemctl, "'", "'\\''") + "'"
	uptime, err := GetUptimeWithCommand("test-service", prefix)
	require.Nil(t, uptime)
	var parseErr *time.ParseError
	require.ErrorAs(t, err, &parseErr)
}

func TestGetVersionCommandFailure(t *testing.T) {
	dir := t.TempDir()
	systemd := filepath.Join(dir, "systemd")
	require.NoError(t, os.WriteFile(systemd, []byte(`#!/bin/sh
[ "$#" -eq 1 ] && [ "$1" = --version ] || exit 1
printf 'version query failed deliberately\n'
exit 7
`), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	version, extra, err := GetVersion()
	require.Error(t, err)
	require.Empty(t, version)
	require.Nil(t, extra)
	require.ErrorContains(t, err, "failed to read systemd --version output")
	require.ErrorContains(t, err, "version query failed deliberately")
}
