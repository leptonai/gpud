// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package fabricmanager tracks NVIDIA fabric manager and fabric health monitoring services.
//
// # Fabric Management Architecture
//
// NVIDIA systems use different fabric management and monitoring approaches depending on the GPU generation:
//
// ## Pre-NVL5 Systems (DGX A100, DGX H100, HGX A100, HGX H100)
//
// Traditional nvidia-fabricmanager daemon running on compute nodes:
//   - Service: nvidia-fabricmanager.service
//   - Port: 6666 (FM_CMD_PORT_NUMBER)
//   - Architecture: Userspace daemon managing NVSwitch kernel driver
//   - Requires: /dev/nvidia-switch* devices via kernel driver
//   - Monitoring: Service activeness via port check
//   - Reference: https://docs.nvidia.com/datacenter/tesla/fabric-manager-user-guide/
//
// ## NVL5+ Systems (GB200 NVL72)
//
// Distributed fabric management architecture with NVML-based health monitoring:
//
// ### NVLink Switch Trays - Run NVOS (NVSwitch Operating System)
//
// NVOS includes integrated fabric management services:
//
//	Quote: "NVOS includes the NVLink Subnet Manager (NVLSM), the Fabric Manager (FM),
//	       NMX services such as NMX-Controller and NMX-Telemetry, and the NVSwitch firmware."
//	Reference: https://docs.nvidia.com/networking/display/nvidianvosusermanualfornvlinkswitchesv25021884/cluster+management
//
//	Quote: "NVOS software image includes the NMX-C application, the FM application,
//	       and the NVLSM application, with no standalone software installation required
//	       for these components."
//	Reference: https://docs.nvidia.com/multi-node-nvlink-systems/mnnvl-user-guide/overview.html
//
// NMX-Controller (NMX-C) - Provides Global Fabric Manager (GFM):
//
//	Quote: "In the GB200 NVL the SDN services are the subnet manager (SM) and
//	       global fabric manager (GFM)"
//	Reference: https://docs.nvidia.com/networking/display/nmxcv11/nmx-controller
//
// ### Compute Nodes - Run NVSM (NVIDIA System Management)
//
// NVSM provides system management and exposes fabric health via NVML APIs:
//   - Services: nvsm-core.service, nvsm-api-gateway.service
//   - Port: 273 (nvsm-api-gateway REST API)
//   - Function: Monitors system health, exposes fabric state via nvmlDeviceGetGpuFabricInfo*
//   - Reference: https://docs.nvidia.com/datacenter/nvsm/nvsm-user-guide/latest/
//   - Reference: https://docs.nvidia.com/dgx/dgxgb200-user-guide/software.html
//
// On GB200 compute nodes:
//   - Traditional fabric-manager daemon (port 6666) does NOT run
//   - NMX services do NOT run (they run on switch trays, not compute nodes)
//   - Fabric management is handled by NVOS on the switch trays
//   - NVSM handles system management and exposes fabric health telemetry via NVML
//
// Attempting to start traditional fabric-manager on GB200 fails with NV_WARN_NOTHING_TO_DO
// because no NVSwitch kernel driver/devices are present on compute nodes.
// Reference: https://github.com/NVIDIA/gpu-operator/issues/610
//
// # Fabric Health Monitoring via NVML
//
// For GB200 and newer GPUs that support fabric state telemetry, this component uses:
//   - nvmlDeviceGetGpuFabricInfo() for basic fabric info (V1 API)
//   - nvmlDeviceGetGpuFabricInfoV().V3() for detailed health metrics (V3 API)
//
// The V3 API provides comprehensive health information including:
//   - Clique ID and Cluster UUID
//   - Fabric state (Not Started, In Progress, Completed)
//   - Health summary (Healthy, Unhealthy, Limited Capacity)
//   - Detailed health mask covering:
//   - Bandwidth status (Full, Degraded)
//   - Route recovery progress
//   - Route health status
//   - Access timeout recovery
//
// # Detection Strategy
//
// This component checks for fabric management/monitoring in the following order:
//  1. Check if nvmlDeviceGetGpuFabricInfo* is supported (GB200 NVL72 and newer)
//     - If supported, use NVML fabric state APIs for health monitoring
//     - This path is taken for systems with NVSM-based fabric telemetry
//  2. Check traditional fabric-manager on port 6666 (Pre-NVL5 systems)
//     - For DGX A100, DGX H100, HGX A100, HGX H100
//     - Validates service activeness and monitors logs for errors
package fabricmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/components/accelerator/nvidia/fabric"
	"github.com/leptonai/gpud/pkg/eventstore"
	pkghost "github.com/leptonai/gpud/pkg/host"
	"github.com/leptonai/gpud/pkg/log"
	netutil "github.com/leptonai/gpud/pkg/netutil"
	"github.com/leptonai/gpud/pkg/nvidia/driverroot"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	nvidiapci "github.com/leptonai/gpud/pkg/nvidia/pci"
)

const (
	// Name is the component name reported by the NVIDIA fabric manager checker.
	Name = "accelerator-nvidia-fabric-manager"

	// defaultFabricManagerPort is the TCP port for traditional nvidia-fabricmanager API (FM_CMD_PORT_NUMBER).
	// Used on Pre-NVL5 systems: DGX A100, DGX H100, HGX A100, HGX H100.
	// The traditional fabric-manager daemon runs on compute nodes and manages
	// NVSwitch devices via kernel driver.
	// Reference: https://docs.nvidia.com/datacenter/tesla/fabric-manager-user-guide/index.html#the-fabric-manager-api-tcp-port
	defaultFabricManagerPort = 6666
)

var _ components.Component = &component{}

type component struct {
	checkMu sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc

	nvmlInstance       nvidianvml.Instance
	fabricRegistration fabric.Registration
	getTimeNowFunc     func() time.Time

	getCountLspci func(ctx context.Context) (int, error)

	collectFabricStateFunc  func() fabricStateReport
	checkNVSwitchExistsFunc func() bool

	checkFMExistsFunc func() bool
	checkFMActiveFunc func() bool

	// checkIMEXActiveFunc reports whether the nvidia-imex daemon is running.
	checkIMEXActiveFunc func() bool

	eventBucket      eventstore.Bucket
	logLineProcessor *logLineProcessor

	// testingMode is true when failure injection is configured (e.g., --gpu-product-name override).
	// In testing mode, we skip certain real-world validations like the GPU count check.
	testingMode bool

	lastMu          sync.RWMutex
	lastCheckResult *checkResult
}

// New creates the NVIDIA fabric manager component.
func New(gpudInstance *components.GPUdInstance) (components.Component, error) {
	cctx, ccancel := context.WithCancel(gpudInstance.RootCtx)
	c := &component{
		ctx:    cctx,
		cancel: ccancel,

		nvmlInstance: gpudInstance.NVMLInstance,

		getCountLspci: func(ctx context.Context) (int, error) {
			devs, err := nvidiapci.ListPCIGPUs(ctx)
			if err != nil {
				return 0, err
			}
			return len(devs), nil
		},

		collectFabricStateFunc: func() fabricStateReport {
			return collectFabricState(gpudInstance.NVMLInstance)
		},
		checkNVSwitchExistsFunc: func() bool {
			devCnt := len(gpudInstance.NVMLInstance.Devices())
			if devCnt <= 1 {
				return false
			}

			lines, err := ListPCINVSwitches(cctx)
			if err != nil {
				log.Logger.Errorw("failed to list nvidia pci switches", "error", err)

				// Fallback to nvidia-smi nvlink detection method
				lines, err = CountSMINVSwitches(cctx)
				if err != nil {
					log.Logger.Errorw("failed to count nvidia smi nvlink switches", "error", err)
					return false
				}
			}
			return len(lines) > 0
		},

		checkFMExistsFunc: checkFMExists,
		checkFMActiveFunc: checkFMActive,
		checkIMEXActiveFunc: func() bool {
			// IMEX runs as a host systemd service on bare metal and as a
			// ComputeDomain daemon pod under the NVIDIA DRA driver; scanning the
			// host /proc (hostPID DaemonSet or bare metal) observes both.
			return processRunning("/proc", "nvidia-imex")
		},

		// Enable testing mode when failure injection is configured (e.g., --gpu-product-name override).
		// External rack fabrics also do not depend on the number of local GPUs.
		testingMode: gpudInstance.FailureInjector != nil && gpudInstance.FailureInjector.GPUProductNameOverride != "",
	}

	if gpudInstance.EventStore != nil {
		var err error
		c.eventBucket, err = gpudInstance.EventStore.Bucket(Name)
		if err != nil {
			ccancel()
			return nil, err
		}
	}

	if c.checkFMExistsFunc() && c.eventBucket != nil {
		w, err := newWatcher(defaultWatchCommands)
		if err != nil {
			ccancel()
			return nil, err
		}
		c.logLineProcessor = newLogLineProcessor(cctx, w, Match, c.eventBucket)
	}

	if err := c.fabricRegistration.Open(c.ctx, gpudInstance.DBRW, Name, pkghost.BootID()); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *component) Name() string { return Name }

func (c *component) Tags() []string {
	return []string{
		"accelerator",
		"gpu",
		"nvidia",
		Name,
	}
}

func (c *component) IsSupported() bool {
	if c.nvmlInstance == nil {
		return false
	}
	return c.nvmlInstance.NVMLExists() && c.nvmlInstance.ProductName() != ""
}

func (c *component) Start() error {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()

		for {
			_ = c.Check()

			select {
			case <-c.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return nil
}

func (c *component) LastHealthStates() apiv1.HealthStates {
	c.lastMu.RLock()
	lastCheckResult := c.lastCheckResult
	c.lastMu.RUnlock()
	return lastCheckResult.HealthStates()
}

func (c *component) Events(ctx context.Context, since time.Time) (apiv1.Events, error) {
	if c.logLineProcessor == nil {
		return nil, nil
	}
	return c.logLineProcessor.getEvents(ctx, since)
}

func (c *component) Close() error {
	log.Logger.Debugw("closing component")

	c.cancel()

	if c.logLineProcessor != nil {
		c.logLineProcessor.close()
	}
	if c.eventBucket != nil {
		c.eventBucket.Close()
	}

	return nil
}

func (c *component) Check() components.CheckResult {
	// Keep collection timestamps, registration deadlines, and result publication ordered.
	c.checkMu.Lock()
	defer c.checkMu.Unlock()

	log.Logger.Infow("checking nvidia fabric manager")

	cr := &checkResult{
		Evaluation: apiv1.Evaluated(),
		ts:         time.Now(),
	}
	if c.getTimeNowFunc != nil {
		cr.ts = c.getTimeNowFunc()
	}
	defer func() {
		if cr.err != nil && cr.Evaluated != nil && *cr.Evaluated {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
		}
		c.lastMu.Lock()
		c.lastCheckResult = cr
		c.lastMu.Unlock()
	}()

	inst, release := nvidianvml.Acquire(c.nvmlInstance)
	defer release()
	if inst == nil {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML instance is nil"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		return cr
	}
	if !inst.NVMLExists() {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML library is not loaded"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		return cr
	}
	// Check for NVML initialization errors first.
	// This handles cases like "error getting device handle for index 'N': Unknown Error"
	// which corresponds to nvidia-smi showing "Unable to determine the device handle for GPU".
	if err := inst.InitError(); err != nil {
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
		cr.health = apiv1.HealthStateTypeUnhealthy
		cr.reason = fmt.Sprintf("NVML initialization error: %v", err)
		cr.suggestedActions = &apiv1.SuggestedActions{
			RepairActions: []apiv1.RepairActionType{
				apiv1.RepairActionTypeRebootSystem,
			},
		}
		return cr
	}
	if inst.ProductName() == "" {
		cr.health = apiv1.HealthStateTypeHealthy
		cr.reason = "NVIDIA NVML is loaded but GPU is not detected (missing product name)"
		cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)
		return cr
	}

	// Fabric State Health Check via NVML APIs
	//
	// This block checks fabric health using nvmlDeviceGetGpuFabricInfo* APIs.
	// It is the ONLY code path where the "--gpu-uuids-with-fabric-state-health-summary-unhealthy"
	// failure injection flag takes effect.
	//
	// IMPORTANT: The flag is IGNORED (has no effect) in the following cases
	// UNLESS you also use "--gpu-product-name" to override the product name:
	//
	//   1. PCIe GPU variants (H100-PCIe, H200-PCIe):
	//      - FabricStateSupported() returns false because PCIe cards don't have NVSwitch fabric
	//      - WORKAROUND: Use --gpu-product-name="NVIDIA H100 80GB HBM3" to simulate SXM variant
	//
	//   2. Products without NVML fabric telemetry (A100, V100, etc.):
	//      - FabricStateSupported() returns false; supported Hopper/Blackwell variants use NVML
	//      - WORKAROUND: Use --gpu-product-name="NVIDIA H100 80GB HBM3" to simulate H100-SXM
	//
	//   3. Single-GPU systems (count < 2):
	//      - In production, we skip the check because NVLink fabric requires multiple GPUs
	//      - WORKAROUND: Using --gpu-product-name enables "testing mode" which bypasses this check
	//
	// TESTING: To test fabric state injection on ANY system (including single H100-PCIe):
	//
	//   gpud run \
	//     --gpu-product-name="NVIDIA H100 80GB HBM3" \
	//     --gpu-uuids-with-fabric-state-health-summary-unhealthy=GPU-xxxxx-...
	//
	// When effective, the failure injection works by:
	//   1. Server creates NVML instance with FailureInjectorConfig (pkg/server/server.go)
	//   2. Matching GPU devices are wrapped with testDevice (pkg/nvidia/nvml/device/device.go)
	//   3. testDevice.GetFabricState() returns HealthSummary=UNHEALTHY (pkg/nvidia/nvml/device/test_device.go)
	//   4. collectFabricState() detects the unhealthy state via GetIssues() (fabric_state.go)
	//   5. This Check() method sets health=Unhealthy based on the report
	//
	caps := inst.Capabilities()
	// Match the effective family used by NVLink, including product overrides.
	isRubin := caps.Rubin
	nonPCIFabric := caps.NonPCIFabricCandidate
	externalFabric := caps.ExternalFabricCandidate
	fmRequired := inst.FabricManagerSupported()
	if inst.FabricStateSupported() {
		cr.FabricStateSupported = true

		// Skip the GPU count check in testing mode (when --gpu-product-name is used).
		// Rubin must also probe when C2C is unavailable: one visible GPU cannot
		// rule out a rack partition, and NVML can still report its fabric faults.
		if !c.testingMode && !externalFabric && !isRubin && c.getCountLspci != nil {
			count, err := c.getCountLspci(c.ctx)
			if err != nil {
				log.Logger.Warnw("failed to count GPUs via lspci for fabric check", "error", err)
			} else if count < 2 {
				// The "fabric" here is NVLink/NVSwitch that bonds multiple GPUs; Fabric Manager docs explain it needs multi-GPU fabrics https://docs.nvidia.com/datacenter/tesla/fabric-manager-user-guide/index.html#:~:text=To%20additionally%20scale%20the%20performance,at%20the%20total%20NVLink%20speed.
				// With only one GPU there is nothing for NVLink to wire together, and NVML responds like on single-GPU H200 boxes where FabricState shows "Not Supported" with "Unknown Error" status.
				log.Logger.Warnw("skipping fabric state check because NVLink fabric requires multiple GPUs", "gpu_count", count)
				cr.health = apiv1.HealthStateTypeHealthy
				cr.reason = fmt.Sprintf("detected %d NVIDIA GPU device(s); skipping fabric state check", count)
				cr.FabricStateReason = cr.reason
				cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
				return cr
			}
		}

		// Skip fabric state check if NVSwitch hardware is not detected.
		// Some GPU configurations (e.g., GH200 standalone, PCIe cards) support the fabric state
		// API at the product level but don't have NVSwitch hardware. In these cases, the NVML
		// fabric state API returns "Not Supported" which should not be treated as unhealthy.
		// Blackwell switches behind CX7 and external rack switches are not PCIe devices
		// on the host; those products must probe NVML before deciding applicability.
		// Ref: https://www.nvidia.com/en-us/data-center/grace-hopper-superchip/
		// Ref: https://docs.nvidia.com/datacenter/tesla/fabric-manager-user-guide/index.html
		if !c.testingMode && !nonPCIFabric && c.checkNVSwitchExistsFunc != nil && !c.checkNVSwitchExistsFunc() {
			log.Logger.Infow("skipping fabric state check because NVSwitch not detected")
			cr.health = apiv1.HealthStateTypeHealthy
			cr.reason = inst.ProductName() + ": NVSwitch not detected, skipping fabric state check"
			cr.FabricStateReason = cr.reason
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
			return cr
		}

		report := c.collectFabricStateFunc()
		cr.FabricStates = report.Entries
		cr.affectedGPUUUIDs = report.AffectedGPUUUIDs
		if report.Evaluated != nil {
			cr.Evaluation = report.Evaluation
		}

		if report.AllUnsupported && !c.testingMode && c.checkNVSwitchExistsFunc != nil &&
			fabric.Report(report).UnsupportedWithoutFabric(caps.ExplicitNVL72, c.checkNVSwitchExistsFunc()) {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
			cr.FabricStateSupported = false
			cr.health = apiv1.HealthStateTypeHealthy
			cr.reason = inst.ProductName() + ": fabric telemetry unsupported and no NVSwitch detected; skipping fabric state check"
			cr.FabricStateReason = cr.reason
			return cr
		}
		if externalFabric && !isRubin && (report.ObservedFault || (report.Err == nil && !report.AllUnsupported)) {
			cr.faultScope = apiv1.FaultScopeNVLinkDomain
		}
		if report.Err != nil {
			// Preserve the query error in the health API as well as its reason;
			// registration's own error only describes checkpoint failures.
			cr.err = report.Err
			cr.suggestedActions = fabric.SuggestedActions(report.Err, apiv1.HealthStateTypeUnhealthy)
		}
		if report.Reason != "" {
			cr.FabricStateReason = report.Reason
		}
		health, reason, err := c.fabricRegistration.Evaluate(c.ctx, cr.ts, report.Pending, report.Failed || (!report.Healthy && !report.Pending))
		if report.Pending || err != nil {
			if err != nil && !report.ObservedFault {
				cr.faultScope = ""
			}
			cr.health = health
			cr.reason = reason + ": " + report.Reason
			cr.err = errors.Join(report.Err, err)
			cr.suggestedActions = fabric.SuggestedActions(errors.Join(report.Err, err), health)
			return c.checkLocalFabricManager(cr, fmRequired, nonPCIFabric)
		}

		// GB200 NVL72 Fabric Management Architecture
		//
		// On GB200 NVL72 systems, fabric management is handled differently than traditional systems:
		//
		// NVLink Switch Trays run NVOS (NVSwitch Operating System) which includes:
		//   - Fabric Manager (FM)
		//   - NVLink Subnet Manager (NVLSM)
		//   - NMX-Controller (provides Global Fabric Manager)
		//   - NMX-Telemetry
		//
		// Quote: "NVOS includes the NVLink Subnet Manager (NVLSM), the Fabric Manager (FM),
		//        NMX services such as NMX-Controller and NMX-Telemetry, and the NVSwitch firmware."
		// Reference: https://docs.nvidia.com/networking/display/nvidianvosusermanualfornvlinkswitchesv25021884/cluster+management
		//
		// Compute Nodes run NVSM (NVIDIA System Management) which:
		//   - Provides system management and monitoring
		//   - Exposes fabric health via nvmlDeviceGetGpuFabricInfo* APIs
		//   - Does NOT run traditional fabric-manager daemon (port 6666)
		//   - Does NOT run NMX services (those run on switch trays)
		//
		// Reference: https://docs.nvidia.com/datacenter/nvsm/nvsm-user-guide/latest/
		// Reference: https://docs.nvidia.com/dgx/dgxgb200-user-guide/software.html
		//
		// Attempting to start traditional fabric-manager on GB200 compute nodes fails with
		// NV_WARN_NOTHING_TO_DO because no NVSwitch kernel driver/devices are present.
		// Reference: https://github.com/NVIDIA/gpu-operator/issues/610
		//
		// Therefore, for GB200 and newer GPUs with fabric state support, we use NVML APIs
		// (nvmlDeviceGetGpuFabricInfo*) to monitor fabric health instead of checking for
		// the traditional fabric-manager daemon.

		if !report.Healthy {
			cr.suggestedActions = fabric.SuggestedActions(report.Err, apiv1.HealthStateTypeUnhealthy)
			log.Logger.Warnw("fabric state is not healthy", "reason", report.Reason, "error", report.Err)

			cr.health = apiv1.HealthStateTypeUnhealthy
			cr.reason = inst.ProductName() + " with unhealthy fabric state: " + report.Reason
		} else {
			cr.health = apiv1.HealthStateTypeHealthy
			cr.reason = inst.ProductName() + " checked fabric state"
		}

		// NVIDIA's NVL72 post-reboot verification includes "Verify that the
		// nvidia-imex service is active and running", because cross-node GPU
		// memory mapping over NVLink needs IMEX on every node in the domain.
		// https://docs.nvidia.com/dgx/dgxvr-user-guide/rack-reboot-sequence.html
		// The same documentation says IMEX starts "during system startup or
		// during the launch of the CUDA job", so a stopped daemon on an idle node
		// is a valid state. Record it for operators instead of changing health.
		// https://docs.nvidia.com/dgx/dgxvr-user-guide/software.html
		if isRubin && externalFabric && !report.AllUnsupported && c.checkIMEXActiveFunc != nil {
			if c.checkIMEXActiveFunc() {
				cr.IMEXState = imexStateRunning
			} else {
				cr.IMEXState = imexStateNotRunning
			}
			cr.reason = appendReason(cr.reason, "nvidia-imex "+cr.IMEXState)
		}
	}

	return c.checkLocalFabricManager(cr, fmRequired, nonPCIFabric)
}

// Check the applicable local service even while registration is pending, retaining
// fabric health so a live daemon cannot hide an unavailable fabric.
// fmRequired combines product support with fabric evidence gathered by Check.
func (c *component) checkLocalFabricManager(cr *checkResult, fmRequired, nonPCIFabric bool) *checkResult {
	if !fmRequired {
		if !cr.FabricStateSupported {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		}
		cr.FabricManagerActive = false

		// Preserve the independently observed fabric health.
		if cr.health == "" {
			cr.health = apiv1.HealthStateTypeHealthy
		}
		cr.reason = appendReason(cr.reason, c.nvmlInstance.ProductName()+" does not support fabric manager")

		// no reason to proceed the fabric-manager activeness checks
		return cr
	}

	if !nonPCIFabric && c.checkNVSwitchExistsFunc != nil && !c.checkNVSwitchExistsFunc() {
		cr.FabricManagerActive = false

		// Preserve the independently observed fabric health.
		if cr.health == "" {
			cr.health = apiv1.HealthStateTypeHealthy
		}
		cr.reason = appendReason(cr.reason, "NVSwitch not detected, skipping fabric manager check")
		if !cr.FabricStateSupported {
			cr.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		}

		// no reason to proceed the fabric-manager activeness checks
		return cr
	}

	if !c.checkFMExistsFunc() {
		cr.FabricManagerActive = false

		cr.health = apiv1.HealthStateTypeUnhealthy
		cr.reason = appendReason(cr.reason, "fabric manager supported but nv-fabricmanager executable not found")
		if cr.suggestedActions == nil {
			cr.suggestedActions = fabric.SuggestedActions(nil, cr.health)
		}

		// no reason to proceed the fabric-manager activeness checks
		return cr
	}

	active := c.checkFMActiveFunc()
	if !active {
		cr.FabricManagerActive = false

		// Check if FM reported "nothing to do" - this is not an error condition.
		// It means FM started but found no NVSwitch devices to manage.
		// This commonly happens on:
		// - GH200 standalone systems (NVLink-C2C only, no NVSwitch)
		// - Simple NVLink bridge configurations (2 GPUs with NVLink, no switch)
		// - PCIe GPU configurations
		// Ref: https://forums.developer.nvidia.com/t/nvidia-fabricmanager-running-error-with-nv-warn-nothing-to-do/272899
		// Ref: https://github.com/NVIDIA/gpu-operator/issues/610
		if c.hasNothingToDoEvent() {
			log.Logger.Infow("fabric manager reported nothing to do, treating as healthy")
			if cr.health == "" {
				cr.health = apiv1.HealthStateTypeHealthy
			}
			cr.reason = appendReason(cr.reason, "fabric manager has nothing to do (no NVSwitch devices)")
			return cr
		}

		if cr.health == "" || cr.health == apiv1.HealthStateTypeHealthy {
			cr.health = apiv1.HealthStateTypeUnhealthy
		}
		cr.reason = appendReason(cr.reason, "fabric manager found but not active")
		if cr.suggestedActions == nil {
			cr.suggestedActions = fabric.SuggestedActions(nil, cr.health)
		}

		return cr
	}

	cr.FabricManagerActive = true

	if cr.health != "" && cr.health != apiv1.HealthStateTypeHealthy {
		cr.reason = appendReason(cr.reason, "fabric manager found and active")
		return cr
	}

	cr.health = apiv1.HealthStateTypeHealthy
	cr.reason = "fabric manager found and active"

	return cr
}

// appendReason combines an existing reason with an additional fragment.
func appendReason(existing, addition string) string {
	if existing == "" {
		return addition
	}
	if addition == "" {
		return existing
	}
	return existing + "; " + addition
}

// hasNothingToDoEvent checks if the fabric manager has recently reported NV_WARN_NOTHING_TO_DO.
// This indicates that FM started but found no NVSwitch devices to manage, which is a healthy state.
func (c *component) hasNothingToDoEvent() bool {
	if c.eventBucket == nil {
		return false
	}

	// Check for events in the last 10 minutes
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()

	since := time.Now().Add(-10 * time.Minute)
	events, err := c.eventBucket.Get(ctx, since)
	if err != nil {
		log.Logger.Warnw("failed to query events for nothing_to_do check", "error", err)
		return false
	}

	for _, ev := range events {
		if ev.Name == EventNVSwitchNothingToDo {
			log.Logger.Debugw("found nothing_to_do event", "event_time", ev.Time)
			return true
		}
	}
	return false
}

// checkFMExists returns true if the fabric manager executable is found in the system.
// In addition to PATH, it probes the well-known driver roots that the gpud
// DaemonSet mounts by default: on GPU Operator-managed nodes the
// nv-fabricmanager binary is installed under the Operator's driver tree
// (/run/nvidia/driver/usr/bin) rather than on the host system paths, so a
// PATH-only lookup reports a false "executable not found" (LEP-6440, verified
// on GPU Operator-managed clusters (e.g. with GPU Operator 26.3.2): binary absent from
// /host/usr/bin and /host/usr/sbin, present at
// /run/nvidia/driver/usr/bin/nv-fabricmanager inside the same gpud pod that
// reported it missing).
func checkFMExists() bool {
	p, err := exec.LookPath("nv-fabricmanager")
	if err == nil && p != "" {
		return true
	}
	return checkFMExistsInRoots(driverroot.Existing())
}

// checkFMExistsInRoots returns true if the nv-fabricmanager executable exists
// under any of the given driver roots. It takes the roots as a parameter (so
// tests can point the probe at temporary directories) and is a no-op when no
// driver root is mounted, preserving the bare-metal/systemd behavior.
func checkFMExistsInRoots(roots []string) bool {
	for _, dir := range driverroot.BinDirs(roots...) {
		if st, err := os.Stat(filepath.Join(dir, "nv-fabricmanager")); err == nil && !st.IsDir() {
			return true
		}
	}
	return false
}

// checkFMActive returns true if the traditional fabric manager is active by checking its listening port.
//
// Checks port 6666 (FM_CMD_PORT_NUMBER) for the traditional nvidia-fabricmanager daemon.
// This is used on Pre-NVL5 systems (DGX A100, DGX H100, HGX A100, HGX H100) where the
// fabric-manager daemon runs on compute nodes and manages NVSwitch devices via kernel driver.
//
// For GB200 NVL72 systems, this check will fail (return false) because:
//   - Traditional fabric-manager daemon does NOT run on compute nodes
//   - Fabric management is integrated into NVOS running on NVLink Switch Trays
//   - NVSM provides fabric health monitoring via nvmlDeviceGetGpuFabricInfo* APIs
//
// In such cases, the component uses the FabricStateSupported check instead, which is
// evaluated earlier in the Check() method and bypasses this traditional fabric manager check.
//
// Reference: https://docs.nvidia.com/datacenter/tesla/fabric-manager-user-guide/index.html#the-fabric-manager-api-tcp-port
//
// Alternative implementation: We could check dbus connection to see if the systemd
// "nvidia-fabricmanager" service is active, but port checking is simpler and sufficient.
func checkFMActive() bool {
	if netutil.IsPortOpen(defaultFabricManagerPort) {
		return true
	}

	// The port check alone is insufficient when the GPU Operator runs fabric
	// manager inside its driver container: the FM process is alive (started by
	// the driver DaemonSet with the nvswitch fabricmanager.cfg) but does not
	// listen on port 6666 on the host (LEP-6440, verified on GPU Operator clusters:
	// "nv-fabricmanager -c /usr/share/nvidia/nvswitch/fabricmanager.cfg" alive
	// as host pid 39063, no :6666 listener in /proc/net/tcp, systemd unit
	// nvidia-fabricmanager.service inactive). gpud's DaemonSet runs with
	// hostPID, and on bare metal /proc is the host's, so scanning /proc covers
	// both deployment modes.
	return processRunning("/proc", "nv-fabricmanager")
}

// processRunning returns true if a process named name is found under the
// given proc root ("/proc" in production; a temporary directory in tests).
// It matches on the basename of argv[0], which is more precise than
// /proc/<pid>/comm (comm is truncated to 15 bytes and would read
// "nv-fabricmanage").
func processRunning(procRoot, name string) bool {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join(procRoot, entry.Name(), "cmdline"))
		if err != nil || len(cmdline) == 0 {
			continue
		}
		argv0 := strings.SplitN(string(cmdline), "\x00", 2)[0]
		if filepath.Base(argv0) == name {
			return true
		}
	}
	return false
}

const (
	imexStateRunning    = "running"
	imexStateNotRunning = "not running"
)

var _ components.CheckResult = &checkResult{}

type checkResult struct {
	affectedGPUUUIDs []string
	faultScope       apiv1.FaultScope

	apiv1.Evaluation

	// FabricManagerActive is true if the fabric manager is active.
	// By default, it checks the "nv-fabricmanager" default listening port 6666.
	FabricManagerActive bool `json:"fabric_manager_active"`

	// FabricStateSupported reports whether NVML fabric state telemetry is
	// available for this GPU generation (e.g. GB200 via NVOS/NVSM).
	FabricStateSupported bool `json:"fabric_state_supported,omitempty"`
	// FabricStates captures per-GPU fabric probe results pulled from
	// nvmlDeviceGetGpuFabricInfo*.
	FabricStates []device.FabricStateEntry `json:"fabric_states,omitempty"`
	// FabricStateReason captures any aggregated fabric health warnings.
	FabricStateReason string `json:"fabric_state_reason,omitempty"`
	// IMEXState records whether nvidia-imex is running once a multi-node
	// NVLink fabric is in use. Empty when IMEX is not applicable.
	IMEXState string `json:"imex_state,omitempty"`

	// timestamp of the last check
	ts time.Time
	// error from the last check
	err error

	// tracks the healthy evaluation result of the last check
	health apiv1.HealthStateType
	// tracks the suggested actions for the last check
	suggestedActions *apiv1.SuggestedActions
	// tracks the reason of the last check
	reason string
}

func (cr *checkResult) ComponentName() string {
	return Name
}

func (cr *checkResult) String() string {
	if cr == nil {
		return ""
	}

	// If fabric state is supported and we have entries, render the fabric state table
	if cr.FabricStateSupported && len(cr.FabricStates) > 0 {
		var buf bytes.Buffer
		for i, state := range cr.FabricStates {
			if i > 0 {
				buf.WriteString("\n")
			}
			state.RenderTable(&buf)
		}
		return buf.String()
	}

	// Otherwise, fall back to simple fabric manager status
	if cr.FabricManagerActive {
		return "fabric manager is active"
	}

	return "fabric manager is not active"
}

func (cr *checkResult) Summary() string {
	if cr == nil {
		return ""
	}
	return cr.reason
}

func (cr *checkResult) HealthStateType() apiv1.HealthStateType {
	if cr == nil {
		return ""
	}
	return cr.health
}

func (cr *checkResult) getError() string {
	if cr == nil || cr.err == nil {
		return ""
	}
	return cr.err.Error()
}

func (cr *checkResult) HealthStates() apiv1.HealthStates {
	if cr == nil {
		return apiv1.HealthStates{
			{
				Time:       metav1.NewTime(time.Now().UTC()),
				Component:  Name,
				Name:       Name,
				Health:     apiv1.HealthStateTypeHealthy,
				Reason:     "no data yet",
				Evaluation: apiv1.NotEvaluated(apiv1.NotEvaluatedNoData),
			},
		}
	}

	state := apiv1.HealthState{
		Evaluation:       cr.Evaluation,
		Time:             metav1.NewTime(cr.ts),
		Component:        Name,
		Name:             Name,
		Reason:           cr.reason,
		Error:            cr.getError(),
		Health:           cr.health,
		SuggestedActions: cr.suggestedActions,
	}

	b, _ := json.Marshal(cr)
	state.ExtraInfo = map[string]string{"data": string(b)}
	if cr.FabricStateSupported {
		entries, _ := json.Marshal(cr.FabricStates)
		state.ExtraInfo["fabric_states"] = string(entries)
	}
	if cr.faultScope == apiv1.FaultScopeNVLinkDomain && !errors.Is(cr.err, nvmlerrors.ErrGPULost) && !errors.Is(cr.err, nvmlerrors.ErrGPURequiresReset) {
		state.FaultScope = cr.faultScope
	}
	if state.FaultScope == apiv1.FaultScopeNVLinkDomain && state.Health == apiv1.HealthStateTypeUnhealthy {
		state.SuggestedActions = &apiv1.SuggestedActions{RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeCheckSharedFabric}}
	}
	state.SetAffectedGPUs(cr.affectedGPUUUIDs...)
	return apiv1.HealthStates{state}
}
