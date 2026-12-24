// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"text/template"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

func TestNodeMetadataStartup(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "labels")
	render := func(enabled bool) appsv1.DaemonSet {
		t.Helper()
		data, err := exec.Command("helm", "template", "gpud", "gpud", "--show-only", "templates/daemonset.yaml",
			"--set", "nodeLabelExporter.enabled="+strconv.FormatBool(enabled), "--set-string", "nodeLabelExporter.outputFile="+file,
			"--set-string", "nodeLabelExporter.labelKeys.machineId=lepton.ai/machine-id",
			"--set-string", "nodeLabelExporter.labelKeys.providerInstanceId=example.org/instance").Output()
		require.NoError(t, err)
		var ds appsv1.DaemonSet
		require.NoError(t, yaml.Unmarshal(data, &ds))
		return ds
	}
	pod := render(true).Spec.Template.Spec
	require.Len(t, pod.InitContainers, 1)
	init := pod.InitContainers[0]
	require.Equal(t, "node-label-init", init.Name)
	// Capture the exact template passed through the shell to kubectl, then
	// execute it on Node-shaped input without connecting to a cluster.
	capture := `kubectl() {
  [ "$#" = 5 ] && [ "$1 $2 $3 $4" = "get node test-node -o" ] || exit 1
  printf '%s' "${5#go-template=}"
}
sleep() { exit 1; }
`
	cmd := exec.Command(init.Command[0], init.Command[1], capture+init.Command[2])
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "NODE_NAME=test-node", "OUTPUT_FILE=" + file}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	tmpl, err := template.New("node").Parse(string(raw))
	require.NoError(t, err)

	binary := filepath.Join(dir, "gpud")
	stub := `#!/bin/sh
if [ "$2" = --help ]; then
  [ -z "${GPUD_TOKEN:-}" ] || exit 1
  case "$1" in
    up) echo GPUD_TOKEN ;;
    run) if [ "$OLD" = false ]; then echo GPUD_NODE_METADATA_FILE; fi ;;
    *) exit 1 ;;
  esac
  exit 0
fi
printf 'path=%s\n' "${GPUD_NODE_METADATA_FILE:-}"
printf '%s\n' "$@"
`
	require.NoError(t, os.WriteFile(binary, []byte(stub), 0700))
	const prefix = "launchlayer://aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa/instance/"
	const providerID = prefix + "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	for _, tc := range []struct {
		name, provider, label       string
		disabled, old, wantMetadata bool
	}{
		{name: "LaunchLayer", provider: providerID, wantMetadata: true},
		{name: "uppercase UUID", provider: prefix + "BBBBBBBB-BBBB-4BBB-8BBB-BBBBBBBBBBBB", wantMetadata: true},
		{name: "explicit instance label", provider: providerID, label: "configured", wantMetadata: true},
		{name: "incompatible binary", provider: providerID, old: true, wantMetadata: true},
		{name: "invalid cluster UUID", provider: strings.Replace(providerID, "aaaaaaaa", "zzzzzzzz", 1), old: true},
		{name: "nil instance UUID", provider: prefix + "00000000-0000-0000-0000-000000000000", old: true},
		{name: "unexpected suffix", provider: providerID + "?query", old: true},
		{name: "embedded newline", provider: providerID + "\nexample.org/instance=injected", old: true},
		{name: "unrelated provider", provider: "aws:///us-west-2a/i-123", label: "configured", old: true},
		{name: "missing provider", old: true},
		{name: "provider cannot forge labels", provider: "unknown://x\nexample.org/instance=injected\n#providerID=\"" + providerID + "\""},
		{name: "disabled exporter ignores stale file", provider: providerID, disabled: true, old: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			labels := map[string]string{"lepton.ai/machine-id": "machine-1", "example.org/physical-id": "physical"}
			if tc.label != "" {
				labels["example.org/instance"] = tc.label
			}
			spec := map[string]string{}
			if tc.provider != "" {
				spec["providerID"] = tc.provider
			}
			var snapshot bytes.Buffer
			err := tmpl.Execute(&snapshot, map[string]any{
				"metadata": map[string]any{"labels": labels}, "spec": spec,
				"status": map[string]any{"addresses": []map[string]string{
					{"type": "ExternalIP", "address": "203.0.113.7"},
					{"type": "InternalIP", "address": "2001:db8::1"},
					{"type": "InternalIP", "address": "192.0.2.10"},
				}},
			})
			require.NoError(t, err)
			require.NotContains(t, snapshot.String(), "203.0.113.7")
			if tc.wantMetadata {
				require.Contains(t, snapshot.String(), "#providerID=\""+tc.provider+"\"\n#internalIP=\"2001:db8::1\"\n#internalIP=\"192.0.2.10\"\n")
			}
			require.NoError(t, os.WriteFile(file, snapshot.Bytes(), 0600))
			main := pod.Containers[0]
			if tc.disabled {
				main = render(false).Spec.Template.Spec.Containers[0]
			}
			cmd := exec.Command(main.Command[0], main.Command[1], strings.ReplaceAll(main.Command[2], "/usr/local/bin/gpud", binary))
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GPUD_TOKEN=synthetic-token", "GPUD_NODE_METADATA_FILE=stale", "OLD=" + strconv.FormatBool(tc.old)}
			for _, env := range main.Env {
				if env.ValueFrom == nil {
					cmd.Env = append(cmd.Env, env.Name+"="+env.Value)
				}
			}
			out, err := cmd.CombinedOutput()
			output := string(out)
			require.NotContains(t, output, "synthetic-token")
			if tc.old && tc.wantMetadata {
				require.Error(t, err)
				require.Contains(t, output, "LaunchLayer")
				require.NotContains(t, output, "path=")
				return
			}
			require.NoError(t, err, "%s", output)
			wantPath := ""
			if tc.wantMetadata {
				wantPath = file
			}
			require.Contains(t, output, "path="+wantPath+"\n")
			require.Equal(t, !tc.disabled, strings.Contains(output, "--machine-id=machine-1\n"))
			if tc.label == "" {
				require.NotContains(t, output, "--instance-id=")
			} else {
				require.Contains(t, output, "--instance-id="+tc.label+"\n")
			}
		})
	}
}
