package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"time"

	apiv1 "github.com/leptonai/gpud/api/v1"
	cmdcommon "github.com/leptonai/gpud/cmd/common"
	"github.com/leptonai/gpud/components"
	nvidiainfiniband "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband"
	nvidiaprocesses "github.com/leptonai/gpud/components/accelerator/nvidia/processes"
	"github.com/leptonai/gpud/components/all"
	nvidiacommon "github.com/leptonai/gpud/pkg/config/common"
	pkgfirmware "github.com/leptonai/gpud/pkg/firmware"
	"github.com/leptonai/gpud/pkg/log"
	pkgmachineinfo "github.com/leptonai/gpud/pkg/machine-info"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/providers"
)

var getProvider = pkgmachineinfo.GetProviderWithContext

type jsonScanComponent struct {
	Component string                `json:"component"`
	Health    apiv1.HealthStateType `json:"health"`
	Summary   string                `json:"summary"`
	States    apiv1.HealthStates    `json:"states"`
}

type jsonScanReport struct {
	MachineInfo *apiv1.MachineInfo  `json:"machine_info"`
	Provider    *providers.Info     `json:"provider,omitempty"`
	Components  []jsonScanComponent `json:"components"`
}

func toJSONScanComponent(result components.CheckResult) jsonScanComponent {
	component := result.ComponentName()
	states := result.HealthStates()
	if component == nvidiaprocesses.Name {
		// The process diagnostic payload includes workload arguments and
		// environment values. Keep them out of exported health reports.
		states = slices.Clone(states)
		for i := range states {
			states[i].ExtraInfo = nil
		}
	}
	if states == nil {
		states = apiv1.HealthStates{}
	}
	return jsonScanComponent{
		Component: component,
		Health:    result.HealthStateType(),
		Summary:   result.Summary(),
		States:    states,
	}
}

func writeJSONScanReport(w io.Writer, report jsonScanReport) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(report)
}

func printSummary(result components.CheckResult) {
	header := cmdcommon.CheckMark
	if result.HealthStateType() != apiv1.HealthStateTypeHealthy {
		header = cmdcommon.WarningSign
	}
	fmt.Printf("%s %s\n", header, result.Summary())
	fmt.Println(result.String())
	// One-shot scans have no health API consumer. Preserve query errors and
	// recovery guidance here as well as in daemon health responses.
	for _, state := range result.HealthStates() {
		if state.Error != "" {
			fmt.Printf("%s error: %s\n", state.Component, state.Error)
		}
		if state.SuggestedActions != nil {
			fmt.Printf("%s suggested actions: %v %s\n", state.Component,
				state.SuggestedActions.RepairActions, state.SuggestedActions.Description)
		}
	}
	println()
}

// Runs the scan operations.
func Scan(ctx context.Context, opts ...OpOption) error {
	op := &Op{}
	if err := op.applyOpts(opts); err != nil {
		return err
	}

	if op.jsonWriter == nil {
		fmt.Printf("\n\n%s scanning the host (GOOS %s)\n\n", cmdcommon.InProgress, runtime.GOOS)
	}

	var nvmlInstance nvidianvml.Instance
	var err error
	if op.failureInjector != nil && (len(op.failureInjector.GPUUUIDsWithGPULost) > 0 ||
		len(op.failureInjector.GPUUUIDsWithGPURequiresReset) > 0 ||
		len(op.failureInjector.GPUUUIDsWithFabricStateHealthSummaryUnhealthy) > 0 ||
		op.failureInjector.GPUProductNameOverride != "") {
		// If failure injector is configured for NVML-level errors or product name override, use it
		nvmlInstance, err = nvidianvml.NewWithFailureInjector(&nvidianvml.FailureInjectorConfig{
			GPUUUIDsWithGPULost:                           op.failureInjector.GPUUUIDsWithGPULost,
			GPUUUIDsWithGPURequiresReset:                  op.failureInjector.GPUUUIDsWithGPURequiresReset,
			GPUUUIDsWithFabricStateHealthSummaryUnhealthy: op.failureInjector.GPUUUIDsWithFabricStateHealthSummaryUnhealthy,
			GPUProductNameOverride:                        op.failureInjector.GPUProductNameOverride,
		})
	} else {
		nvmlInstance, err = nvidianvml.New()
	}
	if err != nil {
		return err
	}

	// This one-shot process has no background collector, so read firmware now.
	pkgfirmware.RefreshWithin(ctx, pkgfirmware.Options{
		NVMLInstance:           nvmlInstance,
		InfinibandClassRootDir: op.infinibandClassRootDir,
	}, time.Minute)

	mi, err := pkgmachineinfo.GetMachineInfo(nvmlInstance)
	if err != nil {
		return err
	}
	if op.jsonWriter == nil {
		fmt.Printf("\n%s machine info\n", cmdcommon.CheckMark)
		mi.RenderTable(os.Stdout)
	}

	providerInfo := getProvider(ctx, "")
	if providerInfo != nil && op.jsonWriter == nil {
		fmt.Printf("\n%s provider info\n", cmdcommon.CheckMark)
		providerInfo.RenderTable(os.Stdout)
	}

	if op.infinibandExpectedPortStates != nil {
		// Development Rubin trays need not match the reference NVL72 NIC layout.
		// Never replace an explicit inventory (including zero) with a SKU default.
		nvidiainfiniband.SetDefaultExpectedPortStates(*op.infinibandExpectedPortStates)
	} else if mi.GPUInfo != nil && mi.GPUInfo.Product != "" {
		threshold, err := nvidiainfiniband.SupportsInfinibandPortRate(mi.GPUInfo.Product)
		if err == nil {
			log.Logger.Infow("setting default expected port states", "product", mi.GPUInfo.Product, "at_least_ports", threshold.AtLeastPorts, "at_least_rate", threshold.AtLeastRate)
			nvidiainfiniband.SetDefaultExpectedPortStates(threshold)
		}
	}

	gpudInstance := &components.GPUdInstance{
		RootCtx:                      ctx,
		ExperimentalHealthValidation: op.experimentalHealthValidation,

		MachineID: mi.MachineID,

		NVMLInstance: nvmlInstance,
		NVIDIAToolOverwrites: nvidiacommon.ToolOverwrites{
			InfinibandClassRootDir:    op.infinibandClassRootDir,
			ExcludedInfinibandDevices: op.excludedInfinibandDevices,
		},

		EventStore:       nil,
		RebootEventStore: nil,

		MountPoints:  []string{"/"},
		MountTargets: []string{"/var/lib/kubelet"},

		FailureInjector: op.failureInjector,
	}

	report := jsonScanReport{
		MachineInfo: mi,
		Provider:    providerInfo,
		Components:  make([]jsonScanComponent, 0),
	}
	for _, c := range all.All() {
		c, err := c.InitFunc(gpudInstance)
		if err != nil {
			return err
		}
		if !c.IsSupported() {
			continue
		}
		result := c.Check()
		if op.jsonWriter != nil {
			report.Components = append(report.Components, toJSONScanComponent(result))
		} else {
			printSummary(result)
		}
	}

	if op.jsonWriter != nil {
		return writeJSONScanReport(op.jsonWriter, report)
	}

	fmt.Printf("\n\n%s scan complete\n\n", cmdcommon.CheckMark)
	return nil
}
