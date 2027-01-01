// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package eventstore

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	apiv1 "github.com/leptonai/gpud/api/v1"
)

func TestEvaluateSuggestedActionsBootCycles(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	events := func(minutes ...int) Events {
		result := make(Events, len(minutes))
		for i, minute := range minutes {
			result[i].Time = base.Add(time.Duration(minute) * time.Minute)
		}
		return result
	}
	repeatedBoot := events(20, 0)
	for i := range repeatedBoot {
		repeatedBoot[i].ExtraInfo = map[string]string{BootIDKey: "same-boot"}
	}
	nextBoot := events(40)
	nextBoot[0].ExtraInfo = map[string]string{BootIDKey: "next-boot"}
	mixedDuplicate := append(events(20), repeatedBoot...)
	tests := []struct {
		name            string
		boots, failures Events
		threshold       int
		want            apiv1.RepairActionType
	}{
		{"burst after latest boot", events(20, 0), events(23, 22, 21), 2, apiv1.RepairActionTypeRebootSystem},
		{"two affected boot cycles", events(20, 0), events(23, 22, 1), 2, apiv1.RepairActionTypeHardwareInspection},
		{"three affected boot cycles", events(40, 20, 0), events(41, 21, 1), 3, apiv1.RepairActionTypeHardwareInspection},
		{"unaffected boot does not count", events(40, 20, 0), events(42, 41, 1), 3, apiv1.RepairActionTypeRebootSystem},
		{"duplicate boot records", events(20, 20, 0), events(22, 21, 21), 2, apiv1.RepairActionTypeRebootSystem},
		{"same boot ID at two timestamps counts once", repeatedBoot, events(1, 21), 2, apiv1.RepairActionTypeRebootSystem},
		{"later observation of the same boot keeps its failure", repeatedBoot, events(1), 2, apiv1.RepairActionTypeRebootSystem},
		{"legacy copy of a later observation counts once", mixedDuplicate, events(1, 21), 2, apiv1.RepairActionTypeRebootSystem},
		{"legacy copy of a later observation keeps the failure", mixedDuplicate, events(1), 2, apiv1.RepairActionTypeRebootSystem},
		{"different ID starts a new boot", append(nextBoot, repeatedBoot...), events(1, 41), 2, apiv1.RepairActionTypeHardwareInspection},
		{"legacy boot followed by a boot with an ID", append(events(-20), repeatedBoot...), events(-19, 21), 2, apiv1.RepairActionTypeHardwareInspection},
		{"latest boot clears old failures", events(40, 20, 0), events(21, 1), 2, ""},
		{"unordered events", events(20, 0, 40), events(1, 41, 21), 3, apiv1.RepairActionTypeHardwareInspection},
		{"only latest boot retained", events(20), events(23, 22, 1), 2, apiv1.RepairActionTypeRebootSystem},
		{"missing reboot history", nil, events(23, 22, 21), 2, apiv1.RepairActionTypeRebootSystem},
		{"only recent failure retained", events(20, 0), events(21), 2, apiv1.RepairActionTypeRebootSystem},
		{"failures before recorded boots do not count", events(20, 10), events(21, 2, 1), 2, apiv1.RepairActionTypeRebootSystem},
		{"failure at boot timestamp", events(20, 0), events(20, 0), 2, apiv1.RepairActionTypeHardwareInspection},
		{"threshold of one", events(0), events(1), 1, apiv1.RepairActionTypeHardwareInspection},
		{"invalid threshold defaults to two", events(20, 0), events(21, 1), 0, apiv1.RepairActionTypeHardwareInspection},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Exercise both store order (newest first) and callers with oldest-first inputs.
			for _, reverseBoots := range []bool{false, true} {
				for _, reverseFailures := range []bool{false, true} {
					boots := append(Events(nil), tt.boots...)
					failures := append(Events(nil), tt.failures...)
					if reverseBoots {
						slices.Reverse(boots)
					}
					if reverseFailures {
						slices.Reverse(failures)
					}
					beforeBoots, beforeFailures := append(Events(nil), boots...), append(Events(nil), failures...)
					got := EvaluateSuggestedActions(boots, failures, tt.threshold)
					if tt.want == "" {
						assert.Nil(t, got)
					} else {
						assert.Equal(t, &apiv1.SuggestedActions{RepairActions: []apiv1.RepairActionType{tt.want}}, got)
					}
					assert.Equal(t, beforeBoots, boots)
					assert.Equal(t, beforeFailures, failures)
				}
			}
		})
	}
}
