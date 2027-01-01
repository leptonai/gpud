// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package processes

import (
	"math"
	"testing"
)

func TestInt32FromUint32(t *testing.T) {
	tests := []struct {
		name   string
		input  uint32
		want   int32
		wantOK bool
	}{
		{name: "zero", input: 0, want: 0, wantOK: true},
		{name: "maximum", input: math.MaxInt32, want: math.MaxInt32, wantOK: true},
		{name: "overflow", input: uint32(math.MaxInt32) + 1, want: 0, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := int32FromUint32(tt.input)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("int32FromUint32(%d) = (%d, %t), want (%d, %t)", tt.input, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}
