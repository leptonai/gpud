// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	"github.com/leptonai/gpud/pkg/log"
	pkgmetricsrecorder "github.com/leptonai/gpud/pkg/metrics/recorder"
)

const (
	defaultMinInsertInterval = 15 * time.Second
)

// Insert inserts the IB ports into the store.
// The timestamp is the time when the IB ports were queried,
// and all ports are inserted with the same timestamp.
// Only stores the "Infiniband" link layer ports (not "Ethernet" or "Unknown").
func (s *ibPortsStore) Insert(eventTime time.Time, ibPorts []types.IBPort) error {
	lastTimestamp := s.getLastInsertTimestamp()

	// Read configuration fields under mutex to avoid race conditions
	s.configMu.RLock()
	minInsertInterval := s.minInsertInterval
	historyTable := s.historyTable
	rootCtx := s.rootCtx
	s.configMu.RUnlock()

	if !lastTimestamp.IsZero() && eventTime.Before(lastTimestamp.Add(minInsertInterval)) {
		log.Logger.Warnw("skipping insert", "table", historyTable, "eventTime", eventTime, "lastTs", lastTimestamp, "minInsertInterval", minInsertInterval)
		return nil
	}

	// use the same timestamp for all
	start := s.getTimeNow()
	defer func() {
		pkgmetricsrecorder.RecordSQLiteInsertUpdate(s.getTimeNow().Sub(start).Seconds())
	}()

	cctx, cancel := context.WithTimeout(rootCtx, 30*time.Second)
	defer cancel()

	tx, err := s.dbRW.BeginTx(cctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Prepare statement once for all inserts
	//nolint:gosec // Table and column names are internal store identifiers, not user input.
	insertStatement := fmt.Sprintf(`INSERT INTO %s (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		historyTable,
		historyTableColumnTimestamp,
		historyTableColumnDevice,
		historyTableColumnPort,
		historyTableColumnLinkLayer,
		historyTableColumnState,
		historyTableColumnPhysicalState,
		historyTableColumnRateGBSec,
		historyTableColumnTotalLinkDowned,
		historyTableColumnEventType,
		historyTableColumnExtraInfo,
	)

	stmt, err := tx.PrepareContext(cctx, insertStatement)
	if err != nil {
		return err
	}
	defer func() {
		_ = stmt.Close()
	}()

	allDevs := make(map[string]any)
	allPorts := make(map[uint]any)
	for _, port := range ibPorts {
		if !port.IsIBPort() {
			continue
		}

		extraInfo := ""
		if port.LinkDownedUnavailable {
			extraInfo = linkDownedUnavailable
		}
		_, err = stmt.ExecContext(
			cctx,
			eventTime.Unix(), // use the same timestamp for all ports
			strings.TrimSpace(strings.ToLower(port.Device)),
			port.Port,
			strings.TrimSpace(strings.ToLower(port.LinkLayer)),
			strings.TrimSpace(strings.ToLower(port.State)),
			strings.TrimSpace(strings.ToLower(port.PhysicalState)),
			port.RateGBSec,
			port.TotalLinkDowned,
			"", // no event type when we first insert
			extraInfo,
		)
		if err != nil {
			return err
		}

		allDevs[port.Device] = nil
		allPorts[port.Port] = nil
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	s.updateLastInsertTimestamp(eventTime)
	s.updateAllDeviceValues(allDevs)
	s.updateAllPortValues(allPorts)

	log.Logger.Infow("successfully inserted ib ports", "table", historyTable, "eventTime", eventTime, "ibPorts", len(ibPorts))
	return nil
}

func (s *ibPortsStore) updateLastInsertTimestamp(ts time.Time) {
	s.lastInsertedTsMu.Lock()
	s.lastInsertedTs = ts
	s.lastInsertedTsMu.Unlock()
}

func (s *ibPortsStore) getLastInsertTimestamp() time.Time {
	s.lastInsertedTsMu.RLock()
	ts := s.lastInsertedTs
	s.lastInsertedTsMu.RUnlock()
	return ts
}

// readLastTimestamp returns the last timestamp of the table.
// If the table is empty, it returns a zero time.
func readLastTimestamp(ctx context.Context, dbRO *sql.DB, tableName string) (time.Time, error) {
	//nolint:gosec // tableName is an internal store identifier, not user input.
	query := fmt.Sprintf(`SELECT %s FROM %s ORDER BY %s DESC LIMIT 1;`, historyTableColumnTimestamp, tableName, historyTableColumnTimestamp)

	start := time.Now()
	row := dbRO.QueryRowContext(ctx, query)
	pkgmetricsrecorder.RecordSQLiteSelect(time.Since(start).Seconds())

	var unixTS int64
	err := row.Scan(&unixTS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	return time.Unix(unixTS, 0).UTC(), nil
}
