// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package disk

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/disk"
	"github.com/leptonai/gpud/pkg/eventstore"
	pkghost "github.com/leptonai/gpud/pkg/host"
	pkgnfschecker "github.com/leptonai/gpud/pkg/nfs-checker"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestCheckNVMeTimeoutBootCycles(t *testing.T) {
	name, message := Match("nvme nvme0: I/O tag 3 (7) opcode 0x2 (I/O Cmd) QID 256 timeout, reset controller")
	require.Equal(t, eventNVMeTimeout, name)
	tests := []struct {
		name                  string
		bootAges, failureAges []time.Duration
		want                  apiv1.RepairActionType
	}{
		{"timeout burst after one boot", []time.Duration{2 * time.Hour, 4 * time.Hour}, []time.Duration{time.Minute, 2 * time.Minute, 3 * time.Minute}, apiv1.RepairActionTypeRebootSystem},
		{"timeouts recur across boots", []time.Duration{2 * time.Hour, 4 * time.Hour}, []time.Duration{time.Minute, 3 * time.Hour}, apiv1.RepairActionTypeHardwareInspection},
		{"reboot without a new timeout", []time.Duration{time.Minute, 2 * time.Hour, 4 * time.Hour}, []time.Duration{time.Hour, 3 * time.Hour}, ""},
		{"missing reboot history", nil, []time.Duration{time.Minute, 2 * time.Minute}, apiv1.RepairActionTypeRebootSystem},
		{"earlier boot outside lookback", []time.Duration{2 * time.Hour, 26 * time.Hour}, []time.Duration{time.Minute, 23 * time.Hour}, apiv1.RepairActionTypeRebootSystem},
		{"all timeouts outside lookback", nil, []time.Duration{25 * time.Hour}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
			dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
			t.Cleanup(cleanup)
			store, err := eventstore.New(dbRW, dbRO, 0)
			require.NoError(t, err)
			bucket, err := store.Bucket(Name)
			require.NoError(t, err)
			t.Cleanup(bucket.Close)
			for _, age := range tt.failureAges {
				require.NoError(t, bucket.Insert(t.Context(), eventstore.Event{
					Component: Name, Time: now.Add(-age), Name: name,
					Type: string(apiv1.EventTypeWarning), Message: message,
				}))
			}
			boots, err := store.Bucket(pkghost.EventBucketName)
			require.NoError(t, err)
			t.Cleanup(boots.Close)
			for _, age := range tt.bootAges {
				require.NoError(t, boots.Insert(t.Context(), eventstore.Event{
					Time: now.Add(-age),
					Name: pkghost.EventNameReboot,
					Type: string(apiv1.EventTypeWarning),
				}))
			}
			c := &component{
				ctx:                   t.Context(),
				eventBucket:           bucket,
				rebootEventStore:      pkghost.NewRebootEventStore(store),
				lookbackPeriod:        24 * time.Hour,
				getTimeNowFunc:        func() time.Time { return now },
				getGroupConfigsFunc:   func() pkgnfschecker.Configs { return pkgnfschecker.Configs{} },
				getExt4PartitionsFunc: func(context.Context) (disk.Partitions, error) { return disk.Partitions{}, nil },
				getNFSPartitionsFunc:  func(context.Context) (disk.Partitions, error) { return disk.Partitions{}, nil },
			}
			result := mustCheckResult(t, c.Check())
			require.NoError(t, result.err)
			if tt.want == "" {
				assert.Equal(t, apiv1.HealthStateTypeHealthy, result.health)
				assert.Nil(t, result.suggestedActions)
			} else {
				assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.health)
				assert.Equal(t, messageNVMeTimeout, result.reason)
				assert.Equal(t, &apiv1.SuggestedActions{RepairActions: []apiv1.RepairActionType{tt.want}}, result.suggestedActions)
			}
		})
	}
}
