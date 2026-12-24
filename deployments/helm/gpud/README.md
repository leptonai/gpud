# GPUd Helm Chart

This Helm chart deploys [GPUd](https://github.com/leptonai/gpud) as a [DaemonSet](https://kubernetes.io/docs/concepts/workloads/controllers/daemonset/) on a Kubernetes cluster.

GPUd is a lightweight, high-performance daemon that monitors GPU resources. This chart is the recommended way to deploy GPUd on Kubernetes.

The default [`nvcr.io/nvidia/lepton/gpud` image](https://catalog.ngc.nvidia.com/orgs/nvidia/lepton/containers/gpud/-/tags)
is public. No image pull secret or NGC API key is required.
Packaged charts derive the image tag from the pushed Git tag through
`appVersion`; `values.yaml` does not pin a release tag.

## Plugin profile persistence

The default startup command sets
`--plugin-specs-file=/var/lib/gpud/gpud.plugins.yaml` and
`--plugin-specs-file-managed`. The chart mounts
`/var/lib/gpud` from the node as writable persistent storage, so pushed
plugin profiles survive container restarts and DaemonSet pod replacement.
The file is optional: when it is missing or empty, GPUd starts normally
without custom plugins. No placeholder file is required.
GPUd restarts once after a changed profile is saved; repeated delivery of the
same profile does not request another restart. Detaching a profile persists
an empty list and restarts once to remove its components when a profile is loaded.

Incoming profiles are expanded and validated before saving. Invalid intervals,
missing health plugins, and duplicate component names return an error without
changing the saved profile or restarting GPUd. With managed-file recovery enabled,
a file that cannot load or an init plugin that fails moves the profile to
`gpud.plugins.yaml.invalid`; GPUd starts without that profile's plugins and keeps
the control-plane session available. Repeated delivery of an unchanged profile
that failed initialization returns an error instead of restarting again. Send a
corrected profile to retry. Check the error logs and quarantined file when an
expected component is missing.

Validate existing attached profiles with `gpud cs` before upgrading, especially
for BYOK groups. Review init plugins before enabling them: they run during
startup, and quarantine cannot undo actions a script already performed.

Older charts used the CLI default `/etc/default/gpud.plugins.yaml` without a
persistent mount. Each profile push could therefore restart GPUd and discard
the file, causing repeated restarts and missing components. Upgrade the
**chart and image** to a release containing managed-file recovery. Older images
do not recognize `--plugin-specs-file-managed`. The control plane re-sends the
attached profile after reconnection; the old container-local file is not
migrated. If using `gpud.commandOverride`, include both plugin flags above
in the replacement command. Standalone/systemd installations retain their
existing CLI default.

After upgrading, attach a manual plugin, wait for GPUd to reload it, and
trigger it successfully. Verify restart counts stay stable across several
profile syncs, then check profile updates, detachment, and pod replacement.
A rendered chart or a successful Helm upgrade alone does not verify those
live behaviors.

## Prerequisites

- Kubernetes 1.19+
- [Helm](https://helm.sh/) 3.16.1+

## Installing the Chart

The chart is published through both
[GitHub Pages](https://leptonai.github.io/gpud) and the
[NGC catalog](https://catalog.ngc.nvidia.com/orgs/nvidia/lepton/helm-charts/gpud/-).

To install from GitHub Pages, add the repository and resolve the latest
published version from `unstable_latest.txt`:

```bash
helm repo add gpud https://leptonai.github.io/gpud
helm repo update gpud

GPUD_VERSION="$(curl -fsSL https://pkg.gpud.dev/unstable_latest.txt)"
GPUD_VERSION="${GPUD_VERSION#v}"

helm upgrade --install my-gpud gpud/gpud \
  --version "$GPUD_VERSION" \
  --set image.repository=nvcr.io/nvidia/lepton/gpud \
  --create-namespace \
  --namespace gpud
```

Or pull the same chart from NGC:

```bash
helm pull https://helm.ngc.nvidia.com/nvidia/lepton/charts/gpud-0.12.24.tgz
```

### Migrating from the OCI chart registry

GitHub Container Registry no longer hosts GPUd charts. Replace an OCI install
such as `oci://ghcr.io/leptonai/gpud` with the `gpud/gpud` chart after adding
the repository above:

```bash
helm upgrade --install my-gpud gpud/gpud \
  --version "$GPUD_VERSION" \
  --set image.repository=nvcr.io/nvidia/lepton/gpud \
  --create-namespace \
  --namespace gpud
```

The container image remains independently configurable through
`image.repository` and `image.tag`.

To let Helm select the newest chart version automatically:

```bash
helm upgrade --install my-gpud gpud/gpud \
  --set image.repository=nvcr.io/nvidia/lepton/gpud \
  --create-namespace \
  --namespace gpud
```

### Installing with Custom Values

To install with a specific image tag and disable telemetry:

```bash
helm install my-gpud gpud/gpud \
  --create-namespace \
  --namespace gpud \
  --set image.repository=nvcr.io/nvidia/lepton/gpud \
  --set image.tag="<MY_IMAGE_TAG>" \
  --set gpud.telemetry.enabled=false
```

You can also provide a custom `values.yaml` file:

```bash
helm install my-gpud gpud/gpud \
  --namespace gpud -f my-values.yaml
```

### Upgrading installations without a startup probe

GPUd completes login and machine-info collection before serving `/healthz`.
Slow or unreachable metadata endpoints can delay startup beyond the liveness
probe's approximately 30-second budget. The chart's startup probe allows
approximately five minutes before Kubernetes restarts the container, while
keeping liveness checks disabled until startup succeeds.

When upgrading an older installation, use the new chart defaults with your
existing overrides (Helm 3.16.1+):

```bash
helm upgrade my-gpud gpud/gpud \
  --namespace gpud \
  --version "$GPUD_VERSION" \
  --reset-then-reuse-values
```

Plain `--reuse-values` retains the old chart defaults and can omit the new
startup probe. The chart rejects liveness without startup protection. If your
saved overrides explicitly disable the startup probe, replace that override
with the `startupProbe` mapping from the new chart's `values.yaml`. Preserve
any custom listener port in both probes. To intentionally disable probes,
set both `startupProbe: null` and `livenessProbe: null`.

Before applying, add `--dry-run` and check the rendered GPUd container has
`startupProbe` with the intended handler and timeout budget. After applying,
check that the pods become Ready and their restart counts remain stable
through repeated checks; a successful Helm upgrade alone does not prove
slow-login recovery.

### Reboot Support Inside DaemonSet Pods

The chart passes `gpud.rebootCommands` to `gpud run --reboot-commands`. By
default, it uses `nsenter` to enter the host namespaces through PID 1 and ask
the host init system to reboot the node. This is the path needed when GPUd runs
inside a privileged DaemonSet pod rather than directly as a host systemd
service.

The default reboot path depends on these chart defaults:

- `hostPID: true`
- `securityContext.privileged: true`
- `securityContext.runAsUser: 0`
- `securityContext.allowPrivilegeEscalation: true`

Use a values file for multi-line reboot commands:

```yaml
gpud:
  rebootCommands: |
    set -o errexit
    set -o nounset

    if command -v nsenter >/dev/null 2>&1; then
      if nsenter --target 1 --mount --uts --ipc --net --pid --cgroup --root --wd=/ -- /usr/bin/systemctl reboot; then
        exit 0
      fi
      nsenter --target 1 --mount --uts --ipc --net --pid --cgroup --root --wd=/ -- /sbin/reboot
      exit 0
    fi

    sudo reboot
```

Set `gpud.rebootCommands: ""` to keep GPUd's built-in reboot behavior instead.
If `gpud.commandOverride` is set, the default startup wrapper is bypassed, so
include `--reboot-commands` in the override when node reboot support is needed.

### Disk Inspection Inside DaemonSet Pods

The disk component shells out to `findmnt` and `lsblk` and measures filesystem
usage via `statfs`. Run from inside a container, these report the container's
overlay rootfs instead of the node's real disks (the root disk and any data
disks). The chart therefore wraps each of them with `nsenter --target 1 --mount`
by default so they run in the host's mount namespace:

```yaml
gpud:
  findmntCommands: "nsenter --target 1 --mount -- findmnt"
  lsblkCommands: "nsenter --target 1 --mount -- lsblk"
  blockdevUsageCommands: "nsenter --target 1 --mount -- df"
```

These map to `gpud run --findmnt-commands`, `--lsblk-commands`, and
`--blockdev-usage-commands`. The value is the invocation prefix; GPUd appends the
flags it controls (for example `findmnt --target ... --json --df`, or
`df -T -B1 -P`). They depend on the same chart defaults as `rebootCommands`
(`hostPID: true`, `securityContext.privileged: true`, `runAsUser: 0`).

Login and gossip read remote mount names, types, and paths from `findmnt`'s
mount table without querying remote filesystem usage. Remote size and used-byte
fields use the disk component's last successful background sample, matched by
command, mount point, source, and filesystem type. Samples expire after five
minutes; cold starts, disabled NFS checks, or stale/missing samples leave these
fields zero. This preserves shared-volume capacity reporting after a background
sample is available without making login or gossip wait for remote I/O. Usage
and reachability checks remain in the background disk component. If mount inventory cannot be read, GPUd logs a
warning and retains the local disk inventory. The optional kubelet backing-device
lookup requests only mount metadata and runs with a deadline; failure leaves
`containerRootDisk` unset. On Linux, root capacity is queried with
`df -T -B1 -P -- /`, and ext4 scans use `-t ext4` to exclude other filesystem
types before probing them. A scan with no ext4 filesystems is an empty result;
other command failures remain errors. Configure all three command
prefixes together to keep inventory and usage in the same mount namespace.

Set any of these to `""` to keep GPUd's built-in in-namespace behavior, which is
appropriate when GPUd runs directly on the host (e.g. as a systemd service) or in
a non-privileged pod. As with reboot, if `gpud.commandOverride` is set the
default startup wrapper is bypassed, so include these flags in the override when
host disk inspection is needed.

### Containerd Monitoring Inside DaemonSet Pods

When the NVIDIA configuration check fails, GPUd adds live containerd details
from a bounded verbose CRI status request: CDI support, the default handler,
and configured handlers. If a READY local sandbox references a missing handler,
the reason also names that pod and handler. These are supplemental diagnostics;
they never change the existing health verdict, configuration checks, or startup
grace period. Pending pods without a sandbox are not covered by these details.

The containerd component checks the host's containerd socket and CRI endpoint,
reads `/etc/containerd/config.toml` to verify the NVIDIA runtime is configured,
and checks whether the containerd systemd service is active. Run from inside a
container, the socket/config are not visible and the systemd check only sees the
container's own service manager. The chart addresses both:

```yaml
gpud:
  # Bind-mount the host's containerd dirs (default true):
  #   /run/containerd (read-write)  -> socket + CRI endpoint
  #   /etc/containerd (read-only)   -> config.toml NVIDIA-runtime check
  # Both use hostPath DirectoryOrCreate, so the pod still starts without containerd.
  mountContainerd: true

  # Bind-mount the host's CRI-O dir (default true):
  #   /run/crio (read-write)        -> crio.sock CRI endpoint, dialed to detect
  #                                    that CRI-O is the node's runtime so a
  #                                    missing containerd socket is not
  #                                    misreported as unhealthy
  mountCrio: true

  # Check whether the host's containerd service is active (exit code 0 = active),
  # mapped to "gpud run --containerd-service-active-commands".
  containerdServiceActiveCommands: "nsenter --target 1 --mount -- systemctl is-active containerd"
```

On nodes that run CRI-O instead of containerd, keep `gpud.mountCrio: true`
(the default): the component dials the CRI endpoint at `/run/crio/crio.sock`
to recognize a live CRI-O node and treats the absent containerd socket as
expected, not unhealthy. Leaving the default on nodes without CRI-O is also
safe: the mount creates an empty `/run/crio`, gpud finds no `crio.sock`, and
the containerd check behaves as before. On nodes that run neither containerd
nor CRI-O, set `gpud.mountContainerd: false` and
`gpud.containerdServiceActiveCommands: ""`.

On RKE2 and K3s, containerd runs inside the distro's own systemd unit with its
socket at `/run/k3s/containerd/containerd.sock`. When every
`gpud.containerd.*` value is empty and the Kubernetes server version carries a
`+rke2` or `+k3s` suffix (for example `v1.36.3+rke2r1`), the chart configures
the runtime automatically:

| Setting | RKE2 | K3s |
|---|---|---|
| Endpoint | `unix:///run/k3s/containerd/containerd.sock` | `unix:///run/k3s/containerd/containerd.sock` |
| Config path | `/var/lib/rancher/rke2/agent/etc/containerd/config.toml` | `/var/lib/rancher/k3s/agent/etc/containerd/config.toml` |
| Service names | `rke2-agent,rke2-server` | `k3s-agent,k3s` |

GPUd queries the units through `nsenter --target 1 --mount -- systemctl` and
treats containerd as active when either unit is, because agent nodes run
containerd under the agent unit and server nodes under the server unit. The
startup grace for a recently started unit still applies. The comma-separated
service names need a GPUd image from the same release as this chart; older
images reject them at startup, so set `gpud.containerd.*` explicitly when
pinning an older `image.tag` on RKE2 or K3s.

When the NVIDIA container toolkit runs on the node, GPUd also checks that the
containerd config (plus its `imports` drop-ins) registers the `nvidia` runtime
and either makes it the default or enables CDI. GPUd decodes the TOML, so the
quoted keys in the RKE2/K3s templates match, and a version 3 config counts as
CDI-enabled unless it sets `enable_cdi = false`, as containerd 2.x does.
For a version 2 config with no explicit CDI setting, GPUd uses the running
containerd CRI status to distinguish the containerd 1.x and 2.x defaults.
Explicit settings in the config or its imports still take precedence.

The suffix is available only when Helm renders against the cluster's API
server, as `helm install` and `helm upgrade` do. Client-only renders such as
`helm template` without `--kube-version` use the stock containerd defaults.
Setting any `gpud.containerd.*` value turns detection off. Renders on other
clusters are unchanged.

### Installing on GKE

The DaemonSet uses the `system-node-critical` priority class. GKE admits pods
with that class only in a namespace that has a ResourceQuota scoped to it, and
GKE creates this quota in `kube-system` only. In any other namespace the
DaemonSet creates no pods, and its events show:

```text
insufficient quota to match these scopes: [{PriorityClass In [system-node-critical system-cluster-critical]}]
```

Set `criticalPodsQuota.enabled` to let the chart create the quota in the
release namespace:

```bash
helm upgrade --install my-gpud gpud/gpud \
  --set criticalPodsQuota.enabled=true \
  --create-namespace \
  --namespace gpud
```

The quota only admits the priority class. It does not limit how many GPUd pods
can run. The default is `false`, so installs on other clusters are unchanged.

### NVSentinel Integration

By default the chart enables GPUd's NVSentinel sink: GPUd serves the
NVSentinel PlatformConnector gRPC API on a unix socket, and the node's
NVSentinel platform-connector dials it to forward health events
(Xid/SXid/InfiniBand), which GPUd components then deduplicate against their
own detection:

```yaml
gpud:
  nvsentinel:
    enabled: true
    socketPath: /var/run/nvsentinel/gpud.sock
```

GPUd only listens — it never dials NVSentinel — so nodes without NVSentinel
are unaffected: the listener idles and components keep using their native
detection (kmsg, NVML, ...). GPUd is simply ready whenever NVSentinel comes
online. The socket's parent directory (`/var/run/nvsentinel`) is bind-mounted
from the host with `DirectoryOrCreate`, which is what lets the
platform-connector pod — it mounts the same host directory at its own
`/var/run` — reach the socket at `/var/run/gpud.sock`. On nodes without
NVSentinel this leaves only an empty host directory.

Requires a gpud image with the LEP-6075 NVSentinel sink (v0.13.0+). On older
images the unknown `--nvsentinel-endpoint` flag fails startup — set
`gpud.nvsentinel.enabled: false` when pinning an older `image.tag`. As with
the other startup flags, if `gpud.commandOverride` is set the default startup
wrapper is bypassed, so include `--nvsentinel-endpoint` in the override when
the sink is needed.

### Enabling or Disabling Components

Set `gpud.components` (a list) to control which components run; it is rendered
to `gpud run --components`. Empty (the default) enables all components.

```yaml
gpud:
  # Denylist: disable selected components, keep everything else
  # (requires a gpud image with the LEP-6439 fix):
  components: ["-docker", "-library"]

  # Allowlist: run ONLY the listed components:
  # components: ["containerd", "os", "accelerator-nvidia-error-xid"]
```

On older gpud images without the LEP-6439 fix, a denylist-only list disables
ALL components -- use an explicit allowlist there instead.

### Trying health-validation on canaries

GPUd uses native collectors by default. To try health-validation, use a chart
and image that support the flag and set this value on a canary release:

```yaml
gpud:
  experimentalHealthValidation: true
```

The experimental kernel reader requires the host `/dev/kmsg`. Leave
`KMSG_FILE_PATH` unset or set it to `/dev/kmsg`.

The setting applies to every GPUd pod in that release. To roll back, set it
to `false` and upgrade the release. If you use `gpud.commandOverride`, add or
remove `--experimental-health-validation` in your custom command instead.

### Extra Environment Variables

Set `gpud.extraEnv` (a list of Kubernetes `EnvVar`s) to add environment
variables to the gpud container. Entries are appended after the variables the
chart manages; prefer the dedicated values (for example `gpud.tokenSecret`)
over redefining `GPUD_*` variables here.

For example, the DERP latency check (used for region detection at login and by
the `network-latency` component) also probes the default gateway for port
mapping: UPnP SSDP `M-SEARCH` (unicast and multicast to `239.255.255.250:1900`),
NAT-PMP, and PCP. GPUd does not use the result. To turn that probe off, for
example on hosts whose network datapath runs on a DPU:

```yaml
gpud:
  extraEnv:
    - name: TS_DISABLE_PORTMAPPER
      value: "true"
```

### Enrollment Token from a Secret

When `nodeLabelExporter.enabled=true`, the chart's init container can read the
enrollment token from a node label. To read it from an existing Kubernetes Secret
instead, set `gpud.tokenSecret`; the enrollment token is injected as `GPUD_TOKEN` via
`secretKeyRef` and takes priority over any token label. The startup wrapper passes
it through the environment, keeping it out of logs and process arguments. GPUd
clears this variable before login or startup so child processes cannot inherit it.
Use the chart and GPUd image from the same release; when a token is configured,
the wrapper rejects images whose help does not advertise `GPUD_TOKEN` support:

```yaml
gpud:
  tokenSecret:
    name: gpud-token   # existing Secret in the release namespace
    key: TOKEN
```

To have the Helm release create and own that Secret, also set `create` and
`value`:

```yaml
gpud:
  tokenSecret:
    create: true
    name: gpud-token
    key: TOKEN
    value: "<YOUR_GPUD_ENROLLMENT_TOKEN>"
```

The token is stored in Helm values and release state when `value` is used.
Restrict access to both.

### Keeping the GPUd binary on the node

By default the pod runs the GPUd binary in the image. The GPUd version on
every node follows `image.tag`, and each version change rolls the DaemonSet.
A self-update requested by the control plane cannot last: it replaces the
binary in the container's writable layer, and the next container start runs
the image binary again.

Set `gpud.hostBinary.enabled: true` to keep a copy of GPUd at
`/var/lib/gpud/bin/gpud`, on the `/var/lib/gpud` hostPath that the chart
already mounts, and run that copy:

- A new node (no copy and no GPUd state in `/var/lib/gpud`) gets the image
  binary. If `gpud.hostBinary.newNodeVersion` is set, the wrapper then
  installs that release: `latest` reads
  `https://pkg.gpud.dev/stable_latest.txt`, as `install.sh` does, and keeps
  the image binary when the image is newer. A pinned release such as
  `v0.14.3` is installed as given. If the lookup or the download fails, the
  node keeps the image binary until the control plane updates it; later
  starts do not try again.
- A node that ran GPUd from an image before `gpud.hostBinary` was enabled
  (it has `/var/lib/gpud/gpud.state`) keeps the image version. Enabling the
  feature does not move every node to `newNodeVersion`.
- A node with a copy keeps it. Container restarts, pod replacement, and
  chart or image upgrades do not change its version, as long as it supports the configured flags.
- A self-update requested by the control plane replaces the node copy in
  place. GPUd exits with `gpud.autoUpdateExitCode`, and the kubelet restarts
  the container on the new version.
- The wrapper passes `--version-file=`, so GPUd does not poll
  `/var/lib/gpud/target_version`. Only the control plane changes the version.

```yaml
gpud:
  enableAutoUpdate: true
  # Any value other than -1. A distinct code makes update restarts easy to find.
  autoUpdateExitCode: 42
  hostBinary:
    enabled: true
    newNodeVersion: latest
```

At startup the wrapper probes the exact run flags and, when enrollment is
configured, support for the token environment variable. An incompatible or
damaged copy is replaced only after the image passes the same checks.

Requirements and limits:

- Releases download from `https://pkg.gpud.dev/`, and GPUd checks their
  signatures. A node that cannot reach it keeps its current version.
- Use a GPUd build with the Ubuntu `/etc/os-release` fallback for in-container
  self-updates. Older builds through v0.14.5 require `lsb_release` in the image
  to select their Ubuntu tarball.
- If the node copy does not run but a fresh copy of the image binary does,
  the wrapper replaces the node copy with the image binary. If nothing runs
  from `/var/lib/gpud`, for example on a `noexec` mount, the wrapper runs the
  image binary with self-update off. An update request then fails with "auto
  update is disabled", instead of succeeding and being lost at the next
  restart.
- `image.tag` no longer shows the version that a node runs. Run
  `/var/lib/gpud/bin/gpud --version` in the pod, read the wrapper's
  `GPUd binary:` log line, or use the version that GPUd reports to the
  control plane. `gpud --version` on the `PATH` is the image binary.
- To roll back one node, request a self-update to the older release. A
  rollback to a binary that lacks a configured flag lasts until the next
  start, when the wrapper reinstalls the compatible image binary. If node copies do not start, set
  `gpud.hostBinary.reinstallFromImage: true`. Every node then reinstalls the
  image binary at each start, with self-update off. Unset it after the
  rollout.
- The startup wrapper does this work, so `gpud.hostBinary.enabled` cannot be
  combined with `gpud.commandOverride`.

### BYOK Worker Cluster Example

The public default image also works for BYOK clusters without an image pull
secret. Install or upgrade with a values file like this (a full BYOK overlay):

```yaml
gpud:
  endpoint: gpud-manager-dev02.dev02.dgxc-lepton-dev.nvidia.com
  # Create and use the gpud-token Secret as part of this Helm release.
  tokenSecret:
    create: true
    name: gpud-token
    key: TOKEN
    value: "<YOUR_GPUD_ENROLLMENT_TOKEN>"
  # reboot / disk (findmnt,lsblk,df) / containerd command overrides and the
  # containerd socket+config mounts are chart defaults (nsenter wrappers).

# Pass the per-node platform machine ID from the node label to
# "gpud run --machine-id", so GPUd rejoins as the SAME machine after a pod
# replacement, node reboot, or reimage (even if /etc/machine-id changes).
# This is intentionally init-only: gpud reads the file once at startup, so a
# sidecar update could not reconfigure the already-running process.
nodeLabelExporter:
  enabled: true
  labelKeys:
    machineId: lepton.ai/machine-id
  resources: null

# GPU workloads on these nodes request whole nodes, so the DaemonSet should
# consume none of the node's allocatable resources. null (not {}) deletes the
# chart's default requests/limits; the pod runs as BestEffort and its
# system-node-critical priority still keeps it scheduled first, evicted last.
resources: null

# Schedule only on the intended worker nodes.
affinity:
  nodeAffinity:
    requiredDuringSchedulingIgnoredDuringExecution:
      nodeSelectorTerms:
        - matchExpressions:
            - key: node.lepton.ai/dedicated-node-group-id
              operator: Exists
            - key: lepton.ai/machine-id
              operator: Exists
```

Install or upgrade with that values file in the same namespace:

```bash
helm upgrade --install gpud gpud/gpud \
  --create-namespace \
  --namespace gpud \
  --set image.repository=nvcr.io/nvidia/lepton/gpud \
  -f byok-values.yaml
```

This makes a `helm install` a drop-in replacement for a hand-written GPUd
DaemonSet: the machine ID is preserved (node label + the persisted
`/var/lib/gpud` hostPath), the token comes from the Secret, and the disk and
containerd components report the node's real state via the nsenter wrappers.

## Uninstalling the Chart

To uninstall the `my-gpud` release:

```bash
helm uninstall my-gpud --namespace gpud
```

The command removes all the Kubernetes components associated with the chart and deletes the release.

## Configuration

For a full list of configurable parameters, see the [values.yaml](values.yaml) file.

### LaunchLayer registration

With `nodeLabelExporter.enabled=true`, the init container reads
`spec.providerID` and the Node's `InternalIP` addresses in the same request
as the labels. Use the chart and GPUd binary from the same release.

On hosts without a detected instance metadata service, GPUd recognizes
`launchlayer://<cluster-uuid>/instance/<instance-uuid>`. If the provider
instance ID is still empty, GPUd uses the instance UUID. A configured
`labelKeys.providerInstanceId` value takes precedence when the label is
present. Remove a temporary physical host ID override to use the instance
UUID on new registrations. Keep the separate `labelKeys.machineId` setting.

On these nodes a usable default-route IPv4 that matches a Node `InternalIP`
takes priority over private fabric or pod interfaces, even outside RFC 1918.
Provider private IPs still win and the public IP exclusion still applies.
Other providers and malformed IDs keep the usual address selection.

The snapshot is taken once per pod. If the Node gets its provider ID later,
a new pod is needed to read it. The control plane may retain the ID and
address of an already registered machine across logins.

### Recovering a machine proof on ephemeral nodes

For an existing Machine, a login endpoint can authorize a replacement proof
using a pod-bound Kubernetes service account token. The endpoint must accept
the `gpud-machine-proof-recovery` audience. The chart projects a ten-minute
token into each GPUd pod. GPUd reads it on a login with an existing Machine ID
and an empty local proof. If the Machine ID survived but its proof did not, GPUd retries
login even with `refreshSessionToken: false`. A successful recovery response
must identify that Machine and supply a session token and a replacement proof.
The endpoint must validate the token and the pod's Node binding.

```yaml
gpud:
  endpoint: manager.example.org
  podIdentityRecovery:
    enabled: true
  refreshSessionToken: true
nodeLabelExporter:
  enabled: true
  labelKeys:
    machineId: example.org/machine-id
```

To report a provider instance ID, set `nodeLabelExporter.labelKeys.providerInstanceId`
to the corresponding Node label. Configure the usual enrollment credential
separately. When pod identity recovery is enabled, the startup wrapper uses
the chart's configured endpoint and ignores
the endpoint label. GPUd sends a projected token only to that endpoint and stops
at redirects. The token projection is disabled by default.
