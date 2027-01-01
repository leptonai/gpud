// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvlink

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/kmsg"
	nvmlerrors "github.com/leptonai/gpud/pkg/nvidia/errors"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	"github.com/leptonai/gpud/pkg/nvidia/product"
	"github.com/leptonai/gpud/pkg/sqlite"
)

type productFabricInstance struct{ namedFabricTestInstance }

func (p *productFabricInstance) FabricStateSupported() bool {
	return product.SupportFabricStateByGPUProduct(p.name)
}
func (p *productFabricInstance) FabricManagerSupported() bool {
	return product.SupportedFMByGPUProduct(p.name)
}

func TestBlackwellCapabilitiesUseRegistrationGuard(t *testing.T) {
	for _, name := range []string{"NVIDIA GB300", "NVIDIA B300 SXM6 AC"} {
		for _, count := range []int{4, 8} {
			t.Run(fmt.Sprintf("%s/%d", name, count), func(t *testing.T) {
				dev := &fabricTestDevice{state: device.FabricState{State: nvml.GPU_FABRIC_STATE_IN_PROGRESS, Status: nvml.ERROR_UNKNOWN}}
				devs := map[string]device.Device{}
				for i := 0; i < count; i++ {
					devs[fmt.Sprint("GPU-", i)] = dev
				}
				c := MockNVLinkComponent(context.Background(), func() map[string]device.Device { return devs }, func(uuid string, _ device.Device) (NVLink, error) {
					return NVLink{UUID: uuid, Supported: true, States: []NVLinkState{{FeatureEnabled: true}}}, nil
				}).(*component)
				defer func() { require.NoError(t, c.Close()) }()
				c.nvmlInstance = &productFabricInstance{namedFabricTestInstance{fabricTestInstance: fabricTestInstance{mockNVMLInstance{devicesFunc: func() map[string]device.Device { return devs }}}, name: name}}
				now := time.Now()
				c.getTimeNowFunc = func() time.Time { return now }
				peer := p2pStatusNotSupported
				c.getPeerNVLinkP2PStatusFn = func(device.Device, device.Device) (string, error) { return peer, nil }
				c.checkNVSwitchExistsFunc = func() bool { return false }
				cr := c.Check().(*checkResult)
				require.True(t, cr.SystemExpectedNVLink)
				require.Equal(t, apiv1.HealthStateTypeDegraded, cr.health)
				require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeIgnoreNoActionRequired}, cr.suggestedActions.RepairActions)
				now = now.Add(77 * time.Second)
				peer = p2pStatusOK
				dev.state = device.FabricState{State: nvml.GPU_FABRIC_STATE_COMPLETED}
				require.Equal(t, apiv1.HealthStateTypeHealthy, c.Check().HealthStateType())
				peer = p2pStatusNotSupported
				require.Equal(t, apiv1.HealthStateTypeUnhealthy, c.Check().HealthStateType())
			})
		}
	}
}

func TestSingleVisibleBlackwellRackGPU(t *testing.T) {
	const uuid = "GPU-single-visible"
	dev := &fabricTestDevice{state: device.FabricState{State: nvml.GPU_FABRIC_STATE_COMPLETED, HealthSummary: nvml.GPU_FABRIC_HEALTH_SUMMARY_HEALTHY}}
	devices := func() map[string]device.Device { return map[string]device.Device{uuid: dev} }
	c := MockNVLinkComponent(context.Background(), devices, func(string, device.Device) (NVLink, error) {
		return NVLink{UUID: uuid, Supported: true, States: NVLinkStates{{FeatureEnabled: false}}}, nil
	}).(*component)
	defer func() { require.NoError(t, c.Close()) }()
	c.nvmlInstance = &productFabricInstance{namedFabricTestInstance{fabricTestInstance: fabricTestInstance{mockNVMLInstance{devicesFunc: devices}}, name: "NVIDIA GB300 NVL72"}}
	cr := c.Check().(*checkResult)
	require.True(t, cr.SystemExpectedNVLink)
	require.Len(t, cr.FabricStates, 1)
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, cr.health)
	require.Equal(t, apiv1.RepairActionTypeCheckSharedFabric, cr.HealthStates()[0].SuggestedActions.RepairActions[0])
	c.getNVLinkFunc = func(string, device.Device) (NVLink, error) { return NVLink{}, nvmlerrors.ErrGPULost }
	c.Check()
	for _, metric := range []*prometheus.GaugeVec{metricSupported, metricFeatureEnabled, metricReplayErrors, metricRecoveryErrors, metricCRCErrors} {
		require.False(t, metric.DeleteLabelValues(uuid), "failed observations must remove previous measurements")
	}
	c.currState = *unhealthyRebootState(time.Now(), postRxDetectFailureMessage)
	state := c.LastHealthStates()[0]
	require.Equal(t, apiv1.RepairActionTypeRebootSystem, state.SuggestedActions.RepairActions[0])
	require.Contains(t, state.Reason, postRxDetectFailureMessage)
	require.Contains(t, state.Reason, nvmlerrors.ErrGPULost.Error())
}

func TestBlackwellRegistrationCheckpointError(t *testing.T) {
	dev := &fabricTestDevice{state: device.FabricState{State: nvml.GPU_FABRIC_STATE_COMPLETED, HealthSummary: nvml.GPU_FABRIC_HEALTH_SUMMARY_HEALTHY}}
	devs := func() map[string]device.Device { return map[string]device.Device{"GPU-a": dev} }
	c := MockNVLinkComponent(context.Background(), devs, func(uuid string, _ device.Device) (NVLink, error) {
		return NVLink{UUID: uuid, Supported: true, States: NVLinkStates{{FeatureEnabled: true}}}, nil
	}).(*component)
	defer func() { require.NoError(t, c.Close()) }()
	c.nvmlInstance = &productFabricInstance{namedFabricTestInstance{fabricTestInstance: fabricTestInstance{mockNVMLInstance{devicesFunc: devs}}, name: "NVIDIA GB300 NVL72"}}
	db, _, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	require.NoError(t, c.fabricRegistration.Open(c.ctx, db, Name, "boot"))
	require.NoError(t, db.Close())
	healthState := c.Check().HealthStates()[0]
	require.Contains(t, healthState.Reason, "cannot read fabric registration deadline")
	require.Empty(t, healthState.FaultScope)
	require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeIgnoreNoActionRequired}, healthState.SuggestedActions.RepairActions)
}

func TestRackScanPreservesIndependentEvidence(t *testing.T) {
	const uuid = "GPU-observer"
	dev := &fabricTestDevice{state: device.FabricState{State: nvml.GPU_FABRIC_STATE_COMPLETED, HealthSummary: nvml.GPU_FABRIC_HEALTH_SUMMARY_HEALTHY}}
	devs := func() map[string]device.Device { return map[string]device.Device{uuid: dev} }
	for _, readErr := range []error{nil, errors.New("kernel log inaccessible")} {
		for _, linkErr := range []error{nil, nvmlerrors.ErrGPULost} {
			t.Run(fmt.Sprintf("log=%v/link=%v", readErr, linkErr), func(t *testing.T) {
				c := MockNVLinkComponent(t.Context(), devs, func(string, device.Device) (NVLink, error) {
					return NVLink{UUID: uuid, Supported: true, States: NVLinkStates{{FeatureEnabled: true}}}, linkErr
				}).(*component)
				defer func() { require.NoError(t, c.Close()) }()
				c.nvmlInstance = &productFabricInstance{namedFabricTestInstance{fabricTestInstance: fabricTestInstance{mockNVMLInstance{devicesFunc: devs}}, name: "NVIDIA GB300 NVL72"}}
				c.readAllKmsg = func(context.Context) ([]kmsg.Message, error) {
					if readErr != nil {
						return nil, readErr
					}
					return []kmsg.Message{{Message: "NVRM: knvlinkUpdatePostRxDetectLinkMask_IMPL: Failed to update Rx Detect Link mask!"}}, nil
				}
				cr := c.Check().(*checkResult)
				require.Len(t, cr.FabricStates, 1)
				state := cr.HealthStates()[0]
				require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
				if readErr != nil {
					require.ErrorIs(t, cr.err, readErr)
					require.False(t, *state.Evaluated)
				} else {
					require.Contains(t, state.Reason, postRxDetectFailureMessage)
				}
				switch {
				case linkErr != nil:
					require.ErrorIs(t, cr.err, linkErr)
					require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, state.SuggestedActions.RepairActions)
					require.Contains(t, state.ExtraInfo["gpu_uuids"], uuid)
				case readErr != nil:
					require.Nil(t, state.SuggestedActions)
				default:
					require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeCheckSharedFabric}, state.SuggestedActions.RepairActions)
				}
			})
		}
	}
}

type lostPeerDevice struct{ fabricTestDevice }

func (*lostPeerDevice) GetP2PStatus(nvml.Device, nvml.GpuP2PCapsIndex) (nvml.GpuP2PStatus, nvml.Return) {
	return 0, nvml.ERROR_GPU_IS_LOST
}

func TestLostDeviceDuringPeerProbe(t *testing.T) {
	dev := &lostPeerDevice{fabricTestDevice{state: device.FabricState{State: nvml.GPU_FABRIC_STATE_COMPLETED}}}
	devs := func() map[string]device.Device { return map[string]device.Device{"GPU-a": dev, "GPU-b": dev} }
	c := MockNVLinkComponent(t.Context(), devs, func(uuid string, _ device.Device) (NVLink, error) {
		return NVLink{UUID: uuid, Supported: true, States: NVLinkStates{{FeatureEnabled: true}}}, nil
	}).(*component)
	defer func() { require.NoError(t, c.Close()) }()
	c.nvmlInstance = &productFabricInstance{namedFabricTestInstance{fabricTestInstance: fabricTestInstance{mockNVMLInstance{devicesFunc: devs}}, name: "NVIDIA GB300 NVL72"}}
	c.getPeerNVLinkP2PStatusFn = getPeerNVLinkP2PStatus
	state := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.False(t, *state.Evaluated)
	require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeRebootSystem}, state.SuggestedActions.RepairActions)
	require.JSONEq(t, `["GPU-a","GPU-b"]`, state.ExtraInfo["gpu_uuids"])
}

func TestSingleGPUBlackwellFabricEvidence(t *testing.T) {
	dev := &fabricTestDevice{}
	devs := func() map[string]device.Device { return map[string]device.Device{"GPU-a": dev} }
	c := MockNVLinkComponent(t.Context(), devs, func(uuid string, _ device.Device) (NVLink, error) {
		return NVLink{UUID: uuid, Supported: true, States: NVLinkStates{{FeatureEnabled: false}}}, nil
	}).(*component)
	defer func() { require.NoError(t, c.Close()) }()
	c.nvmlInstance = &productFabricInstance{namedFabricTestInstance{fabricTestInstance: fabricTestInstance{mockNVMLInstance{devicesFunc: devs}}, name: "NVIDIA GB300"}}
	c.checkNVSwitchExistsFunc = func() bool { return false }
	c.getThresholdsFunc = func() ExpectedLinkStates { return ExpectedLinkStates{} }
	for _, tc := range []struct {
		registration uint8
		want         apiv1.HealthStateType
		expected     bool
	}{
		{nvml.GPU_FABRIC_STATE_COMPLETED, apiv1.HealthStateTypeUnhealthy, true},
		{nvml.GPU_FABRIC_STATE_NOT_SUPPORTED, apiv1.HealthStateTypeHealthy, false},
		{nvml.GPU_FABRIC_STATE_IN_PROGRESS, apiv1.HealthStateTypeDegraded, true},
	} {
		dev.state = device.FabricState{State: tc.registration}
		cr := c.Check().(*checkResult)
		require.Len(t, cr.FabricStates, 1)
		require.Equal(t, tc.want, cr.health)
		require.Equal(t, tc.expected, cr.SystemExpectedNVLink)
		if tc.want == apiv1.HealthStateTypeUnhealthy {
			require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeCheckSharedFabric}, cr.HealthStates()[0].SuggestedActions.RepairActions)
		}
	}
}

func TestBlackwellUnconfirmedConnectivity(t *testing.T) {
	dev := &fabricTestDevice{state: device.FabricState{State: nvml.GPU_FABRIC_STATE_COMPLETED, HealthSummary: nvml.GPU_FABRIC_HEALTH_SUMMARY_HEALTHY}}
	devs := func() map[string]device.Device { return map[string]device.Device{"GPU-a": dev, "GPU-b": dev} }
	supported, active := true, true
	c := MockNVLinkComponent(t.Context(), devs, func(uuid string, _ device.Device) (NVLink, error) {
		link := NVLink{UUID: uuid, Supported: supported}
		if supported {
			link.States = NVLinkStates{{FeatureEnabled: active}}
		}
		return link, nil
	}).(*component)
	defer func() { require.NoError(t, c.Close()) }()
	c.nvmlInstance = &productFabricInstance{namedFabricTestInstance{fabricTestInstance: fabricTestInstance{mockNVMLInstance{devicesFunc: devs}}, name: "NVIDIA GB300 NVL72"}}
	c.getThresholdsFunc = func() ExpectedLinkStates { return ExpectedLinkStates{} }
	c.getPeerNVLinkP2PStatusFn = func(device.Device, device.Device) (string, error) { return p2pStatusUnknown, nil }
	cr := c.Check().(*checkResult)
	require.Equal(t, []string{p2pStatusUnknown}, cr.PeerNVLinkObservedStatusCodes)
	require.Zero(t, cr.PeerNVLinkProbePairCount)
	require.Equal(t, apiv1.NotEvaluatedPartial, cr.NotEvaluatedReason)
	require.Equal(t, apiv1.HealthStateTypeDegraded, cr.health)
	require.Nil(t, cr.HealthStates()[0].SuggestedActions)

	supported = false
	s := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeDegraded, s.Health)
	require.False(t, *s.Evaluated)
	require.Nil(t, s.SuggestedActions)

	c.getThresholdsFunc = func() ExpectedLinkStates { return ExpectedLinkStates{AtLeastGPUsWithAllLinksFeatureEnabled: 2} }
	s = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeDegraded, s.Health)
	require.Nil(t, s.SuggestedActions)
	c.getPeerNVLinkP2PStatusFn = func(device.Device, device.Device) (string, error) { return p2pStatusNotSupported, nil }
	s = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, s.Health)
	require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeCheckSharedFabric}, s.SuggestedActions.RepairActions)

	c.getPeerNVLinkP2PStatusFn = func(device.Device, device.Device) (string, error) { return p2pStatusUnknown, nil }
	supported, active = true, false
	s = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, s.Health)
	require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeCheckSharedFabric}, s.SuggestedActions.RepairActions)
}
