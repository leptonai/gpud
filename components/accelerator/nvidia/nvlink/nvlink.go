// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvlink

import (
	"errors"
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
)

// NVLink reports NVLink state for a single GPU.
type NVLink struct {
	// Represents the GPU UUID.
	UUID string `json:"uuid"`

	// BusID is the GPU bus ID from the nvml API.
	//  e.g., "0000:0f:00.0"
	BusID string `json:"bus_id"`

	// States is the list of nvlink states.
	States NVLinkStates `json:"states"`

	// Supported is true if the NVLink is supported by the device.
	Supported bool `json:"supported"`
}

// NVLinkStates is the collection of per-link NVLink states for a GPU.
//
//nolint:revive // NVIDIA NVLink naming is kept for API compatibility.
type NVLinkStates []NVLinkState

// AllFeatureEnabled reports whether every discovered link is enabled.
func (s NVLinkStates) AllFeatureEnabled() bool {
	for _, state := range s {
		if !state.FeatureEnabled {
			return false
		}
	}
	return true
}

// TotalReplayErrors sums replay errors across all links.
func (s NVLinkStates) TotalReplayErrors() uint64 {
	var total uint64
	for _, state := range s {
		total += state.ReplayErrors
	}
	return total
}

// TotalRecoveryErrors sums recovery errors across all links.
func (s NVLinkStates) TotalRecoveryErrors() uint64 {
	var total uint64
	for _, state := range s {
		total += state.RecoveryErrors
	}
	return total
}

// TotalCRCErrors sums CRC errors across all links.
func (s NVLinkStates) TotalCRCErrors() uint64 {
	var total uint64
	for _, state := range s {
		total += state.CRCErrors
	}
	return total
}

// NVLinkState reports the state and error counters for a single link.
//
//nolint:revive // NVIDIA NVLink naming is kept for API compatibility.
type NVLinkState struct {
	Errors        map[string]string       `json:"errors,omitempty"`
	Remote        *RemoteEndpoint         `json:"remote,omitempty"`
	FieldCounters map[string]FieldCounter `json:"field_counters,omitempty"`
	// Link is the nvlink link number.
	Link int `json:"link"`

	// FeatureEnabled is true if the nvlink feature is enabled.
	FeatureEnabled bool `json:"feature_enabled"`
	// ReplayErrors is the number of replay errors.
	ReplayErrors uint64 `json:"replay_errors"`
	// RecoveryErrors is the number of recovery errors.
	RecoveryErrors uint64 `json:"recovery_errors"`
	// CRCErrors is the number of crc errors.
	CRCErrors uint64 `json:"crc_errors"`

	// ThroughputRawTxBytes is the NVLink TX Data throughput + protocol overhead in bytes.
	ThroughputRawTxBytes uint64 `json:"throughput_raw_tx_bytes"`
	// ThroughputRawRxBytes is the NVLink RX Data throughput + protocol overhead in bytes.
	ThroughputRawRxBytes uint64 `json:"throughput_raw_rx_bytes"`
}

// GetNVLink queries the NVLink information for a device.
func GetNVLink(uuid string, dev device.Device) (NVLink, error) {
	return getNVLinkWithPolicy(uuid, dev, false, false)
}

// getRubinNVLink enables the extended link range and strict query handling only
// for Rubin. Older families retain the 18-link range from the previous binding.
func getRubinNVLink(uuid string, dev device.Device) (NVLink, error) {
	return getNVLinkWithPolicy(uuid, dev, true, false)
}

func getNVLinkWithPolicy(uuid string, dev device.Device, rubin, collectTopology bool) (NVLink, error) {
	nvlink := NVLink{
		UUID:      uuid,
		BusID:     dev.PCIBusID(),
		Supported: true,
	}

	maxLinks := 18
	if rubin {
		maxLinks = int(nvml.NVLINK_MAX_LINKS)
	}
	for link := range maxLinks {
		// may fail at the beginning
		// ref. https://docs.nvidia.com/deploy/nvml-api/group__NvLink.html#group__NvLink_1g774a9e6cb2f4897701cbc01c5a0a1f3a
		//
		// Note: DeviceGetNvLinkState reports per-link status (FEATURE_ENABLED or FEATURE_DISABLED).
		// For traditional GPUs (H100, A100): links connect directly to other GPUs
		// For GB200 B200 GPUs: links connect to external NVSwitch chips in the rack
		// When this returns FEATURE_DISABLED for all links, nvidia-smi shows:
		//   "Unable to retrieve NVLink information as all links are inActive"
		// Production case (issue #1085): B200 GPU reported all links inactive despite
		// hardware supporting NVLink. Root cause unknown but threshold detection is needed.
		state, ret := nvml.DeviceGetNvLinkState(dev, link)
		// NVML can report an invalid index after the last available link.
		// Legacy drivers retain the previous skip-and-continue behavior.
		if (rubin || collectTopology) && ret == nvml.ERROR_INVALID_ARGUMENT && len(nvlink.States) > 0 {
			break
		}
		if nvmlerrors.IsNotSupportError(ret) {
			// NOT_SUPPORTED on the very first link means the GPU genuinely
			// does not have NVLink hardware (e.g. GeForce, Tesla T4).
			// NOT_SUPPORTED on a higher link index just means this GPU has
			// fewer links than the selected range (18 for legacy, 36 for
			// Rubin). In that case the already-
			// enumerated links are valid and the GPU supports NVLink.
			if len(nvlink.States) == 0 {
				nvlink.Supported = false
			}
			break
		}
		if nvmlerrors.IsGPULostError(ret) {
			return nvlink, nvmlerrors.ErrGPULost
		}
		if nvmlerrors.IsGPURequiresReset(ret) {
			return nvlink, nvmlerrors.ErrGPURequiresReset
		}
		if ret != nvml.SUCCESS {
			if !rubin && !collectTopology {
				continue
			}
			return nvlink, fmt.Errorf("failed to get nvlink state for link %d: %v", link, nvml.ErrorString(ret))
		}

		// Keep the state even if a subsequent counter query fails. A failed
		// counter read must not become a fabricated zero in a healthy result.
		nvlink.States = append(nvlink.States, NVLinkState{
			Link:           link,
			FeatureEnabled: state == nvml.FEATURE_ENABLED, // false when link is inactive/disabled
		})
		nvlinkState := &nvlink.States[len(nvlink.States)-1]

		nvlinkState.Errors = map[string]string{"throughput_raw_tx_bytes": "not_collected", "throughput_raw_rx_bytes": "not_collected"}
		if collectTopology {
			var endpointErr, fieldErr error
			nvlinkState.Remote, endpointErr = getRemoteEndpoint(dev, link)
			nvlinkState.FieldCounters, fieldErr = getLinkFieldCounters(dev, link)
			// NVIDIA removed nvmlDeviceGetNvLinkErrorCounter on Blackwell.
			for _, name := range []string{"replay_errors", "recovery_errors", "crc_errors"} {
				nvlinkState.Errors[name] = nvml.ErrorString(nvml.ERROR_NOT_SUPPORTED)
			}
			if err := errors.Join(endpointErr, fieldErr); err != nil {
				return nvlink, fmt.Errorf("link %d topology: %w", link, err)
			}
			continue
		}
		var counterErr error
		for _, sample := range []struct {
			name    string
			counter nvml.NvLinkErrorCounter
			value   *uint64
		}{
			{"replay_errors", nvml.NVLINK_ERROR_DL_REPLAY, &nvlinkState.ReplayErrors},
			{"recovery_errors", nvml.NVLINK_ERROR_DL_RECOVERY, &nvlinkState.RecoveryErrors},
			{"crc_errors", nvml.NVLINK_ERROR_DL_CRC_FLIT, &nvlinkState.CRCErrors},
		} {
			value, ret := nvml.DeviceGetNvLinkErrorCounter(dev, link, sample.counter)
			if ret == nvml.SUCCESS {
				*sample.value = value
				continue
			}
			nvlinkState.Errors[sample.name] = nvml.ErrorString(ret)
			err := deviceFault(ret)
			if err == nil && rubin && !nvmlerrors.IsNotSupportError(ret) {
				err = ret
			}
			if err != nil {
				counterErr = errors.Join(counterErr, fmt.Errorf("failed to get nvlink error counter %d for link %d: %w", sample.counter, link, err))
			}
		}
		if counterErr != nil {
			return nvlink, counterErr
		}
	}

	return nvlink, nil
}
