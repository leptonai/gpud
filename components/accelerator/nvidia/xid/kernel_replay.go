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
	records map[recoveryRecord][]time.Time
}

// contains recognizes buffered recovery records already persisted by the other
// collector. Only read history once and only if an exact store lookup missed.
func (r *collectorReplay) contains(ctx context.Context, bucket eventstore.Bucket, message kmsg.Message) (bool, error) {
	if message.Timestamp.After(r.started.Add(collectorClockTolerance)) {
		return false, nil
	}
	if r.records == nil {
		events, err := bucket.Get(ctx, host.BootTime().Add(-time.Second))
		if err != nil {
			return false, err
		}
		r.records = make(map[recoveryRecord][]time.Time)
		fromSensor := message.BootID != ""
		for _, ev := range events {
			sequence := ev.ExtraInfo[eventKeyKmsgSequence]
			bootID := ev.ExtraInfo[eventKeyKmsgBootID]
			storedBySensor := bootID != ""
			if sequence == "" || storedBySensor == fromSensor {
				continue
			}
			if bootID != "" && bootID != host.BootID() {
				continue
			}
			var detail xidErrorEventDetail
			if err := json.Unmarshal([]byte(ev.ExtraInfo[EventKeyErrorXidData]), &detail); err != nil || detail.Xid != 154 || detail.RecoveryAction == nil {
				continue
			}
			ts, err := time.Parse(time.RFC3339Nano, ev.ExtraInfo[eventKeyRecoveryTimestamp])
			if err == nil {
				key := recoveryRecord{sequence: sequence, line: detail.RecoveryAction.Raw}
				r.records[key] = append(r.records[key], ts)
			}
		}
	}
	key := recoveryRecord{sequence: strconv.Itoa(message.SequenceNumber), line: message.Message}
	for _, ts := range r.records[key] {
		if ts.Sub(message.Timestamp.Time).Abs() <= collectorClockTolerance {
			return true, nil
		}
	}
	return false, nil
}
