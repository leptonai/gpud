// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package product

import "testing"

func TestRubinHealthRulesEnabled(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "empty", value: "", want: false},
		{name: "enabled", value: "true", want: true},
		{name: "uppercase", value: "TRUE", want: false},
		{name: "numeric", value: "1", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvEnableRubinHealthRules, tc.value)
			if got := RubinHealthRulesEnabled(); got != tc.want {
				t.Errorf("RubinHealthRulesEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}
