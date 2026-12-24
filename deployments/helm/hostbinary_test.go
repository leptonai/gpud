package helm

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

// hostBinaryStub stands in for GPUd. "update" rewrites the stub's own version
// line, the way GPUd replaces its own executable. The CLI parses flags before
// handling --help, including hidden flags.
const hostBinaryStub = `#!/bin/sh
# Model a node directory that cannot run programs (a noexec mount).
case "$0" in "${GPUD_TEST_NOEXEC_DIR:-/nonexistent}"/*) exit 126 ;; esac
VERSION=@VERSION@
case "${1:-}" in
--version)
  echo "gpud version $VERSION"
  exit 0
  ;;
up)
  [ -z "${GPUD_TOKEN:-}" ] || { echo "token present during help probe" >&2; exit 1; }
  if [ "${GPUD_TEST_LONG_HELP:-}" = true ]; then
    # More than a full pipe follows the option. A short-circuiting grep
    # closes its input and the help producer receives SIGPIPE under bash.
    exec awk 'BEGIN { print "--token (GPUD_TOKEN)"; for (i = 0; i < 8192; i++) print "  --another-option   additional trailing help text" }'
  fi
  case "$VERSION" in
  v0.13.* | v0.14.0 | v0.14.0-* | *-notoken) ;;
  *) echo GPUD_TOKEN ;;
  esac
  exit 0
  ;;
update)
  printf '%s\n' "$*" >> "$GPUD_TEST_DIR/update"
  next=""
  for arg in "$@"; do
    case "$arg" in --next-version=*) next="${arg#--next-version=}" ;; esac
  done
  # The wrapper must always pass a version: without one, GPUd picks the
  # release track from its own version instead of the stable track.
  [ -n "$next" ] || exit 3
  if [ "${GPUD_TEST_UPDATE_FAIL:-}" = true ]; then
    # Leave a changed binary behind, so the test shows that the wrapper
    # restores the image binary after a failed install.
    next=v0.0.0-partial
  fi
  sed "s/^VERSION=.*/VERSION=$next/" "$0" > "$0.new"
  chmod 0755 "$0.new"
  mv -f "$0.new" "$0"
  if [ "${GPUD_TEST_UPDATE_FAIL:-}" = true ]; then
    touch "$0.new"
    exit 1
  fi
  exit 0
  ;;
esac
case "$VERSION" in
v0.13.* | v0.14.[0-3] | v0.14.[0-3]-*)
  for arg in "$@"; do
    case "$arg" in
    --recovery-token-file=* | --instance-id=*)
      echo "flag provided but not defined: ${arg%%=*}" >&2
      exit 1
      ;;
    esac
  done
  ;;
esac
for arg in "$@"; do
  case "$VERSION/$arg" in v0.14.[0-5]/--experimental-health-validation) echo "unknown flag --experimental-health-validation" >&2; exit 1 ;; esac
done
for arg in "$@"; do
  if [ "$arg" = --help ]; then
    [ -z "${GPUD_TOKEN:-}" ] || { echo "token present during help probe" >&2; exit 1; }
    case "$VERSION" in v0.13.* | v0.14.*) ;; *) echo GPUD_NODE_METADATA_FILE ;; esac
    exit 0
  fi
done
printf '%s' "${GPUD_TOKEN:-}" > "$GPUD_TEST_DIR/exec-token"
printf '%s\n' "$0" > "$GPUD_TEST_DIR/exec"
printf '%s\n' "$@" > "$GPUD_TEST_DIR/argv"
`

// curlStub serves the stable_latest.txt lookup.
const curlStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GPUD_TEST_DIR/curl"
printf '%s\n' "${GPUD_TEST_LATEST:-0.98.0}"
[ "${GPUD_TEST_CURL_FAIL:-}" != true ] || exit 22
`

func writeHostBinaryStub(t *testing.T, path, version string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	stub := strings.Replace(hostBinaryStub, "@VERSION@", version, 1)
	require.NoError(t, os.WriteFile(path, []byte(stub), mode))
}

func stubVersion(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	m := regexp.MustCompile(`(?m)^VERSION=(\S+)$`).FindSubmatch(b)
	require.NotNil(t, m, "no version in %s", path)
	return string(m[1])
}

func renderDaemonSet(t *testing.T, set ...string) (appsv1.DaemonSet, error) {
	t.Helper()
	args := []string{"template", "gpud", "gpud", "--show-only", "templates/daemonset.yaml"}
	for _, s := range set {
		args = append(args, "--set", s)
	}
	// Keep stderr out of the YAML: helm writes warnings there.
	out, err := exec.Command("helm", args...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return appsv1.DaemonSet{}, &renderError{string(exitErr.Stderr)}
		}
		return appsv1.DaemonSet{}, err
	}
	var ds appsv1.DaemonSet
	require.NoError(t, yaml.Unmarshal(out, &ds))
	return ds, nil
}

type renderError struct{ out string }

func (e *renderError) Error() string { return e.out }

func TestHostBinaryStartup(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	const imageVersion = "0.15.0"
	for _, tt := range []struct {
		name         string
		set          []string
		image        string
		portablePath bool
		pipefail     bool
		wantFailure  string
		// existing is the node copy before the start: "" for none, "broken" for
		// a copy that cannot run, or a version.
		existing   string
		stateFile  bool
		updateFail bool
		noexec     bool
		env        []string
		// labels is the node label file that the label exporter writes.
		labels string

		wantArg         string
		wantCurl        bool
		wantHostVersion string
		wantImageExec   bool
		wantSelfUpdate  bool
		wantUpdate      string
		wantLog         string
	}{
		{
			name:            "new node keeps the image version by default",
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
		},
		{
			name:            "new node installs the latest stable release",
			set:             []string{"gpud.hostBinary.newNodeVersion=latest"},
			wantCurl:        true,
			wantHostVersion: "v0.98.0",
			wantSelfUpdate:  true,
			wantUpdate:      "update --next-version=v0.98.0",
		},
		{
			name:            "new node skips the download when the image is already the latest",
			set:             []string{"gpud.hostBinary.newNodeVersion=latest"},
			env:             []string{"GPUD_TEST_LATEST=v0.15.0"},
			wantCurl:        true,
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
		},
		{
			name:            "new node keeps the image when the latest stable release is older",
			set:             []string{"gpud.hostBinary.newNodeVersion=latest"},
			env:             []string{"GPUD_TEST_LATEST=0.13.12"},
			wantCurl:        true,
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "keeping newer image binary 0.15.0",
		},
		{
			name:            "new node keeps the image binary when the latest release cannot be read",
			set:             []string{"gpud.hostBinary.newNodeVersion=latest"},
			env:             []string{"GPUD_TEST_CURL_FAIL=true"},
			wantCurl:        true,
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "could not read the latest stable GPUd release; keeping the image binary",
		},
		{
			name:            "new node rejects a malformed latest release",
			set:             []string{"gpud.hostBinary.newNodeVersion=latest"},
			env:             []string{"GPUD_TEST_LATEST=<html>$(id)"},
			wantCurl:        true,
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "could not read the latest stable GPUd release; keeping the image binary",
		},
		{
			name:            "new node rejects a malformed version with internal whitespace",
			set:             []string{"gpud.hostBinary.newNodeVersion=latest"},
			env:             []string{"GPUD_TEST_LATEST=0.9 8.0"},
			wantCurl:        true,
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "could not read the latest stable GPUd release; keeping the image binary",
		},
		{
			name:            "new node installs a pinned release",
			set:             []string{"gpud.hostBinary.newNodeVersion=v0.15.1"},
			wantHostVersion: "v0.15.1",
			wantSelfUpdate:  true,
			wantUpdate:      "update --next-version=v0.15.1",
		},
		{
			name:            "new node restores the image binary when the download fails",
			set:             []string{"gpud.hostBinary.newNodeVersion=latest"},
			updateFail:      true,
			wantCurl:        true,
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantUpdate:      "update --next-version=v0.98.0",
			wantLog:         "could not install GPUd v0.98.0; keeping the image binary",
		},
		{
			name:            "node that ran GPUd before hostBinary keeps the image version",
			set:             []string{"gpud.hostBinary.newNodeVersion=latest"},
			stateFile:       true,
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "keeping the image binary 0.15.0 on a previously registered node",
		},
		{
			name:            "existing older copy is kept across an image bump",
			set:             []string{"gpud.hostBinary.newNodeVersion=latest"},
			existing:        "v0.14.5",
			stateFile:       true,
			wantHostVersion: "v0.14.5",
			wantSelfUpdate:  true,
		},
		{
			name:            "existing newer copy is kept",
			existing:        "v0.16.0",
			wantHostVersion: "v0.16.0",
			wantSelfUpdate:  true,
		},
		{
			name:            "copy that does not read GPUD_TOKEN is replaced with the image binary",
			existing:        "v0.16.0-notoken",
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "installing the image binary",
		},
		{
			name:            "pod identity recovery replaces a copy that predates --recovery-token-file",
			set:             []string{"gpud.podIdentityRecovery.enabled=true"},
			existing:        "v0.14.3",
			wantArg:         "--recovery-token-file=/var/run/gpud-recovery/token",
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "installing the image binary",
		},
		{
			name:            "pod identity recovery keeps a copy that reads --recovery-token-file",
			set:             []string{"gpud.podIdentityRecovery.enabled=true"},
			existing:        "v0.14.4",
			wantArg:         "--recovery-token-file=/var/run/gpud-recovery/token",
			wantHostVersion: "v0.14.4",
			wantSelfUpdate:  true,
		},
		{
			name:            "new node repairs a pinned release that predates --recovery-token-file",
			set:             []string{"gpud.podIdentityRecovery.enabled=true", "gpud.hostBinary.newNodeVersion=v0.14.3"},
			wantUpdate:      "update --next-version=v0.14.3",
			wantArg:         "--recovery-token-file=/var/run/gpud-recovery/token",
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "installing the image binary",
		},
		{
			name:            "LaunchLayer replaces a copy that ignores node metadata",
			set:             []string{"nodeLabelExporter.enabled=true"},
			labels:          "#providerID=\"launchlayer://aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa/instance/bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb\"\n",
			existing:        "v0.14.5",
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "installing the image binary",
		},
		{
			name:            "malformed LaunchLayer ID keeps a compatible older copy",
			set:             []string{"nodeLabelExporter.enabled=true"},
			labels:          "#providerID=\"launchlayer://bad/instance/invalid\"\n",
			existing:        "v0.14.5",
			wantHostVersion: "v0.14.5",
			wantSelfUpdate:  true,
		},
		{
			name:            "other provider IDs keep a compatible older copy",
			set:             []string{"nodeLabelExporter.enabled=true"},
			labels:          "#providerID=\"aws:///us-east-1a/i-123\"\n",
			existing:        "v0.14.5",
			wantHostVersion: "v0.14.5",
			wantSelfUpdate:  true,
		},
		{
			name:            "instance ID label replaces a copy that predates --instance-id",
			set:             []string{"nodeLabelExporter.enabled=true"},
			env:             []string{"GPUD_INSTANCE_ID_LABEL_KEY=example.com/instance-id"},
			labels:          "example.com/instance-id=i-0123\n",
			existing:        "v0.14.3",
			wantArg:         "--instance-id=i-0123",
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "installing the image binary",
		},
		{
			name:            "instance ID label key without the label keeps an older copy",
			set:             []string{"nodeLabelExporter.enabled=true"},
			env:             []string{"GPUD_INSTANCE_ID_LABEL_KEY=example.com/instance-id"},
			labels:          "example.com/other=value\n",
			existing:        "v0.14.3",
			wantHostVersion: "v0.14.3",
			wantSelfUpdate:  true,
		},
		{
			name:            "broken copy is replaced with the image binary",
			existing:        "broken",
			wantHostVersion: imageVersion,
			wantSelfUpdate:  true,
			wantLog:         "installing the image binary",
		},
		{
			name:           "noexec node runs the image binary with self-update off",
			existing:       "v0.16.0",
			noexec:         true,
			wantImageExec:  true,
			wantSelfUpdate: false,
			wantLog:        "running the image binary with self-update off",
		},
		{
			name:   "new noexec node runs the image binary with self-update off",
			set:    []string{"gpud.hostBinary.newNodeVersion=latest"},
			noexec: true,

			wantImageExec:  true,
			wantSelfUpdate: false,
			wantLog:        "running the image binary with self-update off",
		},
		{
			name:            "reinstallFromImage replaces the copy with self-update off",
			set:             []string{"gpud.hostBinary.reinstallFromImage=true"},
			existing:        "v0.16.0",
			wantHostVersion: imageVersion,
			wantSelfUpdate:  false,
			wantLog:         "gpud.hostBinary.reinstallFromImage is set",
		},
		{
			name:            "pinned release matches unprefixed Docker binary",
			set:             []string{"gpud.hostBinary.newNodeVersion=v0.15.0"},
			wantHostVersion: imageVersion, wantSelfUpdate: true,
		},
		{
			name:     "unsupported experimental flag repairs the host binary",
			set:      []string{"gpud.experimentalHealthValidation=true"},
			existing: "v0.14.5", wantHostVersion: imageVersion, wantSelfUpdate: true, wantArg: "--experimental-health-validation",
		},
		{
			name:     "token probe drains multiline help under pipefail",
			pipefail: true, env: []string{"GPUD_TEST_LONG_HELP=true"},
			wantSelfUpdate: true, wantHostVersion: imageVersion,
		},
		{
			name:  "stable release replaces prerelease without timeout",
			image: "0.15.0-rc.1", portablePath: true, set: []string{"gpud.hostBinary.newNodeVersion=latest"},
			env: []string{"GPUD_TEST_LATEST= \tv0.15.0 \t\r"}, wantCurl: true, wantSelfUpdate: true,
			wantHostVersion: "v0.15.0", wantUpdate: "update --next-version=v0.15.0",
		},
		{
			name:  "older stable release preserves newer prerelease without dpkg",
			image: "v0.15.0-rc.1", portablePath: true, set: []string{"gpud.hostBinary.newNodeVersion=latest"},
			env: []string{"GPUD_TEST_LATEST=v0.9.14"}, wantCurl: true, wantSelfUpdate: true,
			wantHostVersion: "v0.15.0-rc.1", wantLog: "keeping newer image binary",
		},
		{
			name: "reject multiline stable response", set: []string{"gpud.hostBinary.newNodeVersion=latest"},
			env: []string{"GPUD_TEST_LATEST=v0.16.0\nv0.17.0"}, wantCurl: true, wantSelfUpdate: true, wantHostVersion: imageVersion,
			wantLog: "could not read the latest stable GPUd release",
		},
		{
			name: "image cannot parse configured flags", image: "v0.14.5", set: []string{"gpud.experimentalHealthValidation=true"},
			wantFailure: "unknown flag --experimental-health-validation", wantLog: "run --help failed with the configured flags",
		},
		{
			name: "image cannot enroll", image: "v0.16.0-notoken", wantFailure: "up --help does not advertise GPUD_TOKEN",
		},
		{
			name: "copy failure leaves no partial binary",
			env:  []string{"GPUD_TEST_COPY_FAIL=true"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set := append([]string{
				"gpud.hostBinary.enabled=true",
				"gpud.enableAutoUpdate=true",
				"gpud.autoUpdateExitCode=42",
				"gpud.tokenSecret.name=enrollment",
			}, tt.set...)
			ds, err := renderDaemonSet(t, set...)
			require.NoError(t, err)
			container := ds.Spec.Template.Spec.Containers[0]
			require.Len(t, container.Command, 3)

			dir := t.TempDir()
			imageBin := filepath.Join(dir, "image", "gpud")
			hostBin := filepath.Join(dir, "host", "bin", "gpud")
			stateFile := filepath.Join(dir, "host", "gpud.state")
			version := tt.image
			if version == "" {
				version = imageVersion
			}
			writeHostBinaryStub(t, imageBin, version, 0o755)
			switch tt.existing {
			case "":
			case "broken":
				// Cannot run, like a truncated copy.
				writeHostBinaryStub(t, hostBin, "v0.16.0", 0o644)
			default:
				writeHostBinaryStub(t, hostBin, tt.existing, 0o755)
			}
			if tt.stateFile {
				require.NoError(t, os.MkdirAll(filepath.Dir(stateFile), 0o755))
				require.NoError(t, os.WriteFile(stateFile, nil, 0o600))
			}

			script := container.Command[2]
			for old, repl := range map[string]string{
				"GPUD_IMAGE_BIN=/usr/local/bin/gpud\n":       "GPUD_IMAGE_BIN=" + imageBin + "\n",
				"GPUD_HOST_BIN=/var/lib/gpud/bin/gpud\n":     "GPUD_HOST_BIN=" + hostBin + "\n",
				"GPUD_STATE_FILE=/var/lib/gpud/gpud.state\n": "GPUD_STATE_FILE=" + stateFile + "\n",
			} {
				require.Equal(t, 1, strings.Count(script, old))
				script = strings.Replace(script, old, repl, 1)
			}
			if tt.labels != "" {
				labelFile := filepath.Join(dir, "node-labels.env")
				require.NoError(t, os.WriteFile(labelFile, []byte(tt.labels), 0o600))
				old := `LABEL_FILE="/run/gpud-node-labels/node-labels.env"`
				require.Equal(t, 1, strings.Count(script, old))
				script = strings.Replace(script, old, `LABEL_FILE="`+labelFile+`"`, 1)
			}
			require.NotContains(t, script, "/usr/local/bin/gpud up --help")
			require.NotContains(t, script, `exec /usr/local/bin/gpud "$@"`)

			binDir := filepath.Join(dir, "path")
			require.NoError(t, os.MkdirAll(binDir, 0o755))
			// On CI the temporary directory is executable. Model the mount by
			// stripping execute permission from the probe before the wrapper runs it.
			for file, body := range map[string]string{
				"chmod": "#!/bin/sh\ncase \"$2:$GPUD_TEST_NOEXEC_DIR\" in *.probe.*:/*) exec /bin/chmod 0600 \"$2\" ;; esac\nexec /bin/chmod \"$@\"\n",
				"cp":    "#!/bin/sh\nprintf 'copy\\n' >> \"$GPUD_TEST_DIR/copies\"\nif [ \"$GPUD_TEST_COPY_FAIL\" = true ]; then touch \"$2\"; exit 1; fi\nexec /bin/cp \"$@\"\n",
			} {
				require.NoError(t, os.WriteFile(filepath.Join(binDir, file), []byte(body), 0o755))
			}
			require.NoError(t, os.WriteFile(filepath.Join(binDir, "curl"), []byte(curlStub), 0o755))

			// The image's /bin/sh is dash. Set GPUD_HELM_TEST_SHELL=dash to test
			// with it where /bin/sh is another shell.
			shell := container.Command[0]
			if s := os.Getenv("GPUD_HELM_TEST_SHELL"); s != "" {
				shell = s
			}
			if tt.pipefail {
				shell, err = exec.LookPath("bash")
				require.NoError(t, err)
			}
			path := binDir + string(os.PathListSeparator) + os.Getenv("PATH")
			if tt.portablePath {
				path = binDir
				for _, command := range []string{"awk", "mkdir", "mktemp", "mv", "rm", "sed", "touch"} {
					tool, err := exec.LookPath(command)
					require.NoError(t, err)
					require.NoError(t, os.Symlink(tool, filepath.Join(binDir, command)))
				}
			}
			cmd := exec.Command(shell, container.Command[1], script)
			cmd.Env = append([]string{
				"PATH=" + path,
				"GPUD_TEST_DIR=" + dir,
				"GPUD_TOKEN=synthetic-token",
			}, tt.env...)
			if tt.updateFail {
				cmd.Env = append(cmd.Env, "GPUD_TEST_UPDATE_FAIL=true")
			}
			if tt.noexec {
				cmd.Env = append(cmd.Env, "GPUD_TEST_NOEXEC_DIR="+filepath.Dir(hostBin))
			}
			output, err := cmd.CombinedOutput()
			require.NotContains(t, string(output), "synthetic-token")
			require.NotContains(t, string(output), "token present during help probe")
			if tt.wantFailure != "" {
				require.Error(t, err)
				require.Contains(t, string(output), tt.wantFailure)
				require.Contains(t, string(output), "the GPUd image cannot run the configured command")
				if tt.wantLog != "" {
					require.Contains(t, string(output), tt.wantLog)
				}
				_, err := os.Stat(filepath.Join(dir, "exec"))
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			if len(tt.env) > 0 && tt.env[0] == "GPUD_TEST_COPY_FAIL=true" {
				require.Error(t, err)
				entries, err := os.ReadDir(filepath.Dir(hostBin))
				require.NoError(t, err)
				require.Empty(t, entries)
				return
			}
			require.NoError(t, err, "%s", output)
			if tt.wantLog != "" {
				require.Contains(t, string(output), strings.ReplaceAll(tt.wantLog, "@HOST@", hostBin))
			}

			token, err := os.ReadFile(filepath.Join(dir, "exec-token"))
			require.NoError(t, err)
			require.Equal(t, "synthetic-token", string(token))
			execPath, err := os.ReadFile(filepath.Join(dir, "exec"))
			require.NoError(t, err)
			wantExec := hostBin
			if tt.wantImageExec {
				wantExec = imageBin
			}
			require.Equal(t, wantExec+"\n", string(execPath))
			require.Contains(t, string(output), "GPUd binary: "+wantExec+" "+stubVersion(t, wantExec))
			if tt.noexec {
				_, err := os.Stat(filepath.Join(dir, "copies"))
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			require.Contains(t, string(output), "Starting: "+wantExec+" run (token=<set>)")
			if tt.wantHostVersion != "" {
				require.Equal(t, tt.wantHostVersion, stubVersion(t, hostBin))
			}
			require.Equal(t, version, stubVersion(t, imageBin), "the image binary must never change")

			argv, err := os.ReadFile(filepath.Join(dir, "argv"))
			require.NoError(t, err)
			args := strings.Split(strings.TrimSpace(string(argv)), "\n")
			require.Contains(t, args, "--version-file=")
			if tt.wantArg != "" {
				require.Contains(t, args, tt.wantArg)
			}
			if tt.wantSelfUpdate {
				require.Contains(t, args, "--enable-auto-update=true")
				require.Contains(t, args, "--auto-update-exit-code=42")
			} else {
				require.Contains(t, args, "--enable-auto-update=false")
				require.Contains(t, args, "--auto-update-exit-code=-1")
				require.NotContains(t, args, "--auto-update-exit-code=42")
			}

			curls, err := os.ReadFile(filepath.Join(dir, "curl"))
			if tt.wantCurl {
				require.NoError(t, err)
				require.Contains(t, string(curls), "https://pkg.gpud.dev/stable_latest.txt")
			} else {
				require.ErrorIs(t, err, os.ErrNotExist, "unexpected lookup: %s", curls)
			}

			updates, err := os.ReadFile(filepath.Join(dir, "update"))
			if tt.wantUpdate == "" {
				require.ErrorIs(t, err, os.ErrNotExist, "unexpected update: %s", updates)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.wantUpdate+"\n", string(updates))
			}

			entries, err := os.ReadDir(filepath.Dir(hostBin))
			require.NoError(t, err)
			for _, e := range entries {
				require.Equal(t, "gpud", e.Name(), "leftover temporary file")
			}
		})
	}
}

func TestHostBinaryRender(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}

	t.Run("disabled by default", func(t *testing.T) {
		ds, err := renderDaemonSet(t)
		require.NoError(t, err)
		script := ds.Spec.Template.Spec.Containers[0].Command[2]
		require.Contains(t, script, `exec /usr/local/bin/gpud "$@"`)
		require.NotContains(t, script, "GPUD_HOST_BIN")
		require.NotContains(t, script, "--version-file")
	})

	t.Run("reinstall decision is rendered by Helm", func(t *testing.T) {
		for _, value := range []string{"true", "false", "unexpected-value"} {
			ds, err := renderDaemonSet(t, "gpud.hostBinary.enabled=true", "gpud.hostBinary.reinstallFromImage="+value)
			require.NoError(t, err)
			script := ds.Spec.Template.Spec.Containers[0].Command[2]
			require.Equal(t, value == "true", strings.Contains(script, "gpud.hostBinary.reinstallFromImage is set"))
			require.NotContains(t, script, "unexpected-value")
		}
	})

	for _, tt := range []struct {
		name, set, want string
	}{
		{name: "commandOverride", set: "gpud.commandOverride[0]=/bin/true", want: "unset gpud.commandOverride"},
		{name: "newNodeVersion without v prefix", set: "gpud.hostBinary.newNodeVersion=0.14.3", want: "gpud.hostBinary.newNodeVersion must be"},
		{name: "newNodeVersion with shell syntax", set: "gpud.hostBinary.newNodeVersion=v1$(id)", want: "gpud.hostBinary.newNodeVersion must be"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := renderDaemonSet(t, "gpud.hostBinary.enabled=true", tt.set)
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.want)
		})
	}
}
