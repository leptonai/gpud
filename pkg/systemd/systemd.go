// The service uptime check uses code from Kubernetes node-problem-detector.
// Copyright 2020 The Kubernetes Authors All rights reserved.

// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package systemd provides the common systemd helper functions.
package systemd

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/leptonai/gpud/pkg/file"
	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/process"
)

func SystemdExists() bool {
	p, err := exec.LookPath("systemd")
	if err != nil {
		return false
	}
	return p != ""
}

func SystemctlExists() bool {
	p, err := exec.LookPath("systemctl")
	if err != nil {
		return false
	}
	return p != ""
}

func DaemonReload(ctx context.Context) ([]byte, error) {
	cmdPath, err := exec.LookPath("systemctl")
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, cmdPath, "daemon-reload")
	return cmd.Output()
}

// GetVersion returns the systemd version by running `systemd --version`.
func GetVersion() (string, []string, error) {
	systemdPath, err := file.LocateExecutable("systemd")
	if err != nil {
		return "", nil, err
	}

	p, err := process.New(
		process.WithCommand(systemdPath+" --version"),
		process.WithRunAsBashScript(),
		process.WithRunBashInline(),
	)
	if err != nil {
		return "", nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := p.Start(ctx); err != nil {
		return "", nil, err
	}
	defer func() {
		if err := p.Close(ctx); err != nil {
			log.Logger.Warnw("failed to abort command", "err", err)
		}
	}()

	lines := make([]string, 0)
	if err := process.Read(
		ctx,
		p,
		process.WithReadStdout(),
		process.WithReadStderr(),
		process.WithProcessLine(func(line string) {
			lines = append(lines, line)
		}),
		process.WithWaitForCmd(),
	); err != nil {
		return "", nil, fmt.Errorf("failed to read systemd --version output: %w\n\noutput:\n%s", err, strings.Join(lines, "\n"))
	}

	ver, extra := parseVersion(strings.Join(lines, "\n"))
	return ver, extra, nil
}

func parseVersion(version string) (string, []string) {
	if len(version) == 0 {
		return "", nil
	}

	ver := ""
	extra := make([]string, 0)
	for _, line := range strings.Split(version, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		if ver == "" {
			ver = line
			continue
		}

		extra = append(extra, line)
	}
	return ver, extra
}

// IsActive returns true if the systemd service is active.
// TODO: deprecate this
func IsActive(service string) (bool, error) {
	return IsActiveWithCommand(service, "")
}

// IsActiveWithCommand accepts an optional systemctl command prefix for host queries.
func IsActiveWithCommand(service, command string) (bool, error) {
	p, err := exec.LookPath("systemctl")
	if err != nil && command == "" {
		return false, fmt.Errorf("systemd active check requires systemctl (%w)", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	b, err := systemctlCommand(ctx, p, command, "is-active", service).CombinedOutput()
	cancel()
	if err != nil {
		// e.g., "inactive" with exit status 3
		if strings.Contains(string(b), "inactive") {
			return false, nil
		}
		return false, err
	}
	return strings.TrimSpace(string(b)) == "active", nil
}

const uptimeTimeLayout = "Mon 2006-01-02 15:04:05 MST"

// GetUptime returns the uptime duration of the systemd service.
// Returns nil if the service is not found (thus uptime is not applicable, "n/a").
// ref. https://github.com/kubernetes/node-problem-detector/blob/c4e5400ed6d7ca30d3a803248ae5b55c53557e59/pkg/healthchecker/health_checker_linux.go
func GetUptime(service string) (*time.Duration, error) {
	return GetUptimeWithCommand(service, "")
}

// GetUptimeWithCommand uses the same command prefix as IsActiveWithCommand.
func GetUptimeWithCommand(service, command string) (*time.Duration, error) {
	p, err := exec.LookPath("systemctl")
	if err != nil && command == "" {
		return nil, fmt.Errorf("systemd uptime check requires systemctl (%w)", err)
	}

	// below is copied from https://github.com/kubernetes/node-problem-detector/blob/c4e5400ed6d7ca30d3a803248ae5b55c53557e59/pkg/healthchecker/health_checker_linux.go
	//
	// transition from inactive -> activating and the timestamp is captured.
	// Source : https://www.freedesktop.org/wiki/Software/systemd/dbus/
	// Using ActiveEnterTimestamp resulted in race condition where the service was repeatedly killed by plugin when
	// RestartSec of systemd and invoke interval of plugin got in sync. The service was repeatedly killed in
	// activating state and hence ActiveEnterTimestamp was never updated.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	b, err := systemctlCommand(ctx, p, command, "show", "--property=InactiveExitTimestamp", service).CombinedOutput()
	cancel()
	if err != nil {
		log.Logger.Warnw("failed to get uptime for unit", "unit", service, "output", string(b), "error", err)
		return nil, err
	}

	// e.g.,
	// systemctl show --property=InactiveExitTimestamp abc
	// InactiveExitTimestamp=n/a
	val := strings.Split(string(b), "=")
	if len(val) < 2 {
		return nil, errors.New("could not parse the service uptime time correctly")
	}

	uptimeRaw := strings.TrimSpace(strings.Trim(val[1], "\x0a"))
	if uptimeRaw == "" || uptimeRaw == "n/a" {
		return nil, nil
	}

	uptime, err := parseSystemdUnitUptime(uptimeRaw)
	if err != nil {
		return nil, err
	}
	return &uptime, nil
}

func systemctlCommand(ctx context.Context, path, prefix string, args ...string) *exec.Cmd {
	if prefix == "" {
		return exec.CommandContext(ctx, path, args...)
	}
	// The prefix is operator-provided; arguments remain positional shell parameters.
	return exec.CommandContext(ctx, "bash", append([]string{"-c", prefix + ` "$@"`, "systemctl"}, args...)...)
}

func parseSystemdUnitUptime(s string) (time.Duration, error) {
	// e.g., "Wed 2024-02-28 01:29:39 UTC\x0a": extra text: "\x0a" will fail without trim
	t, err := time.Parse(uptimeTimeLayout, strings.Trim(s, "\x0a"))
	if err != nil {
		return time.Duration(0), err
	}
	return time.Since(t), nil
}
