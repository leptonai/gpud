# Trying health-validation collection in GPUd

GPUd uses its native collectors by default. To try health-validation on one
daemon, start it with `gpud run --experimental-health-validation`. To compare
one-shot results on the same host, run `gpud scan` and then
`gpud scan --experimental-health-validation`. For a systemd installation,
use `gpud up --experimental-health-validation`. The
generated service environment carries the flag through daemon auto-updates.
Rerun the same command with `--experimental-health-validation=false` to
return to the native collectors. Omitting the flag also selects native
collection, including when `gpud up` rewrites the service environment.

For a Helm-managed canary, set `gpud.experimentalHealthValidation=true` on
the canary release. [Helm configuration and rollback](../deployments/helm/gpud/README.md#trying-health-validation-on-canaries)

## What the flag selects

| Collection | Default | With the flag |
| --- | --- | --- |
| Kernel records | GPUd kmsg watcher and reader | Shared incremental kernel reader for streaming, full-ring sensor reads for snapshots |
| NVIDIA Xid parsing | GPUd parser | Upstream Xid parser, with GPUd severity and recovery policy |
| InfiniBand sysfs | GPUd class reader, including Ethernet ports | InfiniBand sensor, including Ethernet, Unknown, and Unspecified ports and respecting configured device exclusions |
| BPF JIT allocated bytes | GPUd vmalloc reader | Memory sensor restricted to the BPF JIT signal |

Kernel consumers receive GPUd's existing message type. The CPU, disk, memory,
NFS, OS, InfiniBand, NCCL, NVLink, and peermem components use the same event
syncer, matcher, deduplication settings, and storage in both modes. Xid and SXid
use their existing event loops. Xid, SXid, NCCL, and NVLink one-shot checks
use the source selected for that scan. A partial kernel read reports an error
and preserves the faults and recovery guidance in the available records.
GPUd continues to own NVSentinel
coordination, reboot boundaries, and suggested actions. The experiment leaves
fault injection and the other component checks on their existing paths.

The exact health-validation revision is recorded in [go.mod](../go.mod) and
verified by Go against `go.sum`. On PRs and pushes that change the module files or the pin workflow,
CI downloads the pinned module and verifies its committed checksums. Daily
and manually dispatched runs also compare the pin with upstream `main`.
When the check detects drift, its output gives the full SHA and the `go get` command to refresh the pin.
GPUd imports the raw collection packages. Both collector implementations ship
in the binary, so the Go 1.27.3 build requirement and shared module versions
apply to both modes.

## Compatibility when upgrading from before #1367

Both collector modes print NVLink subcodes in hexadecimal. For example, the
former decimal message `XID 149.37` reads `XID 149.25`. Update matchers that
use the displayed subcode. Xid 154 descriptions distinguish GPU, bus, and
system resets using the driver's numeric action. The InfiniBand
`accelerator_nvidia_infiniband_link_downed` metric now labels a port such as
`mlx5_0_1` instead of repeating the device as `mlx5_0_mlx5_0`. Dashboards
using the former series name need the new label. Go 1.27.3 and go-nvlib
v0.13.0 apply to builds in both modes.

## Interpreting differences during a trial

- One kernel reader dispatches each new record to all active subscribers. A
  slow subscriber retains its newest 4,096 records and can fall behind independently.
  GPUd logs sequence gaps. Subscribers joining an existing reader read the retained kernel ring once and skip overlap with live
  delivery. GPUd reports kernel overruns and drains queued records on terminal
  read failure. The reader requires the Linux host's `/dev/kmsg`.
  Leave `KMSG_FILE_PATH` unset or set it to `/dev/kmsg`.
- The upstream Xid parser recognizes NVLink unit names containing digits.
  GPUd matches PCI addresses to NVML across case and domain padding and uses
  a function-less address only when it identifies one GPU in the inventory.
  These details can change the severity or suggested action for a previously
  partially parsed event. Experimental Xid 154 recovery
  orders records from each identified boot by kernel sequence, even if the wall
  clock moves backwards. It compares the surviving reports across boots and
  NVSentinel by timestamp. For reports that can still be current, GPUd
  selects the highest health and repair priority. The driver's recovery-action
  precedence breaks ties. GPUd evaluates originating faults independently. When
  restarting or switching collectors, GPUd matches replayed Xid 154 records
  from the current boot by kernel sequence and raw message, allowing two
  seconds of timestamp variation even across a GPUd upgrade. Other Xids
  can be recorded twice after switching collector modes on the same boot:
  native and sensor timestamps can fall on opposite sides of a second boundary.
  [NVIDIA driver recovery action selection](https://github.com/NVIDIA/open-gpu-kernel-modules/blob/main/src/nvidia/src/kernel/gpu/gpu.c#L7003-L7062)
- For NVLink Xids 144–150, both parsers use GPUd's existing decode table
  and operational overrides for complete register pairs. The experimental
  parser also recognizes `Link-Fatal` and `MSE degraded`. A link-scoped
  fatal report preserves the affected link and points to the associated Xid
  154. An incomplete register pair preserves the reported severity.
- Xid 154 records retain the driver's numeric recovery action. GPUd's existing
  `REBOOT_SYSTEM` repair category covers several actions. The description
  distinguishes a GPU reset (0x1), OS reboot (0x2), bus reset (0x6), and
  system reboot (0x7). [NVIDIA GPU recovery actions](https://docs.nvidia.com/deploy/nvidia-smi/index.html#gpu-recovery-action)
- Both readers expose the full RDMA port inventory. Only InfiniBand ports
  contribute to health checks and metrics. Pass the same
  `--infiniband-exclude-devices` list to `gpud run` and `gpud scan` to skip
  restricted devices before either reader opens their counters. Drop detection
  compares the first and latest measured link-down counts in a consecutive down
  period. A change in counter visibility starts a fresh window. A continuously down port
  with an unavailable counter still produces a drop after the full threshold,
  with the missing counter identified in the event reason. Older
  history rows retain their recorded values. Required-field failures fail the
  check. Counters support the full unsigned 64-bit range after unit
  conversion. Receive and
  transmit data counters are reported in bytes after a single multiplication
  by four. A 400 Gb/s port has a nominal rate of 50,000,000,000 bytes/s.
  The Prometheus `device_port` label uses the HCA name and port number
  (for example, `mlx5_0_2`) in both modes. [NVIDIA InfiniBand counter definitions](https://docs.nvidia.com/base-command-manager/product-manuals/admin/metricshealthchecksactions)
- The memory sensor streams vmalloc allocation records for BPF accounting. Permission-denied reads on unprivileged hosts keep the
  existing zero-byte result. Parse errors and canceled reads are reported.
  General host memory metrics retain their existing source.
- A collection error follows the selected collector's error path. Switching the
  flag off provides an explicit rollback.

## Migrating a check

Start with representative canary nodes. Compare their observations and GPUd
outputs against the native path using the same captured inputs or comparable
nodes. For kernel consumers, compare stored events, timestamps, replay after a
restart, and recovery actions. For InfiniBand, compare counters, units, missing
values, and link types. For BPF, compare bytes and collection cost.

Once a collector has demonstrated parity for its intended inputs and its
documented differences are acceptable, change that collector's selection in a
separate PR. For example, the BPF reader can become the default independently
of InfiniBand or kernel delivery. Remove its native reader after that rollout.
The kernel snapshot and streaming source choices are in
`components/health_validation.go`. Each consuming component supplies its own
matcher and deduplication options, so migrating kernel delivery can be reviewed
separately from adopting Xid parsing or changing a recovery rule.
Moving a health decision to upstream catalog evaluation also
requires parity for that check's thresholds, severity, and recovery actions.
