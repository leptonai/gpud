// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package injectfault

import (
	"errors"
	"flag"
	"io"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"

	pkgkmsgwriter "github.com/leptonai/gpud/pkg/kmsg/writer"
	"github.com/leptonai/gpud/pkg/log"
)

type recordingWriter struct {
	messages []pkgkmsgwriter.KernelMessage
	err      error
}

func (w *recordingWriter) Write(msg *pkgkmsgwriter.KernelMessage) error {
	w.messages = append(w.messages, *msg)
	return w.err
}

func TestCommand(t *testing.T) {
	writeErr := errors.New("kernel write failed")
	tests := []struct {
		name     string
		logLevel string
		writeErr error
		invalid  bool
	}{
		{name: "success", logLevel: "debug"},
		{name: "write error", logLevel: "debug", writeErr: writeErr},
		{name: "invalid log level", logLevel: "invalid-level", invalid: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// SetLogger mutates the logger object, so isolate it before invoking Command.
			originalLogger := log.Logger
			log.Logger = log.CreateLoggerWithConfig(log.DefaultLoggerConfig())
			defer func() { log.Logger = originalLogger }()

			mockey.PatchConvey(tt.name, t, func() {
				writer := &recordingWriter{err: tt.writeErr}
				var paths []string
				mockey.Mock(pkgkmsgwriter.NewWriter).To(func(path string) pkgkmsgwriter.KmsgWriter {
					paths = append(paths, path)
					return writer
				}).Build()

				flags := flag.NewFlagSet("inject-fault-test", flag.ContinueOnError)
				flags.SetOutput(io.Discard)
				flags.String("log-level", "", "")
				flags.String("kernel-log-level", "", "")
				flags.String("kernel-message", "", "")
				require.NoError(t, flags.Parse([]string{
					"--log-level", tt.logLevel,
					"--kernel-log-level", "KERN_WARNING",
					"--kernel-message", "injected test fault",
				}))

				err := Command(cli.NewContext(cli.NewApp(), flags, nil))
				if tt.invalid {
					require.Error(t, err)
					assert.Contains(t, err.Error(), "unrecognized level")
					assert.Empty(t, paths)
					assert.Empty(t, writer.messages)
					return
				}
				if tt.writeErr != nil {
					assert.Same(t, tt.writeErr, err)
				} else {
					assert.NoError(t, err)
				}
				assert.Equal(t, []string{pkgkmsgwriter.DefaultDevKmsg}, paths)
				assert.Equal(t, []pkgkmsgwriter.KernelMessage{{
					Priority: pkgkmsgwriter.KernelMessagePriorityWarning,
					Message:  "injected test fault",
				}}, writer.messages)
			})
		})
	}
}
