// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imex

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/config/common"
)

const healthySnapshot = `Nodes:
Node #0 * 192.0.2.1 * - READY - Version: 580.00 - Hostname: tray-0
Node #1 - 192.0.2.2 - READY - Version: 580.00 - Hostname: tray-1
Nodes From\To 0 1
0 C C
1 C C
Domain State: UP
`

func TestSnapshotValidation(t *testing.T) {
	s, err := ParseSnapshot(healthySnapshot)
	require.NoError(t, err)
	require.Equal(t, 0, s.NodeID)
	require.Equal(t, "connected", s.Peers[0].Status)
	for _, output := range []string{
		strings.Replace(healthySnapshot, "1 C C\n", "", 1),
		strings.Replace(healthySnapshot, "0 C C", "0 C ?", 1),
		strings.Replace(healthySnapshot, "0 C C", "0 C", 1),
		strings.Replace(healthySnapshot, "Nodes From\\To 0 1", "Nodes From\\To 0 0", 1),
		strings.Replace(healthySnapshot, "Node #1 -", "Node #1 *", 1),
		strings.Replace(healthySnapshot, "Domain State: UP", "", 1),
		healthySnapshot + healthySnapshot,
		healthySnapshot + "Domain State: DOWN",
		strings.Replace(healthySnapshot, "Domain State: UP", "Domain State: NEW", 1),
	} {
		_, err := ParseSnapshot(output)
		require.Error(t, err, output)
	}
}

func TestPeerFailuresAndMissingEvidence(t *testing.T) {
	for code, status := range statuses {
		t.Run(code, func(t *testing.T) {
			output := strings.Replace(healthySnapshot, "0 C C", "0 C "+code, 1)
			c := testComponent(output, nil)
			s := c.Check().HealthStates()[0]
			switch code {
			case "C":
				require.Equal(t, apiv1.HealthStateTypeHealthy, s.Health)
			case "A":
				require.Equal(t, apiv1.HealthStateTypeDegraded, s.Health)
				require.True(t, *s.Evaluated)
				require.Nil(t, s.SuggestedActions)
			case "I":
				require.Equal(t, apiv1.HealthStateTypeDegraded, s.Health)
				require.Equal(t, apiv1.NotEvaluatedPartial, s.NotEvaluatedReason)
				require.Nil(t, s.SuggestedActions)
			default:
				require.Equal(t, apiv1.HealthStateTypeUnhealthy, s.Health)
				require.Contains(t, s.Reason, "192.0.2.2")
				require.Contains(t, s.Reason, status)
				require.Equal(t, []apiv1.RepairActionType{apiv1.RepairActionTypeCheckSharedFabric}, s.SuggestedActions.RepairActions)
			}
			require.Contains(t, s.ExtraInfo, "imex")
		})
	}
	c := testComponent("", errors.New("command service disabled"))
	s := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeDegraded, s.Health)
	require.False(t, *s.Evaluated)
	require.Nil(t, s.SuggestedActions)
	c.run = func(_ context.Context, args []string) (string, error) {
		if args[0] == "service" {
			return "inactive\n", errors.New("exit 3")
		}
		return "", errors.New("unreachable")
	}
	s = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, s.Health)
	require.Contains(t, s.Reason, "inactive")
	require.False(t, *s.Evaluated)
}

func TestRequiredAndInventory(t *testing.T) {
	c := testComponent(healthySnapshot, nil)
	c.required = false
	require.False(t, *c.Check().HealthStates()[0].Evaluated)
	c.required = true
	c.config.ExpectedAddresses = []string{"192.0.2.1", "192.0.2.3"}
	s := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, s.Health)
	require.Contains(t, s.Reason, "192.0.2.3")
}

func testComponent(output string, err error) *component {
	return &component{ctx: context.Background(), required: true, config: common.IMEXConfig{Command: []string{"ctl"}, ServiceCommand: []string{"service"}}, run: func(_ context.Context, args []string) (string, error) {
		if args[0] == "service" {
			return "active", nil
		}
		return output, err
	}}
}

func TestUnreachableIMEXObservers(t *testing.T) {
	// NVIDIA's two-node command-service example prints DOWN when neither observer responds.
	output := strings.NewReplacer("READY", "UNAVAILABLE", "C C", "I I", "State: UP", "State: DOWN").Replace(healthySnapshot)
	state := testComponent(output, nil).Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeDegraded, state.Health)
	require.Equal(t, apiv1.NotEvaluatedPartial, state.NotEvaluatedReason)
	require.Nil(t, state.SuggestedActions)

	output = strings.NewReplacer("192.0.2.2 - UNAVAILABLE", "192.0.2.2 - READY", "1 I I", "1 D C", "State: DOWN", "State: DEGRADED").Replace(output)
	state = testComponent(output, nil).Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeUnhealthy, state.Health)
	require.Contains(t, state.Reason, "observer 1 to peer 0: disconnected")
	require.Equal(t, apiv1.NotEvaluatedPartial, state.NotEvaluatedReason)
}

func TestIPv6DomainInventory(t *testing.T) {
	output := strings.NewReplacer("192.0.2.1", "2001:db8::1", "192.0.2.2", "2001:0DB8:0:0:0:0:0:2").Replace(healthySnapshot)
	c := testComponent(output, nil)
	c.config.ExpectedAddresses = []string{"2001:0DB8:0:0:0:0:0:1", "2001:db8::2"}
	state := c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeHealthy, state.Health, state.Reason)
	require.True(t, *state.Evaluated)
	require.Nil(t, state.SuggestedActions)

	c.config.ExpectedAddresses[1] = "invalid-address"
	state = c.Check().HealthStates()[0]
	require.Equal(t, apiv1.HealthStateTypeDegraded, state.Health)
	require.Equal(t, apiv1.NotEvaluatedPartial, state.NotEvaluatedReason)
	require.Contains(t, state.Error, "invalid-address")
	require.Nil(t, state.SuggestedActions)
}
