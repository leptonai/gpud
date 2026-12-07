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
	inspectionKey     = Name + "/inspection"
)

type inspectionCheckpoint struct {
	BootID          string                   `json:"boot_id"`
	LastBootElapsed time.Duration            `json:"last_boot_elapsed"`
	DisabledFor     map[string]time.Duration `json:"disabled_for"`
}

type inspectionWindow struct {
	inspectionCheckpoint
	db    *sql.DB
	dirty bool
}

func (w *inspectionWindow) restore(ctx context.Context, db *sql.DB, bootID string) {
	w.BootID = bootID
	if db == nil || bootID == "" {
		return
	}
	w.db = db
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := metadata.ReadMetadata(ctx, db, inspectionKey)
	if err != nil {
		// A previous checkpoint may exist. Overwrite it on the next
		// observation, even if every GPU has already recovered.
		w.dirty = true
		log.Logger.Warnw("failed to read persistence mode observation window", "error", err)
		return
	}
	if raw == "" {
		return
	}
	var saved inspectionCheckpoint
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		log.Logger.Warnw("invalid persistence mode observation window", "error", err)
	} else if saved.BootID == bootID && saved.LastBootElapsed > 0 {
		w.inspectionCheckpoint = saved
	}
	w.dirty = true
}

// observe advances only UUIDs present in consecutive samples. A fresh map
// drops GPUs that recovered, disappeared, or could not be checked.
func (w *inspectionWindow) observe(ctx context.Context, bootElapsed time.Duration, disabled []string) []string {
	if len(disabled) == 0 && len(w.DisabledFor) == 0 && !w.dirty {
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
	if w.db != nil {
		err := w.save(ctx)
		w.dirty = err != nil
		if err != nil {
			log.Logger.Warnw("failed to save persistence mode observation window", "error", err)
		}
	}
	return inspect
}

func (w *inspectionWindow) save(ctx context.Context) error {
	value := ""
	if len(w.DisabledFor) > 0 {
		b, err := json.Marshal(w.inspectionCheckpoint)
		if err != nil {
			return err
		}
		value = string(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return metadata.SetMetadata(ctx, w.db, inspectionKey, value)
}
