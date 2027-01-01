// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package infiniband

import (
	"context"
	"time"

	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/log"
)

var _ components.HealthSettable = &component{}

func (c *component) SetHealthy() error {
	c.checkMu.Lock()
	defer c.checkMu.Unlock()

	log.Logger.Debugw("set healthy event received")

	now := c.getTimeNowFunc()

	// Clear the in-memory port warnings even if purging unrelated kernel events fails.
	c.thresholdRecoveryTimeMu.Lock()
	c.thresholdRecoveryTime = nil
	c.thresholdRecoveryTimeMu.Unlock()
	clear(c.retryWarnings)

	if c.ibPortsStore != nil {
		// past events will be discarded
		if err := c.ibPortsStore.Tombstone(now); err != nil {
			log.Logger.Warnw("error setting tombstone", "error", err)
		} else {
			log.Logger.Infow("tombstone set", "timestamp", now)
		}
	}

	if c.eventBucket != nil {
		cctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		purged, err := c.eventBucket.Purge(cctx, now.Unix())
		cancel()
		if err != nil {
			return err
		}
		log.Logger.Infow("successfully purged infiniband events", "count", purged)
	}

	return nil
}
