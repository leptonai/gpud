// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"errors"
	"fmt"

	"github.com/dsx-ai-factory/health-validation/collect/observation"
	kmsgsignals "github.com/dsx-ai-factory/health-validation/collect/signals/kmsg"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rawkmsg "github.com/leptonai/gpud/pkg/kmsg"
)

type recordID struct {
	bootID   string
	sequence int64
}

type kernelRecord struct {
	message        rawkmsg.Message
	body, priority bool
	err            error
}

// messagesFromObservations preserves the order of kernel records and reports failures alongside
// complete records from the same collection.
func messagesFromObservations(batch *observation.ObservationBatch) ([]rawkmsg.Message, error) {
	if batch == nil {
		return nil, fmt.Errorf("kmsg sensor returned no observation batch")
	}
	var sourceErr error
	var failures []error
	records := make([]kernelRecord, 0, len(batch.Observations)/2)
	indexes := make(map[recordID]int)
	for _, reading := range batch.Observations {
		if failure := reading.GetCollectionError(); failure != nil {
			// The sensor reports a source failure once per selected signal.
			if sourceErr == nil {
				sourceErr = fmt.Errorf("kmsg collection %s: %s", failure.Category, failure.Detail)
			}
			continue
		}
		target := reading.GetTarget().GetKernelRecord()
		id := recordID{bootID: target.GetBootId(), sequence: target.GetSequence()}
		sequence := int(id.sequence)
		if id.bootID == "" || id.sequence < 0 || int64(sequence) != id.sequence {
			failures = append(failures, fmt.Errorf("invalid kmsg record identity %v", id))
			continue
		}
		i, found := indexes[id]
		if !found {
			i = len(records)
			indexes[id] = i
			records = append(records, kernelRecord{message: rawkmsg.Message{BootID: id.bootID, SequenceNumber: sequence}})
		}
		record := &records[i]
		if record.err == nil {
			record.err = record.add(reading)
		}
	}

	messages := make([]rawkmsg.Message, 0, len(records))
	for _, record := range records {
		if record.err != nil || !record.body || !record.priority {
			err := record.err
			if err == nil {
				err = errors.New("incomplete message or priority")
			}
			failures = append(failures, fmt.Errorf("kmsg record %s/%d: %w", record.message.BootID, record.message.SequenceNumber, err))
			continue
		}
		messages = append(messages, record.message)
	}
	if sourceErr != nil {
		failures = append(failures, sourceErr)
	}
	return messages, errors.Join(failures...)
}

func (r *kernelRecord) add(reading *observation.Observation) error {
	at := reading.GetObservedAt()
	if at == nil || at.CheckValid() != nil {
		return errors.New("invalid observation timestamp")
	}
	ts := at.AsTime()
	if (r.body || r.priority) && !r.message.Timestamp.Time.Equal(ts) {
		return errors.New("inconsistent observation timestamps")
	}
	r.message.Timestamp = metav1.NewTime(ts)
	switch reading.SignalId {
	case kmsgsignals.Message.ID():
		value, ok := reading.GetValue().GetKind().(*observation.Value_StringValue)
		if !ok || r.body {
			return errors.New("invalid or duplicate message")
		}
		r.message.Message, r.body = value.StringValue, true
	case kmsgsignals.Priority.ID():
		value, ok := reading.GetValue().GetKind().(*observation.Value_IntValue)
		if !ok || r.priority || int64(int(value.IntValue)) != value.IntValue {
			return errors.New("invalid or duplicate priority")
		}
		r.message.Priority, r.priority = int(value.IntValue), true
	default:
		return fmt.Errorf("unexpected signal %q", reading.SignalId)
	}
	return nil
}
