// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package command

import (
	"fmt"

	"github.com/urfave/cli"

	"github.com/leptonai/gpud"
)

func printLicenses(c *cli.Context) error {
	switch c.NArg() {
	case 0:
		files, err := gpud.Notices.ReadDir(".")
		if err != nil {
			return err
		}
		for _, file := range files {
			if _, err := fmt.Fprintln(c.App.Writer, file.Name()); err != nil {
				return err
			}
		}
		return nil
	case 1:
		data, err := gpud.Notices.ReadFile(c.Args().First())
		if err != nil {
			return fmt.Errorf("unknown notice %q (run gpud licenses to list files)", c.Args().First())
		}
		_, err = c.App.Writer.Write(data)
		return err
	default:
		return fmt.Errorf("usage: gpud licenses [FILE]")
	}
}
