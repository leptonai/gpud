// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/leptonai/gpud/pkg/config"
	"github.com/leptonai/gpud/pkg/log"
	pkgmetadata "github.com/leptonai/gpud/pkg/metadata"
	sessionstates "github.com/leptonai/gpud/pkg/session/states"
	pkgsqlite "github.com/leptonai/gpud/pkg/sqlite"
)

func recordLoginSuccessState(ctx context.Context, dataDir string) error {
	resolvedDataDir, err := config.ResolveDataDir(dataDir)
	if err != nil {
		return fmt.Errorf("failed to resolve data dir for state: %w", err)
	}

	stateFile := config.StateFilePath(resolvedDataDir)

	dbRW, err := pkgsqlite.Open(stateFile)
	if err != nil {
		return fmt.Errorf("failed to open state file: %w", err)
	}
	defer func() {
		_ = dbRW.Close()
	}()

	if err := sessionstates.CreateTable(ctx, dbRW); err != nil {
		return fmt.Errorf("failed to create session states table: %w", err)
	}

	if err := sessionstates.Insert(ctx, dbRW, time.Now().Unix(), true, "Session connected successfully"); err != nil {
		return fmt.Errorf("failed to record login success state: %w", err)
	}

	return nil
}

// errStateFileNotFound is returned when the persistent state file doesn't exist.
// This is expected on fresh installs where login hasn't been performed yet.
var errStateFileNotFound = fmt.Errorf("state file not found")

// Login persists credentials in the data directory even when the runtime DB is in memory.
func readSessionCredentialsFromPersistentFile(ctx context.Context, dataDir string) (pkgmetadata.SessionCredentials, error) {
	resolved, err := config.ResolveDataDir(dataDir)
	if err != nil {
		return pkgmetadata.SessionCredentials{}, fmt.Errorf("failed to resolve data dir: %w", err)
	}
	path := config.StateFilePath(resolved)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return pkgmetadata.SessionCredentials{}, errStateFileNotFound
	}
	db, err := pkgsqlite.Open(path, pkgsqlite.WithReadOnly(true))
	if err != nil {
		return pkgmetadata.SessionCredentials{}, fmt.Errorf("failed to open state file: %w", err)
	}
	defer func() { _ = db.Close() }()
	return pkgmetadata.ReadSessionCredentials(ctx, db)
}

func getSessionCredentialsOptions(ctx context.Context, dbInMemory bool, dataDir string, controlPlaneEndpoint string) []config.OpOption {
	// When --db-in-memory is enabled, read session credentials from the persistent state file
	// and pass them to the config so the server can seed them into the in-memory database.
	// This works because login.Login() ALWAYS writes to persistent file (via dataDir),
	// and only the server respects --db-in-memory for its runtime database.
	//
	// IMPORTANT: The endpoint MUST also be seeded because the server reads the endpoint
	// from the metadata DB (not from config) for session keepalive.
	if !dbInMemory {
		return nil
	}

	readCtx, readCancel := context.WithTimeout(ctx, 10*time.Second)
	defer readCancel()

	creds, readErr := readSessionCredentialsFromPersistentFile(readCtx, dataDir)

	if readErr != nil {
		if errors.Is(readErr, errStateFileNotFound) {
			// This is expected on fresh installs where login hasn't been performed yet.
			// Session keepalive will not work until login is completed.
			log.Logger.Infow(
				"persistent state file not found for db-in-memory mode (fresh install)",
				"dataDir", dataDir,
			)
		} else {
			// Other errors (corrupted file, permission issues, etc.) are more concerning.
			log.Logger.Warnw(
				"failed to read session credentials from persistent file for db-in-memory mode",
				"error", readErr,
			)
		}
		// Continue without session credentials - server will need to handle authentication
		return nil
	}

	// The persistent state file is the source-of-truth for session credentials.
	// However, if the endpoint isn't present there (e.g., old/partial state),
	// fall back to the CLI flag (systemd env file).
	if creds.Endpoint == "" && controlPlaneEndpoint != "" {
		creds.Endpoint = controlPlaneEndpoint
	}

	if creds.Complete() {
		log.Logger.Infow(
			"read session credentials from persistent file for db-in-memory mode",
			"machineID", creds.MachineID,
			"endpoint", creds.Endpoint,
		)
		options := []config.OpOption{
			config.WithSessionToken(creds.Token),
			config.WithSessionMachineID(creds.MachineID),
			config.WithSessionEndpoint(creds.Endpoint),
		}
		if creds.MachineProof != "" {
			options = append(options, config.WithSessionMachineProof(creds.MachineProof))
		}
		return options
	}

	// Credentials were read but are incomplete - this may indicate a partial state
	log.Logger.Warnw(
		"db-in-memory mode enabled but session credentials are incomplete",
		"hasToken", creds.Token != "",
		"hasMachineID", creds.MachineID != "",
		"hasEndpoint", creds.Endpoint != "",
	)
	return nil
}
