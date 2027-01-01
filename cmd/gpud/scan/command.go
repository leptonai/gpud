// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/urfave/cli"
	"go.uber.org/zap"

	"github.com/leptonai/gpud/cmd/gpud/common"
	gpudcomponents "github.com/leptonai/gpud/components"
	componentsnvidiagpucounts "github.com/leptonai/gpud/components/accelerator/nvidia/gpu-counts"
	componentsnvidiainfinibanditypes "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	componentsnvlink "github.com/leptonai/gpud/components/accelerator/nvidia/nvlink"
	componentssxid "github.com/leptonai/gpud/components/accelerator/nvidia/sxid"
	componentstemperature "github.com/leptonai/gpud/components/accelerator/nvidia/temperature"
	componentsxid "github.com/leptonai/gpud/components/accelerator/nvidia/xid"
	componentsnfs "github.com/leptonai/gpud/components/nfs"
	"github.com/leptonai/gpud/pkg/config"
	"github.com/leptonai/gpud/pkg/log"
	pkgnfschecker "github.com/leptonai/gpud/pkg/nfs-checker"
	"github.com/leptonai/gpud/pkg/scan"
)

// ErrorCode identifies a scan failure in JSON output.
const ErrorCode = "scan_failed"

// OnUsageError handles failures that occur before the scan action is called.
// urfave/cli discards the parsed flag set on error, so consult the original
// arguments for the requested output format.
func OnUsageError(ctx *cli.Context, err error, _ bool) error {
	args := ctx.Parent().Args().Tail()
	takesValue := make(map[string]bool)
	for _, flag := range ctx.Command.Flags {
		if f, ok := flag.(cli.DocGenerationFlag); ok && f.TakesValue() {
			for _, name := range strings.Split(flag.GetName(), ",") {
				name = strings.TrimSpace(name)
				takesValue["-"+name] = true
				takesValue["--"+name] = true
			}
		}
	}
	var format string
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		if takesValue[name] && !hasValue && i+1 < len(args) && args[i+1] != "--" {
			i++
			value = args[i]
		}
		if name == "--output-format" || name == "-output-format" {
			format, _ = common.ParseOutputFormat(value)
		}
	}
	if format == common.OutputFormatJSON {
		return common.WrapOutputError(format, ErrorCode, err)
	}

	_, _ = fmt.Fprintf(ctx.App.Writer, "Incorrect Usage: %s\n\n", err)
	_ = cli.ShowCommandHelp(ctx, ctx.Command.Name)
	return err
}

func CreateCommand() func(*cli.Context) error {
	return func(cliContext *cli.Context) (retErr error) {
		outputFormat, err := common.ParseOutputFormat(cliContext.String("output-format"))
		if err != nil {
			return err
		}
		defer func() {
			retErr = common.WrapOutputError(outputFormat, ErrorCode, retErr)
		}()

		var jsonWriter io.Writer
		if outputFormat == common.OutputFormatJSON {
			log.SetLogger(nil)
			jsonWriter = cliContext.App.Writer
		}

		eventsRetentionPeriod := cliContext.Duration("events-retention-period")
		if eventsRetentionPeriod <= 0 {
			eventsRetentionPeriod = config.DefaultEventsRetentionPeriod.Duration
		}

		if eventsRetentionPeriod > 0 && !cliContext.IsSet("xid-lookback-period") {
			componentsxid.SetLookbackPeriod(eventsRetentionPeriod)
		}

		if cliContext.IsSet("xid-lookback-period") {
			componentsxid.SetLookbackPeriod(cliContext.Duration("xid-lookback-period"))
		}

		if eventsRetentionPeriod > 0 && !cliContext.IsSet("sxid-lookback-period") {
			componentssxid.SetLookbackPeriod(eventsRetentionPeriod)
		}

		if cliContext.IsSet("sxid-lookback-period") {
			componentssxid.SetLookbackPeriod(cliContext.Duration("sxid-lookback-period"))
		}

		// D-state process tracking (LEP-6029): a one-off scan cannot observe
		// consecutive checks, so on NVIDIA GPU machines the persistence threshold
		// auto-lowers to 1 and any current D-state nvidia process flags unhealthy
		if err := common.ApplyOSBlockedProcessThresholds(cliContext, common.DetectNvidiaGPU, true); err != nil {
			return err
		}

		return cmdScan(
			jsonWriter,
			cliContext.String("log-level"),
			cliContext.Int("gpu-count"),
			cliContext.String("infiniband-expected-port-states"),
			cliContext.String("nvlink-expected-link-states"),
			cliContext.String("nfs-checker-configs"),
			cliContext.String("infiniband-class-root-dir"),
			cliContext.String("gpu-uuids-with-row-remapping-pending"),
			cliContext.String("gpu-uuids-with-row-remapping-failed"),
			cliContext.String("gpu-uuids-with-hw-slowdown"),
			cliContext.String("gpu-uuids-with-hw-slowdown-thermal"),
			cliContext.String("gpu-uuids-with-hw-slowdown-power-brake"),
			cliContext.String("gpu-uuids-with-gpu-lost"),
			cliContext.String("gpu-uuids-with-gpu-requires-reset"),
			cliContext.String("gpu-uuids-with-fabric-state-health-summary-unhealthy"),
			cliContext.String("gpu-product-name"),
			cliContext.Bool("containerd-socket-missing"),
			cliContext.Int("xid-reboot-threshold"),
			cliContext.IsSet("xid-reboot-threshold"),
			cliContext.Int("threshold-celsius-slowdown-margin"),
			cliContext.IsSet("threshold-celsius-slowdown-margin"),
			scan.WithExperimentalHealthValidation(cliContext.Bool("experimental-health-validation")),
			scan.WithExcludedInfinibandDevices(common.ParseInfinibandExcludeDevices(cliContext.String("infiniband-exclude-devices"))),
		)
	}
}

func cmdScan(
	jsonWriter io.Writer,
	logLevel string,
	gpuCount int,
	infinibandExpectedPortStates string,
	nvlinkExpectedLinkStates string,
	nfsCheckerConfigs string,
	ibClassRootDir string,
	gpuUUIDsWithRowRemappingPendingRaw string,
	gpuUUIDsWithRowRemappingFailedRaw string,
	gpuUUIDsWithHWSlowdownRaw string,
	gpuUUIDsWithHWSlowdownThermalRaw string,
	gpuUUIDsWithHWSlowdownPowerBrakeRaw string,
	gpuUUIDsWithGPULostRaw string,
	gpuUUIDsWithGPURequiresResetRaw string,
	gpuUUIDsWithFabricStateHealthSummaryUnhealthyRaw string,
	gpuProductNameOverride string,
	containerdSocketMissing bool,
	xidRebootThreshold int,
	xidRebootThresholdIsSet bool,
	temperatureMarginThresholdCelsius int,
	temperatureMarginThresholdIsSet bool,
	opts ...scan.OpOption,
) error {
	zapLvl, err := log.ParseLogLevel(logLevel)
	if err != nil {
		return err
	}
	if jsonWriter == nil {
		log.SetLogger(log.CreateLogger(zapLvl, ""))
	}

	log.Logger.Debugw("starting scan command")
	if jsonWriter != nil {
		opts = append(opts, scan.WithJSONWriter(jsonWriter))
	}

	if gpuCount > 0 {
		componentsnvidiagpucounts.SetDefaultExpectedGPUCounts(componentsnvidiagpucounts.ExpectedGPUCounts{
			Count: gpuCount,
		})

		log.Logger.Infow("set gpu count", "gpuCount", gpuCount)
	}

	if len(infinibandExpectedPortStates) > 0 {
		var expectedPortStates componentsnvidiainfinibanditypes.ExpectedPortStates
		if err := json.Unmarshal([]byte(infinibandExpectedPortStates), &expectedPortStates); err != nil {
			return err
		}
		opts = append(opts, scan.WithInfinibandExpectedPortStates(expectedPortStates))

		log.Logger.Infow("set infiniband expected port states", "infinibandExpectedPortStates", infinibandExpectedPortStates)
	}

	if len(nvlinkExpectedLinkStates) > 0 {
		var expectedLinkStates componentsnvlink.ExpectedLinkStates
		if err := json.Unmarshal([]byte(nvlinkExpectedLinkStates), &expectedLinkStates); err != nil {
			return err
		}
		componentsnvlink.SetDefaultExpectedLinkStates(expectedLinkStates)

		log.Logger.Infow("set nvlink expected link states", "nvlinkExpectedLinkStates", nvlinkExpectedLinkStates)
	}

	if len(nfsCheckerConfigs) > 0 {
		groupConfigs := make(pkgnfschecker.Configs, 0)
		if err := json.Unmarshal([]byte(nfsCheckerConfigs), &groupConfigs); err != nil {
			return err
		}
		componentsnfs.SetDefaultConfigs(groupConfigs)

		log.Logger.Infow("set nfs checker group configs", "groupConfigs", groupConfigs)
	}

	if xidRebootThresholdIsSet {
		if xidRebootThreshold > 0 {
			componentsxid.SetDefaultRebootThreshold(xidRebootThreshold)
			log.Logger.Infow("set xid reboot threshold", "xidRebootThreshold", xidRebootThreshold)
		} else {
			log.Logger.Warnw("ignoring xid reboot threshold override, value must be positive", "xidRebootThreshold", xidRebootThreshold)
		}
	}

	if temperatureMarginThresholdIsSet {
		componentstemperature.SetDefaultMarginThreshold(componentstemperature.Thresholds{
			CelsiusSlowdownMargin: int32(temperatureMarginThresholdCelsius),
		})
		log.Logger.Infow("set temperature margin threshold", "degraded_celsius", temperatureMarginThresholdCelsius)
	}

	gpuUUIDsWithRowRemappingPending := common.ParseGPUUUIDs(gpuUUIDsWithRowRemappingPendingRaw)
	gpuUUIDsWithRowRemappingFailed := common.ParseGPUUUIDs(gpuUUIDsWithRowRemappingFailedRaw)
	gpuUUIDsWithHWSlowdown := common.ParseGPUUUIDs(gpuUUIDsWithHWSlowdownRaw)
	gpuUUIDsWithHWSlowdownThermal := common.ParseGPUUUIDs(gpuUUIDsWithHWSlowdownThermalRaw)
	gpuUUIDsWithHWSlowdownPowerBrake := common.ParseGPUUUIDs(gpuUUIDsWithHWSlowdownPowerBrakeRaw)
	gpuUUIDsWithGPULost := common.ParseGPUUUIDs(gpuUUIDsWithGPULostRaw)
	gpuUUIDsWithGPURequiresReset := common.ParseGPUUUIDs(gpuUUIDsWithGPURequiresResetRaw)
	gpuUUIDsWithFabricStateHealthSummaryUnhealthy := common.ParseGPUUUIDs(gpuUUIDsWithFabricStateHealthSummaryUnhealthyRaw)

	opts = append(opts,
		scan.WithInfinibandClassRootDir(ibClassRootDir),
		scan.WithFailureInjector(&gpudcomponents.FailureInjector{
			GPUUUIDsWithRowRemappingPending:               gpuUUIDsWithRowRemappingPending,
			GPUUUIDsWithRowRemappingFailed:                gpuUUIDsWithRowRemappingFailed,
			GPUUUIDsWithHWSlowdown:                        gpuUUIDsWithHWSlowdown,
			GPUUUIDsWithHWSlowdownThermal:                 gpuUUIDsWithHWSlowdownThermal,
			GPUUUIDsWithHWSlowdownPowerBrake:              gpuUUIDsWithHWSlowdownPowerBrake,
			GPUUUIDsWithGPULost:                           gpuUUIDsWithGPULost,
			GPUUUIDsWithGPURequiresReset:                  gpuUUIDsWithGPURequiresReset,
			GPUUUIDsWithFabricStateHealthSummaryUnhealthy: gpuUUIDsWithFabricStateHealthSummaryUnhealthy,
			GPUProductNameOverride:                        gpuProductNameOverride,
			ContainerdSocketMissing:                       containerdSocketMissing,
		}),
	)
	if zapLvl.Level() <= zap.DebugLevel { // e.g., info, warn, error
		opts = append(opts, scan.WithDebug(true))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err = scan.Scan(ctx, opts...); err != nil {
		return err
	}

	return nil
}
