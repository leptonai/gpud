// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package command

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLicenses(t *testing.T) {
	app := App()
	var out bytes.Buffer
	app.Writer = &out
	require.NoError(t, app.Run([]string{"gpud", "licenses"}))
	require.Equal(t, "LICENSE\nNOTICE\nTHIRD-PARTY.txt\n", out.String())

	for _, name := range []string{"LICENSE", "NOTICE", "THIRD-PARTY.txt"} {
		t.Run(name, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join("../../..", name))
			require.NoError(t, err)
			out.Reset()
			require.NoError(t, app.Run([]string{"gpud", "licenses", name}))
			require.Equal(t, want, out.Bytes())
		})
	}

	require.ErrorContains(t, app.Run([]string{"gpud", "licenses", "missing"}), "unknown notice")
	require.ErrorContains(t, app.Run([]string{"gpud", "licenses", "LICENSE", "NOTICE"}), "usage:")

	reader, writer := io.Pipe()
	require.NoError(t, reader.Close())
	app.Writer = writer
	require.ErrorIs(t, app.Run([]string{"gpud", "licenses"}), io.ErrClosedPipe)
	require.ErrorIs(t, app.Run([]string{"gpud", "licenses", "LICENSE"}), io.ErrClosedPipe)
	require.NoError(t, writer.Close())
}
