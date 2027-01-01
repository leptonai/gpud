// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package xid

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/host"
	"github.com/leptonai/gpud/pkg/kmsg"
)

// The native watcher estimates boot time from whole seconds of uptime. Its
// timestamp can straddle a second boundary with the sensor's /proc/stat time.
const collectorClockTolerance = 2 * time.Second

type recoveryRecord struct {
	sequence string
	line     string
}

type collectorReplay struct {
	started time.Time
	records map[recoveryRecord][]recoveryObservation
}

type recoveryObservation struct {
	bootID string
	at     time.Time
}

// contains recognizes buffered recovery records across restarts, including a
// collector or GPUd version change. Derived descriptions are not record identity.
func (r *collectorReplay) contains(ctx context.Context, bucket eventstore.Bucket, message kmsg.Message) (bool, error) {
	if message.Timestamp.After(r.started.Add(collectorClockTolerance)) {
		return false, nil
	}
	if r.records == nil {
		events, err := bucket.Get(ctx, host.BootTime().Add(-time.Second))
		if err != nil {
			return false, err
		}
		r.records = make(map[recoveryRecord][]recoveryObservation)
		for _, ev := range events {
			sequence := ev.ExtraInfo[eventKeyKmsgSequence]
			if sequence == "" {
				continue
			}
			var detail xidErrorEventDetail
			if err := json.Unmarshal([]byte(ev.ExtraInfo[EventKeyErrorXidData]), &detail); err != nil || detail.Xid != 154 || detail.RecoveryAction == nil {
				continue
			}
			ts, err := time.Parse(time.RFC3339Nano, ev.ExtraInfo[eventKeyRecoveryTimestamp])
			if err == nil {
				key := recoveryRecord{sequence: sequence, line: detail.RecoveryAction.Raw}
				r.records[key] = append(r.records[key], recoveryObservation{bootID: ev.ExtraInfo[eventKeyKmsgBootID], at: ts})
			}
		}
	}
	key := recoveryRecord{sequence: strconv.Itoa(message.SequenceNumber), line: message.Message}
	bootID := message.BootID
	if bootID == "" {
		bootID = host.BootID()
	}
	for _, stored := range r.records[key] {
		if stored.bootID != "" && stored.bootID != bootID {
			continue
		}
		if stored.at.Sub(message.Timestamp.Time).Abs() <= collectorClockTolerance {
			return true, nil
		}
	}
	return false, nil
}
