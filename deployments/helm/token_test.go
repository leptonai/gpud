// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

func TestEnrollmentTokenStartup(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	for _, tt := range []struct {
		name, secret, label, want string
		labels                    bool
		unsupported               bool
	}{
		{name: "secret", secret: "synthetic-secret", want: "synthetic-secret"},
		{name: "label", label: "synthetic-label", want: "synthetic-label", labels: true},
		{name: "secret overrides label", secret: "synthetic-secret", label: "synthetic-label", want: "synthetic-secret", labels: true},
		{name: "empty secret falls back to label", label: "synthetic-label", want: "synthetic-label", labels: true},
		{name: "disabled label ignored", label: "synthetic-label"},
		{name: "no credential"},
		{name: "older image with secret fails", secret: "synthetic-secret", unsupported: true},
		{name: "older image with label fails", label: "synthetic-label", labels: true, unsupported: true},
		{name: "older image without credential", unsupported: true},
		{name: "special characters", secret: "synthetic space = $ & / ' \" \\ token\nnewline", want: "synthetic space = $ & / ' \" \\ token\nnewline"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			labelFile := filepath.Join(dir, "labels")
			require.NoError(t, os.WriteFile(labelFile, []byte("gpud.dgxc.lepton.ai/token="+tt.label+"\n"), 0600))
			args := []string{"template", "gpud", "gpud", "--show-only", "templates/daemonset.yaml",
				"--set-string", "gpud.tokenSecret.name=enrollment", "--set-string", "nodeLabelExporter.outputFile=" + labelFile}
			if tt.labels {
				args = append(args, "--set", "nodeLabelExporter.enabled=true")
			}
			rendered, err := exec.Command("helm", args...).Output()
			require.NoError(t, err)
			var ds appsv1.DaemonSet
			require.NoError(t, yaml.Unmarshal(rendered, &ds))
			container := ds.Spec.Template.Spec.Containers[0]
			require.Len(t, container.Command, 3)
			// Execute the rendered wrapper with a substitute binary so assertions
			// cover both its logs and the actual arguments/environment at exec.
			binary := filepath.Join(dir, "gpud")
			stub := `#!/bin/sh
if [ "$1" = up ] && [ "$2" = --help ]; then
  # The compatibility probe must not receive the enrollment credential.
  [ -z "${GPUD_TOKEN:-}" ] || exit 1
  [ "$GPUD_TEST_UNSUPPORTED" = true ] || echo GPUD_TOKEN
  exit 0
fi
printf '%s\000' "$@" > "$GPUD_TEST_DIR/argv"
printf '%s' "${GPUD_TOKEN-}" > "$GPUD_TEST_DIR/token"
printf '%s' "${GPUD_TOKEN+set}" > "$GPUD_TEST_DIR/present"
`
			require.NoError(t, os.WriteFile(binary, []byte(stub), 0700))
			script := container.Command[2]
			require.Equal(t, 1, strings.Count(script, `exec /usr/local/bin/gpud "$@"`))
			script = strings.Replace(script, `exec /usr/local/bin/gpud "$@"`, `exec "$GPUD_TEST_BINARY" "$@"`, 1)
			require.Equal(t, 1, strings.Count(script, `gpud_reads_token /usr/local/bin/gpud`))
			script = strings.Replace(script, `gpud_reads_token /usr/local/bin/gpud`, `gpud_reads_token "$GPUD_TEST_BINARY"`, 1)
			cmd := exec.Command(container.Command[0], container.Command[1], script)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GPUD_TEST_BINARY=" + binary, "GPUD_TEST_DIR=" + dir, "GPUD_TOKEN=" + tt.secret}
			if tt.unsupported {
				cmd.Env = append(cmd.Env, "GPUD_TEST_UNSUPPORTED=true")
			}
			for _, env := range container.Env {
				if env.ValueFrom == nil {
					cmd.Env = append(cmd.Env, env.Name+"="+env.Value)
				} else if env.Name == "GPUD_TOKEN" {
					require.Equal(t, "enrollment", env.ValueFrom.SecretKeyRef.Name)
				}
			}
			output, err := cmd.CombinedOutput()
			if tt.unsupported && (tt.secret != "" || tt.label != "") {
				require.Error(t, err)
				require.Contains(t, string(output), "this gpud image does not read GPUD_TOKEN")
				require.NotContains(t, string(output), "synthetic-")
				require.NoFileExists(t, filepath.Join(dir, "argv"), "incompatible images must not start")
				return
			}
			require.NoError(t, err, "%s", output)
			argv, err := os.ReadFile(filepath.Join(dir, "argv"))
			require.NoError(t, err)
			require.NotContains(t, string(argv), "--token")
			for _, token := range []string{tt.secret, tt.label} {
				if token != "" {
					require.NotContains(t, string(output), token)
					require.NotContains(t, string(argv), token)
				}
			}
			token, err := os.ReadFile(filepath.Join(dir, "token"))
			require.NoError(t, err)
			require.Equal(t, tt.want, string(token))
			present, err := os.ReadFile(filepath.Join(dir, "present"))
			require.NoError(t, err)
			if tt.want == "" {
				require.Empty(t, present)
				require.Contains(t, string(output), "token=<unset>")
			} else {
				require.Equal(t, "set", string(present))
				require.Contains(t, string(output), "token=<set>")
			}
		})
	}
}

func TestRecoveryTokenStartup(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	dir := t.TempDir()
	labelFile := filepath.Join(dir, "labels")
	require.NoError(t, os.WriteFile(labelFile, []byte("example.org/instance=machine-serial\nexample.org/endpoint=untrusted.example\n"), 0600))
	args := []string{"template", "gpud", "gpud", "--show-only", "templates/daemonset.yaml", "--set", "nodeLabelExporter.enabled=true",
		"--set-string", "gpud.endpoint=manager.example", "--set-string", "nodeLabelExporter.outputFile=" + labelFile,
		"--set-string", "nodeLabelExporter.labelKeys.endpoint=example.org/endpoint",
		"--set", "gpud.machineIdOverwrite=false", "--set-string", "nodeLabelExporter.labelKeys.providerInstanceId=example.org/instance", "--set", "gpud.podIdentityRecovery.enabled=true"}
	data, err := exec.Command("helm", args...).Output()
	require.NoError(t, err)
	var ds appsv1.DaemonSet
	require.NoError(t, yaml.Unmarshal(data, &ds))
	projected := false
	for _, vol := range ds.Spec.Template.Spec.Volumes {
		if vol.Name == "login-recovery" {
			require.NotNil(t, vol.Projected)
			token := vol.Projected.Sources[0].ServiceAccountToken
			require.Equal(t, "gpud-machine-proof-recovery", token.Audience)
			require.EqualValues(t, 600, *token.ExpirationSeconds)
			projected = true
		}
	}
	require.True(t, projected)
	main := ds.Spec.Template.Spec.Containers[0]
	stub := filepath.Join(dir, "gpud")
	require.NoError(t, os.WriteFile(stub, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0700))
	cmd := exec.Command("/bin/sh", "-ec", strings.ReplaceAll(main.Command[2], "/usr/local/bin/gpud", stub))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	for _, env := range main.Env {
		if env.ValueFrom == nil {
			cmd.Env = append(cmd.Env, env.Name+"="+env.Value)
		}
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "--instance-id=machine-serial")
	require.Contains(t, string(out), "--endpoint=manager.example")
	require.NotContains(t, string(out), "untrusted.example")
	require.Contains(t, string(out), "--recovery-token-file=/var/run/gpud-recovery/token")
}

func TestRecoveryProjectionAbsentInOlderValues(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	// Simulate a release reusing values from before podIdentityRecovery existed.
	args := []string{"template", "gpud", "gpud", "--show-only", "templates/daemonset.yaml", "--set", "gpud.podIdentityRecovery=null"}
	out, err := exec.Command("helm", args...).CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.NotContains(t, string(out), "login-recovery")
	require.NotContains(t, string(out), "--recovery-token-file=")
}
