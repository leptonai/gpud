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
| Kernel records | GPUd kmsg watcher and reader | Shared kmsg sensor for streaming, full-ring sensor reads for snapshots |
| NVIDIA Xid parsing | GPUd parser | Upstream Xid parser, with GPUd severity and recovery policy |
| InfiniBand sysfs | GPUd class reader, including Ethernet ports | InfiniBand sensor, including Ethernet and Unknown ports and respecting configured device exclusions |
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
verified by Go against `go.sum`. The health-validation pin workflow compares
the selected version with upstream `main` on every PR, on pushes to GPUd's
`main`, and daily on the default branch. When the check detects drift, its
output gives the full SHA and the `go get` command to refresh the pin.
GPUd imports the raw collection packages. Both collector implementations ship
in the binary, so the Go 1.27.3 build requirement and shared module versions
apply to both modes.

## Interpreting differences during a trial

- The streaming sensor retains the latest 4,096 kernel records. A burst can
  evict records before a subscriber sees them. GPUd logs detectable sequence
  gaps and continues after an isolated ring overrun. A terminal read error ends
  delivery after the remaining records. On-demand checks read the kernel ring
  independently of this window. The sensor reads the Linux host's `/dev/kmsg`.
- The upstream Xid parser recognizes NVLink unit names containing digits.
  GPUd matches PCI addresses to NVML across case and domain padding and uses
  a function-less address only when it identifies one GPU in the inventory.
  These details can change the severity or suggested action for a previously
  partially parsed event. Experimental Xid 154 recovery
  uses the latest kernel sequence within each boot and the latest timestamp
  among timestamp-only reports. For reports that can still be current, GPUd
  selects the highest health and repair priority. The driver's recovery-action
  precedence breaks ties. GPUd evaluates originating faults independently. When
  restarting or switching collectors, GPUd matches replayed Xid 154 records
  from the current boot by kernel sequence and raw message, allowing two
  seconds of timestamp variation even across a GPUd upgrade.
  [NVIDIA driver recovery action selection](https://github.com/NVIDIA/open-gpu-kernel-modules/blob/main/src/nvidia/src/kernel/gpu/gpu.c#L7003-L7062)
- For NVLink Xids 144–150, the opt-in adapter matches the reported severity,
  unit, IntrInfo, and ErrorStatus to NVIDIA's tenant decode table. It selects
  the register layout for the installed driver (pre-R575 or R575+). When the
  driver version is unavailable it checks both layouts. When either register
  is missing or the report matches no row, GPUd preserves the reported severity
  and asks operators to inspect the record and any associated Xid 154.
  The adapter recognizes the two-word unit `MSE degraded` on Xid 150. The
  fault subtype in GPUd messages uses NVIDIA's hexadecimal notation in both
  modes. For example, `149.A` and `149.10` identify distinct faults.
- For Xid 149, a `Link-Fatal` report records a link fault and directs
  operators to any associated Xid 154. A GPU-fatal 149.28 requests a reset.
  Nonfatal 149.4 and 149.2A direct operators to support. An `XID_154_EVAL`
  rule directs operators to the associated recovery action, or to restart
  the application when no such action was reported. Older drivers can print
  `Fatal` for link-fatal conditions such as 149.A. GPUd records those as
  warnings so a driver drain request can determine health. A tenant action of
  `RESET_GPU` still makes the check unhealthy. The decode table is generated from the
  **XID 144-150 Decode** worksheet with
  `python3 scripts/xid-gen-catelog.py --sensor-nvlink Xid-Catalog.xlsx components/accelerator/nvidia/xid/kernel_nvlink_catalog_generated.go`.
  [NVIDIA Xid catalog and workbook](https://docs.nvidia.com/deploy/xid-errors/latest/analyzing-xid-catalog.html)
- Xid 154 records retain the driver's numeric recovery action. GPUd's existing
  `REBOOT_SYSTEM` repair category covers several actions. The description
  distinguishes a GPU reset (0x1), OS reboot (0x2), bus reset (0x6), and
  system reboot (0x7). [NVIDIA GPU recovery actions](https://docs.nvidia.com/deploy/nvidia-smi/index.html#gpu-recovery-action)
- Both readers expose the full RDMA port inventory. Only InfiniBand ports
  contribute to health checks and metrics. Pass the same
  `--infiniband-exclude-devices` list to `gpud run` and `gpud scan` to skip
  restricted devices before either reader opens their counters. Drop detection
  compares the first and latest measured link-down counts in a consecutive down
  period. A missing count breaks that period. State-based flap detection continues. Older
  history rows retain their recorded values. Required-field failures fail the
  check. Counter values must fit the sensor's signed observation type after unit
  conversion. Receive and
  transmit data counters are reported in bytes after a single multiplication
  by four. A 400 Gb/s port has a nominal rate of 50,000,000,000 bytes/s.
  The Prometheus `device_port` label uses the HCA name and port number
  (for example, `mlx5_0_2`) in both modes. [NVIDIA InfiniBand counter definitions](https://docs.nvidia.com/base-command-manager/product-manuals/admin/metricshealthchecksactions)
- The memory sensor reads the full vmalloc file for BPF accounting. Compare its
  cost on large hosts. Permission-denied reads on unprivileged hosts keep the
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
