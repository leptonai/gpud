// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

func TestHealthValidationChart(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	for _, tc := range []struct {
		name     string
		settings []string
		wantFlag bool
	}{
		{name: "default"},
		{name: "disabled", settings: []string{"--set", "gpud.experimentalHealthValidation=false"}},
		{name: "quoted false", settings: []string{"--set-string", "gpud.experimentalHealthValidation=false"}},
		{name: "canary", settings: []string{"--set", "gpud.experimentalHealthValidation=true"}, wantFlag: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"template", "gpud", "gpud", "--show-only", "templates/daemonset.yaml"}
			out, err := exec.Command("helm", append(args, tc.settings...)...).CombinedOutput()
			require.NoError(t, err, "%s", out)
			var ds appsv1.DaemonSet
			require.NoError(t, yaml.Unmarshal(out, &ds))
			command := ds.Spec.Template.Spec.Containers[0].Command
			require.Len(t, command, 3)
			if tc.wantFlag {
				require.Contains(t, command[2], `set -- "$@" --experimental-health-validation`)
			} else {
				require.NotContains(t, command[2], "--experimental-health-validation")
			}
		})
	}
}
