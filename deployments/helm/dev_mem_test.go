// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

func TestHostDevMemMount(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	for _, tc := range []struct {
		name    string
		enabled bool
	}{{"default", false}, {"enabled", true}} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"template", "gpud", "gpud", "--show-only", "templates/daemonset.yaml"}
			if tc.enabled {
				args = append(args, "--set", "gpud.mountHostDevMem=true")
			}
			out, err := exec.Command("helm", args...).Output()
			require.NoError(t, err)
			var ds appsv1.DaemonSet
			require.NoError(t, yaml.Unmarshal(out, &ds))

			hostPaths := map[string]corev1.HostPathVolumeSource{}
			for _, volume := range ds.Spec.Template.Spec.Volumes {
				if volume.HostPath != nil {
					hostPaths[volume.HostPath.Path] = *volume.HostPath
				}
			}
			mounts := map[string]corev1.VolumeMount{}
			for _, mount := range ds.Spec.Template.Spec.Containers[0].VolumeMounts {
				mounts[mount.MountPath] = mount
			}
			require.Contains(t, hostPaths, "/dev")
			require.Contains(t, mounts, "/dev")
			if tc.enabled {
				require.Contains(t, hostPaths, "/dev/mem")
				require.NotNil(t, hostPaths["/dev/mem"].Type)
				require.Equal(t, corev1.HostPathCharDev, *hostPaths["/dev/mem"].Type)
				require.True(t, mounts["/dev/mem"].ReadOnly)
			} else {
				require.NotContains(t, hostPaths, "/dev/mem")
				require.NotContains(t, mounts, "/dev/mem")
			}
		})
	}
}
