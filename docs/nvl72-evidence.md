# NVL72 fault-isolation evidence

GPUd reports observations from GB200/GB300 compute trays. These observations
identify affected GPUs and connectivity domains; they do not establish which
switch, cable, power shelf or tray caused a shared failure. A physical
replacement decision still requires the platform's wiring inventory and
corroborating diagnostics.

## Reported evidence

- **GB300 fabric health.** `extra_info.fabric_states` contains an entry for
  every visible GPU, including failed queries. Pending registration is Degraded
  during the five-minute grace window and Unhealthy at the deadline. Explicit
  faults fail immediately. On a candidate GB200 or GB300 with one visible GPU,
  GPUd probes registration even when the product name omits NVL72. Registered
  fabric enables the active-link check. See
  `pkg/nvidia/product/capabilities.go`,
  `components/accelerator/nvidia/fabric-manager/`.
- **Physical position.** Each GPU has raw platform coordinates, platform API
  version and independent `deviceModuleId`. Zero and NVML sentinel values are
  preserved. The module ID is available from R535 and platform info from R565. R570 renamed the location fields.
  All visible GPUs must agree before GPUd emits a machine-level chassis serial.
  The pinned Go binding requests the v1 structure and GPUd uses NVIDIA’s renamed
  v2 field names in JSON. Binary identifiers retain all 16 bytes in per-GPU
  `chassisSerialHex`. See `pkg/machine-info/platform.go`,
  `api/v1/platform.go`.
- **IMEX.** `extra_info.imex` includes local daemon status, peers and a directed
  connectivity matrix. It is read-only. Code:
  `components/accelerator/nvidia/imex/`.
- **Evaluation coverage.** Omitted `evaluated` means a legacy producer; `false`
  means the check did not fully evaluate. It must not be interpreted as a passed
  check. Known failures remain Unhealthy even with incomplete coverage. Code:
  `api/v1/evaluation.go`, NVIDIA component checks.
- **Row remapping.** GB300 supports row-remapping evaluation. Pending remaps suggest
  a reset and failed remaps call for hardware inspection. NVIDIA Field Diagnostics
  determine RMA eligibility. A mix of supported and unsupported readings reports
  partial coverage and lists the unavailable GPU UUIDs. A pending or failed remap
  on another GPU stays actionable. See `components/accelerator/nvidia/remapped-rows/`.
- **Temperature.** Memory temperature comes from NVML field `NVML_FI_DEV_MEMORY_TEMP`.
  A successful Blackwell thermal-margin reading of zero or below meets a configured
  positive low-margin threshold. A failed GPU query preserves other GPUs’ readings and reset requests. Unexpected
  threshold read errors mark coverage incomplete. Absolute temperature limits are
  compared only when available. NVIDIA’s relative T.Limit thresholds use a separate
  scale. Unavailable temperature observations have no gauge.
- **Compute processes.** NVML reports process utilization for the whole device.
  GPUd takes the newest SM utilization sample for each PID and retains running
  processes when utilization samples are unavailable. NVML’s unavailable memory
  sentinel is omitted from process memory readings. Scan JSON includes affected
  GPU UUIDs and excludes workload arguments and environment values.
  [NVML device queries](https://docs.nvidia.com/deploy/nvml-api/latest/api/group__nvmlDeviceQueries.html)
- **InfiniBand.** The opt-in GB300 profile expects four ports at 800 Gb/s.
  Defaults require explicit InfiniBand intent; explicit profiles win. Code:
  `components/accelerator/nvidia/infiniband/threshold_default.go`.
- **Fabric identity.** GPUd publishes a machine-wide cluster UUID and clique ID
  when every visible GPU completes registration successfully and agrees. See `pkg/machine-info/machine_info.go`.
- **NVLink topology.** Each link includes remote PCI address/type, field
  availability and raw NVLink 5 counters with scope and sample time. On a rack,
  unknown peer status leaves peer coverage incomplete. If unavailable link readings
  could change whether the active-GPU minimum is met, the check reports Degraded.
  Confirmed outages still trigger shared-fabric investigation. Code:
  `components/accelerator/nvidia/nvlink/topology.go`.
- **GPU attribution.** Per-GPU failures name the GPU in the reason and provide
  sorted, unique `extra_info.gpu_uuids`. These identify observers/affected GPUs,
  not proven physical culprits. Code: `api/v1/gpu_evidence.go`, NVIDIA component
  checks.

`not_evaluated_reason` includes `not_supported_on_product`,
`no_expected_port_states`, `no_expected_link_states`, `no_expected_values`,
`no_data_yet`, `collection_failed` and `partial_data`. Detailed query errors
remain in `error` or the per-observation error map. An unavailable NVLink
counter is omitted from the numeric JSON fields and from its legacy Prometheus
series, rather than emitted as a measured zero. NVLink 5 counters keep their own
names; they are not interchangeable with legacy replay/CRC counters. Consumers
computing deltas must handle driver resets and counter decreases.

`fault_scope=nvlink_domain` and `fault_scope=imex_domain` describe shared
connectivity observations. A confirmed shared failure suggests `CHECK_SHARED_FABRIC`. Independent GPU
loss or reset-required errors retain their device recovery action. Consumers must understand
this action and suppress legacy NVLink hardware-inspection fallbacks before
enabling automated repair.

## IMEX configuration

Set `required: true` when the deployment requires a persistent IMEX domain.
GPU identity alone cannot distinguish a persistent service from job-scoped IMEX.
Persistent deployments must enable the NVIDIA
command service and make its configuration and binary accessible to GPUd. The
checker uses the documented `-N` snapshot text format, validates the complete
matrix, limits output to 2 MiB, bounds the check to 20 seconds, and polls every
120–149 seconds. `LastHealthStates` serves the cached result. Missing
command-service access is incomplete evidence; a failed command alone does not
establish that the daemon is stopped.

Configuration lives under `nvidia_tool_overwrites.imex` in the GPUd config:

```json
{
  "required": true,
  "command": ["nvidia-imex-ctl"],
  "config_file": "/etc/nvidia-imex/config.cfg",
  "service_command": ["systemctl", "is-active", "nvidia-imex"],
  "expected_addresses": ["192.0.2.1", "192.0.2.2"]
}
```

`expected_addresses` is optional inventory validation and includes the local
node. IPv4 and IPv6 addresses are compared by IP value. The NVIDIA configuration
determines the queried domain. Command arrays are
argv prefixes, not shell scripts. Container deployments can supply an
appropriate `nsenter` prefix for both commands and must provide the necessary
host namespace access. This change does not grant privileges or change host
services.

For job-scoped IMEX, set `required: false` when the service is intentionally
absent and retain scheduler-owned job health validation. This configuration is
read at GPUd startup; it is not a job lifecycle controller. Confirm the
deployment model before rollout. Unsupported output versions remain explicitly
unevaluated; do not silently accept a different format or use daemon readiness
as a substitute for peer connectivity. When every observer is unavailable,
the CLI can report `DOWN` with an all-`I` matrix. GPUd returns partial coverage.
A reachable peer reporting a disconnect still identifies an observed outage.

## InfiniBand intent

The manager's `accelerator-nvidia-infiniband` configuration accepts `enabled`
alongside `at_least_ports` and `at_least_rate`:

- `enabled: false` disables validation, including on Ethernet platforms.
- `enabled: true` with both thresholds zero selects the known product profile.
- Positive explicit thresholds remain authoritative. Partial profiles do not
  silently acquire different values.
- An absent `enabled` preserves legacy zero-threshold behavior.

The DGX GB200 default is four 400 Gb/s ConnectX-7 cluster ports per tray.
Explicit thresholds take precedence on other installations. The reference
GB300 NVL72 compute tray uses four ConnectX-8 interfaces with 800
Gb/s capability. For GB200 and GB300, a complete profile counts ports with an Active logical
state, a LinkUp physical state and the configured minimum rate. Confirm the
actual InfiniBand topology and configured link rate
for the deployed platform. [NVIDIA NIC diagnostics](https://docs.nvidia.com/deeplearning/nccl/archives/nccl_2326/user-guide/docs/troubleshooting/networking_troubleshooting.html)

The threshold counts matching InfiniBand ports across
the node. Identifying individual cluster NICs requires the rack inventory,
particularly when storage ports run at the same speed. OEM and partitioned
configurations should supply explicit thresholds. GPU count expectations remain an independent inventory
check and must be configured to detect missing GPUs.

## Rollout and qualification

Deploy compatible consumer schemas and repair handling before upgrading GPUd.
This implementation targets GPUd main and uses its native InfiniBand sysfs
collector, kernel watchers and NVML device abstraction. It has no dependency on
the experimental health-validation integration, its configuration flag or its
module. GPUd uses [NVIDIA go-nvml v0.13.5-0](https://github.com/NVIDIA/go-nvml/releases/tag/v0.13.5-0)
for its NVLink field-query fix on drivers including 580.178.04 and 595.91.07. The same
consumer evidence contract applies to either implementation.

Before declaring a production rack qualified, record the driver, firmware, IMEX
version, IMEX deployment mode, domain membership and networking profile, then
verify:

1. Every tray reports all four expected GPUs. Compare each platform object with
   `nvidia-smi -q`; verify module identifiers independently and check
   zero/sentinel coordinates against platform inventory.
2. Healthy fabric reports complete/successful registration and nominal supported
   flags. Check that probe error status appears only after registration completes. A controlled fabric failure names affected GPUs; one failed query
   retains the other GPUs' entries and marks coverage incomplete.
3. During an approved maintenance window, stop IMEX on one tray. Other trays
   must name that peer; command-service isolation, timeout, malformed output and
   missing rows must never look like a passed check. Restore IMEX and verify
   recovery. Measure snapshot cost on the full domain.
4. Validate four 800 Gb/s InfiniBand ports on the target profile, explicit
   overrides, ports that are physically up but still initializing, and Ethernet/disabled behavior. Verify row-remapping collection
   without inducing a destructive memory fault. Compare memory temperature and signed
   thermal margin against the corresponding readings in `nvidia-smi -q -d TEMPERATURE`.
5. Verify remote NVLink endpoint data against the platform wiring map. Confirm
   unavailable legacy counters are omitted on Blackwell, and supported field
   counters have the correct scope, sample times and reset behavior.
6. Exercise the consumer path through storage and APIs. Shared faults must not
   start independent tray repair, and incomplete required evidence must not
   clear a drain or restore Production.

Unit tests and API fixtures validate software behavior. They do not replace
these hardware and deployment qualification steps.

## NVIDIA references

- [NVIDIA GPU memory RMA policy](https://docs.nvidia.com/deploy/a100-gpu-mem-error-mgmt/latest/rma-policy-thresholds-for-row-remapping.html) describes field validation of row-remapping failures.
- [NVML temperature sensors](https://docs.nvidia.com/deploy/nvml-api/latest/api/group__nvmlDeviceEnums.html) distinguish the GPU die and its hottest point. [NVIDIA temperature reporting](https://docs.nvidia.com/deploy/nvidia-smi/index.html#temperature) describes signed thermal headroom.
- [NVML fabric probe fields](https://docs.nvidia.com/deploy/nvml-api/api/structnvmlGpuFabricInfo__v3__t.html) define when probe error status is valid.
- [NVML change log](https://docs.nvidia.com/deploy/nvml-api/change-log.html):
  driver/API availability and Blackwell NVLink counter changes.
- [NVML platform
  information](https://docs.nvidia.com/deploy/nvml-api/latest/api/structnvmlPlatformInfo__v2__t.html):
  raw platform fields.
- [NVML field
  identifiers](https://docs.nvidia.com/deploy/nvml-api/latest/api/group__nvmlFieldValueEnums.html):
  link-scoped counter meanings.
- [IMEX command
  service](https://docs.nvidia.com/multi-node-nvlink-systems/imex-guide/cmdservice.html):
  snapshot format and connectivity statuses.
- [DCGM field identifiers](https://docs.nvidia.com/datacenter/dcgm/latest/dcgm-api/dcgm-api-field-ids.html)
  list the IMEX daemon lifecycle states.
- [IMEX deployment
  models](https://docs.nvidia.com/multi-node-nvlink-systems/imex-guide/deployment.html):
  persistent and job-scoped operation.
- The [DGX GB compute tray specifications](https://docs.nvidia.com/dgx/dgxgb200-user-guide/hardware.html) give the GB200 and GB300 cluster NIC counts separately from storage and management.
- The [GB300 tray hardware](https://docs.nvidia.com/reference-architectures/nvl72-ai-factory/components)
  and [network architecture](https://docs.nvidia.com/reference-architectures/nvl72-ai-factory/network-logical-architecture)
  describe the ConnectX-8 interfaces and single- and dual-plane network layouts.
