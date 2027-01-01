// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package datamodels

import (
	"testing"

	"google.golang.org/protobuf/proto"
)

func TestHealthEventsWireDecode(t *testing.T) {
	// Field numbers and enum values come from health_event.proto, independently
	// of the generated marshaler.
	wire := []byte{
		0x08, 0x01, // HealthEvents.version = 1
		0x12, 0x12, // HealthEvents.events, 18-byte HealthEvent
		0x12, 0x01, 'a', // agent
		0x40, 0x18, // recommendedAction = RESTART_BM (24)
		0x52, 0x08, // entitiesImpacted, 8-byte Entity
		0x0a, 0x03, 'G', 'P', 'U', // entityType
		0x12, 0x01, 'g', // entityValue
		0x80, 0x01, 0x02, // processingStrategy = STORE_ONLY (2)
	}

	var batch HealthEvents
	if err := proto.Unmarshal(wire, &batch); err != nil {
		t.Fatalf("unmarshal health events: %v", err)
	}
	if got := batch.GetVersion(); got != 1 {
		t.Errorf("version = %d, want 1", got)
	}
	events := batch.GetEvents()
	if len(events) != 1 || events[0] == nil {
		t.Fatalf("events = %v, want one non-nil event", events)
	}
	event := events[0]
	if got := event.GetAgent(); got != "a" {
		t.Errorf("agent = %q, want a", got)
	}
	if got := event.GetRecommendedAction(); got != RecommendedAction_RESTART_BM {
		t.Errorf("recommended action = %v, want RESTART_BM", got)
	}
	if got := event.GetProcessingStrategy(); got != ProcessingStrategy_STORE_ONLY {
		t.Errorf("processing strategy = %v, want STORE_ONLY", got)
	}
	entities := event.GetEntitiesImpacted()
	if len(entities) != 1 || entities[0] == nil {
		t.Fatalf("entities = %v, want one non-nil entity", entities)
	}
	if got := entities[0].GetEntityType(); got != "GPU" {
		t.Errorf("entity type = %q, want GPU", got)
	}
	if got := entities[0].GetEntityValue(); got != "g" {
		t.Errorf("entity value = %q, want g", got)
	}

}
