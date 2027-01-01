// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package persistencemode

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/metadata"
)

const (
	inspectionDelay = time.Hour
	// Allow a missed poll or a short daemon restart. Longer gaps cannot
	// establish that persistence remained disabled throughout.
	maxObservationGap = 4 * checkInterval
	inspectionKey     = Name + "/inspection-clean-shutdown"
)

type inspectionCheckpoint struct {
	BootID          string                   `json:"boot_id"`
	LastBootElapsed time.Duration            `json:"last_boot_elapsed"`
	DisabledFor     map[string]time.Duration `json:"disabled_for"`
}

type inspectionWindow struct {
	inspectionCheckpoint
	db              *sql.DB
	restoreComplete bool
	retryUntil      time.Time
}

func newInspectionWindow(db *sql.DB, bootID string) inspectionWindow {
	return inspectionWindow{inspectionCheckpoint: inspectionCheckpoint{BootID: bootID}, db: db}
}

func (w *inspectionWindow) restore(ctx context.Context, now time.Time) error {
	if w.restoreComplete || w.db == nil || w.BootID == "" {
		return nil
	}
	// After this gap even a valid checkpoint is too old to resume. Start
	// observing devices again if storage stays unavailable.
	if !w.retryUntil.IsZero() && now.After(w.retryUntil) {
		w.restoreComplete = true
		log.Logger.Warnw("persistence mode checkpoint expired during retry")
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Consume the previous clean shutdown's snapshot before observing new
	// samples. A crash or failed shutdown write then leaves no stale window.
	raw, err := metadata.TakeMetadata(ctx, w.db, inspectionKey)
	if err != nil {
		if w.retryUntil.IsZero() {
			w.retryUntil = now.Add(maxObservationGap)
		}
		return err
	}
	w.restoreComplete = true
	if raw != "" {
		var saved inspectionCheckpoint
		if err := json.Unmarshal([]byte(raw), &saved); err != nil {
			log.Logger.Warnw("invalid persistence mode observation window", "error", err)
		} else if saved.BootID == w.BootID && saved.LastBootElapsed > 0 {
			w.inspectionCheckpoint = saved
		}
	}
	return nil
}

// observe advances only UUIDs present in consecutive samples. A fresh map
// drops GPUs that recovered, disappeared, or could not be checked.
func (w *inspectionWindow) observe(bootElapsed time.Duration, disabled []string) []string {
	if len(disabled) == 0 && len(w.DisabledFor) == 0 {
		return nil
	}
	gap := bootElapsed - w.LastBootElapsed
	next := make(map[string]time.Duration, len(disabled))
	var inspect []string
	for _, uuid := range disabled {
		var elapsed time.Duration
		if prev, ok := w.DisabledFor[uuid]; ok && gap >= 0 && gap <= maxObservationGap && prev >= 0 && prev <= inspectionDelay {
			elapsed = min(prev+gap, inspectionDelay)
		}
		next[uuid] = elapsed
		if elapsed >= inspectionDelay {
			inspect = append(inspect, uuid)
		}
	}
	w.LastBootElapsed, w.DisabledFor = bootElapsed, next
	return inspect
}

func (w *inspectionWindow) close(ctx context.Context) error {
	if !w.restoreComplete || len(w.DisabledFor) == 0 {
		return nil
	}
	b, err := json.Marshal(w.inspectionCheckpoint)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return metadata.SetMetadata(ctx, w.db, inspectionKey, string(b))
}
