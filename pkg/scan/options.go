// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scan

import (
	"io"
	"os"

	"github.com/leptonai/gpud/components"
	infinibandclass "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/class"
	infinibandtypes "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
)

type Op struct {
	infinibandClassRootDir       string
	excludedInfinibandDevices    []string
	infinibandExpectedPortStates *infinibandtypes.ExpectedPortStates
	debug                        bool
	jsonWriter                   io.Writer
	experimentalHealthValidation bool
	failureInjector              *components.FailureInjector
}

type OpOption func(*Op)

// WithExperimentalHealthValidation selects health-validation collectors for this scan.
func WithExperimentalHealthValidation(enabled bool) OpOption {
	return func(op *Op) { op.experimentalHealthValidation = enabled }
}

// WithInfinibandExpectedPortStates gives the installed NIC inventory precedence
// over a product profile. A non-nil zero value explicitly disables the threshold.
func WithInfinibandExpectedPortStates(states infinibandtypes.ExpectedPortStates) OpOption {
	return func(op *Op) {
		op.infinibandExpectedPortStates = &states
	}
}

func (op *Op) applyOpts(opts []OpOption) error {
	for _, opt := range opts {
		opt(op)
	}

	if op.infinibandClassRootDir == "" {
		op.infinibandClassRootDir = infinibandclass.DefaultRootDir
	}

	return nil
}

// Specifies the root directory of the InfiniBand class.
func WithInfinibandClassRootDir(p string) OpOption {
	return func(op *Op) {
		op.infinibandClassRootDir = p
	}
}

// WithExcludedInfinibandDevices skips the named devices during port collection.
func WithExcludedInfinibandDevices(devices []string) OpOption {
	return func(op *Op) { op.excludedInfinibandDevices = devices }
}

func WithFailureInjector(injector *components.FailureInjector) OpOption {
	return func(op *Op) {
		op.failureInjector = injector
	}
}

// WithJSONOutput selects JSON output on standard output when enabled.
func WithJSONOutput(enabled bool) OpOption {
	if enabled {
		return WithJSONWriter(os.Stdout)
	}
	return WithJSONWriter(nil)
}

// WithJSONWriter writes the JSON scan report to w. A nil writer selects plain output.
func WithJSONWriter(w io.Writer) OpOption {
	return func(op *Op) {
		op.jsonWriter = w
	}
}

func WithDebug(b bool) OpOption {
	return func(op *Op) {
		op.debug = b
	}
}
