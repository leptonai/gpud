// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause
// This file is based on https://github.com/tailscale/tailscale/blob/012933635b43ac41c8ff4340213bdae9abd6d059/clientupdate/clientupdate.go

// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.

package update

import (
	"fmt"

	"github.com/urfave/cli"

	"github.com/leptonai/gpud/pkg/log"
	pkgupdate "github.com/leptonai/gpud/pkg/update"
	"github.com/leptonai/gpud/version"
)

func Command(cliContext *cli.Context) error {
	logLevel := cliContext.String("log-level")
	logFile := cliContext.String("log-file")
	zapLvl, err := log.ParseLogLevel(logLevel)
	if err != nil {
		return err
	}
	log.SetLogger(log.CreateLogger(zapLvl, logFile))

	log.Logger.Debugw("starting update command")

	ver := cliContext.String("next-version")
	if ver == "" {
		var err error
		ver, err = version.DetectLatestVersion()
		if err != nil {
			fmt.Printf("Failed to fetch latest version: %v\n", err)
			return err
		}
	}

	url := cliContext.String("url")
	if url == "" {
		url = version.DefaultURLPrefix
	}

	if err = pkgupdate.UpdateExecutable(ver, url, true); err != nil {
		return err
	}

	fmt.Printf("gpud updated to %s -- please restart gpud to finish the update\n", ver)
	return nil
}

func CommandCheck(cliContext *cli.Context) error {
	logLevel := cliContext.String("log-level")
	logFile := cliContext.String("log-file")
	zapLvl, err := log.ParseLogLevel(logLevel)
	if err != nil {
		return err
	}
	log.SetLogger(log.CreateLogger(zapLvl, logFile))

	log.Logger.Debugw("starting update check command")

	ver, err := version.DetectLatestVersion()
	if err != nil {
		fmt.Printf("failed to detect the latest version: %v\n", err)
		return err
	}

	fmt.Printf("latest version: %s\n", ver)
	return nil
}
