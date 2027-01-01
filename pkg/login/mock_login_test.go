// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//nolint:revive // These mocks intentionally preserve full function signatures for patched package APIs.
package login

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/pkg/config"
	configcommon "github.com/leptonai/gpud/pkg/config/common"
	"github.com/leptonai/gpud/pkg/httputil"
	pkgmachineinfo "github.com/leptonai/gpud/pkg/machine-info"
	pkgmetadata "github.com/leptonai/gpud/pkg/metadata"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/server"
	sessionstates "github.com/leptonai/gpud/pkg/session/states"
	"github.com/leptonai/gpud/pkg/sqlite"
	"github.com/leptonai/gpud/pkg/systemd"
)

// TestLogin_EmptyToken tests that Login returns error when token is empty.
func TestLogin_EmptyToken(t *testing.T) {
	ctx := context.Background()
	cfg := LoginConfig{
		Token:    "",
		Endpoint: "https://example.com",
		DataDir:  "/tmp/test",
	}

	err := Login(ctx, cfg)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyToken)
}

// TestLogin_ResolveDataDirError tests error handling when data dir resolution fails.
func TestLogin_ResolveDataDirError(t *testing.T) {
	mockey.PatchConvey("resolve data dir error", t, func() {
		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "", errors.New("failed to resolve data dir")
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/invalid/path",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to resolve data dir")
	})
}

// TestLogin_OpenDatabaseError tests error handling when database open fails.
func TestLogin_OpenDatabaseError(t *testing.T) {
	mockey.PatchConvey("open database error", t, func() {
		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, _ ...sqlite.OpOption) (*sql.DB, error) {
			return nil, errors.New("failed to open database")
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to open state file")
	})
}

// TestLogin_CreateMetadataTableError tests error handling when metadata table creation fails.
func TestLogin_CreateMetadataTableError(t *testing.T) {
	mockey.PatchConvey("create metadata table error", t, func() {
		mockDB := &sql.DB{}

		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, _ ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(_ context.Context, _ *sql.DB) error {
			return errors.New("failed to create table")
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create metadata table")
	})
}

// TestLogin_CreateSessionStatesTableError tests error handling when session states table creation fails.
func TestLogin_CreateSessionStatesTableError(t *testing.T) {
	mockey.PatchConvey("create session states table error", t, func() {
		mockDB := &sql.DB{}

		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, _ ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(_ context.Context, _ *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(_ context.Context, _ *sql.DB) error {
			return errors.New("failed to create session states table")
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create session states table")
	})
}

// TestLogin_ReadMachineIDError tests error handling when reading machine ID fails.
func TestLogin_ReadMachineIDError(t *testing.T) {
	mockey.PatchConvey("read machine id error", t, func() {
		mockDB := &sql.DB{}

		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(_ context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(_ context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, errors.New("failed to read machine id")).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to read machine id")
	})
}

// TestLogin_MachineIDAlreadyAssigned tests that Login skips when machine ID is already assigned.
func TestLogin_MachineIDAlreadyAssigned(t *testing.T) {
	mockey.PatchConvey("machine id already assigned", t, func() {
		mockDB := &sql.DB{}

		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{MachineID: "existing-machine-id", Token: "existing-token", Endpoint: "https://example.com"}, nil).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)
	})
}

func TestLogin_MachineIDAlreadyAssignedWithSameNodeLabelsSkips(t *testing.T) {
	mockey.PatchConvey("machine id already assigned with unchanged node labels", t, func() {
		mockDB := &sql.DB{}
		nvmlCreated := false

		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, _ ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(context.Context, *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(context.Context, *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{MachineID: "existing-machine-id", Token: "existing-token", Endpoint: "https://example.com"}, nil).Build()

		mockey.Mock(pkgmetadata.ReadMetadata).To(func(_ context.Context, _ *sql.DB, key string) (string, error) {
			if key == pkgmetadata.MetadataKeyLastSentNodeLabels {
				return `{"user.node.lepton.ai/team":"ml"}`, nil
			}
			return "", nil
		}).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			nvmlCreated = true
			return nvidianvml.NewNoOp(), nil
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:      "test-token",
			Endpoint:   "https://example.com",
			DataDir:    "/tmp/test",
			NodeLabels: map[string]string{"team": "ml"},
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)
		assert.False(t, nvmlCreated)
	})
}

func TestLogin_MachineIDAlreadyAssignedWithChangedNodeLabelsRelogsIn(t *testing.T) {
	mockey.PatchConvey("machine id already assigned with changed node labels", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, _ ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(context.Context, *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(context.Context, *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{MachineID: "existing-machine-id", Token: "existing-token", Endpoint: "https://example.com"}, nil).Build()

		mockey.Mock(pkgmetadata.ReadMetadata).To(func(_ context.Context, _ *sql.DB, key string) (string, error) {
			if key == pkgmetadata.MetadataKeyLastSentNodeLabels {
				return `{"user.node.lepton.ai/team":"old"}`, nil
			}
			return "", nil
		}).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		var receivedMachineID string
		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(token, machineID, nodeGroup, gpuCount, region, instanceID string, nvmlInstance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			receivedMachineID = machineID
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		var receivedRequest apiv1.LoginRequest
		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			receivedRequest = req
			return &apiv1.LoginResponse{
				MachineID: "existing-machine-id",
				Token:     "session-token",
			}, nil
		}).Build()

		recordedNodeLabels := ""
		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(_ context.Context, _ *sql.DB, _ string, values map[string]string) error {
			recordedNodeLabels = values[pkgmetadata.MetadataKeyLastSentNodeLabels]
			return nil
		}).Build()

		mockey.Mock(config.FifoFilePath).To(func(dataDir string) string {
			return "/tmp/test/fifo"
		}).Build()

		mockey.Mock(serverRunning).To(func() bool {
			return false
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:      "test-token",
			Endpoint:   "https://example.com",
			DataDir:    "/tmp/test",
			NodeLabels: map[string]string{"team": "new"},
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)
		assert.Equal(t, "existing-machine-id", receivedMachineID)
		assert.Equal(t, map[string]string{"user.node.lepton.ai/team": "new"}, receivedRequest.NodeLabels)
		assert.Equal(t, `{"user.node.lepton.ai/team":"new"}`, recordedNodeLabels)
	})
}

// TestLogin_RefreshSessionTokenRelogsIn verifies that RefreshSessionToken forces a
// fresh login even when a machine id is already persisted and node labels are
// unchanged -- bypassing the "skip login" fast path so the session token is always
// re-fetched from the control plane. Contrast with TestLogin_MachineIDAlreadyAssigned,
// which skips login (never reaches SendRequest) under the same conditions.
func TestLogin_RefreshSessionTokenRelogsIn(t *testing.T) {
	mockey.PatchConvey("refresh session token forces relogin for already-assigned machine", t, func() {
		mockDB := &sql.DB{}
		requestSent := false
		tokenPersisted := ""

		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, _ ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(context.Context, *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(context.Context, *sql.DB) error {
			return nil
		}).Build()

		storedProof := ""
		storedToken := "existing-token"
		storedEndpoint := "https://example.com"
		var proofReadErr error
		mockey.Mock(pkgmetadata.ReadSessionCredentials).To(func(context.Context, *sql.DB) (pkgmetadata.SessionCredentials, error) {
			return pkgmetadata.SessionCredentials{MachineID: "existing-machine-id", MachineProof: storedProof, Token: storedToken, Endpoint: storedEndpoint}, proofReadErr
		}).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return nvidianvml.NewNoOp(), nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		var receivedMachineID string
		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, machineID, _, _, _, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			receivedMachineID = machineID
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(context.Context, string, apiv1.LoginRequest, string, string) (*apiv1.LoginResponse, error) {
			requestSent = true
			return &apiv1.LoginResponse{MachineID: "existing-machine-id", Token: "fresh-session-token"}, nil
		}).Build()

		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(_ context.Context, _ *sql.DB, _ string, values map[string]string) error {
			tokenPersisted = values[pkgmetadata.MetadataKeyToken]
			return nil
		}).Build()

		mockey.Mock(config.FifoFilePath).To(func(string) string {
			return "/tmp/test/fifo"
		}).Build()

		mockey.Mock(serverRunning).To(func() bool {
			return false
		}).Build()

		ctx := context.Background()
		// no NodeLabels and no differing machine id: without RefreshSessionToken this
		// would take the skip-login fast path and never re-login.
		cfg := LoginConfig{
			Token:               "test-token",
			Endpoint:            "https://example.com",
			DataDir:             "/tmp/test",
			RefreshSessionToken: true,
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)
		assert.True(t, requestSent, "refresh-session-token should force a fresh login request")
		assert.Equal(t, "existing-machine-id", receivedMachineID, "relogin must reuse the persisted machine id")
		assert.Equal(t, "fresh-session-token", tokenPersisted, "the re-fetched session token should be persisted")
		// A partial state DB can retain the machine ID while losing its proof.
		// The recovery switch alone must repair it, even without a forced refresh.
		cfg.RefreshSessionToken = false
		cfg.RecoveryTokenFile = "/projected/token"
		requestSent = false
		require.NoError(t, Login(ctx, cfg))
		assert.True(t, requestSent)
		storedProof = "existing-proof"
		requestSent = false
		require.NoError(t, Login(ctx, cfg))
		assert.False(t, requestSent)

		// A machine ID can be set locally before enrollment. A login with a
		// registration token must obtain the missing session token.
		cfg.RecoveryTokenFile = ""
		storedToken = ""
		require.NoError(t, Login(ctx, cfg))
		assert.True(t, requestSent)
		assert.Equal(t, "existing-machine-id", receivedMachineID)
		requestSent = false

		// Standalone login must also repair a missing control-plane endpoint.
		storedToken, storedEndpoint = "existing-token", ""
		require.NoError(t, Login(ctx, cfg))
		assert.True(t, requestSent, "a session cannot use a saved token without an endpoint")
		requestSent = false

		// A storage error must not trigger recovery as if the proof were missing.
		storedProof = ""
		proofReadErr = errors.New("cannot read proof from storage")
		require.ErrorIs(t, Login(ctx, cfg), proofReadErr)
		assert.False(t, requestSent)
	})
}

func TestLogin_ReloginSendsStoredMachineProof(t *testing.T) {
	mockey.PatchConvey("relogin presents the proof from the previous login", t, func() {
		mockDB := &sql.DB{}
		var sentProof string

		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "/tmp/test", nil
		}).Build()
		mockey.Mock(sqlite.Open).To(func(_ string, _ ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()
		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()
		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(context.Context, *sql.DB) error {
			return nil
		}).Build()
		mockey.Mock(sessionstates.CreateTable).To(func(context.Context, *sql.DB) error {
			return nil
		}).Build()
		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{
			MachineID: "existing-machine-id", MachineProof: "stored-proof",
		}, nil).Build()
		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return nvidianvml.NewNoOp(), nil
		}).Build()
		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()
		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, _, _, _, _, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()
		mockey.Mock(sendLoginRequest).To(func(_ context.Context, _ string, _ apiv1.LoginRequest, machineProof, _ string) (*apiv1.LoginResponse, error) {
			sentProof = machineProof
			return &apiv1.LoginResponse{MachineID: "existing-machine-id", Token: "session-token", MachineProof: "new-proof"}, nil
		}).Build()
		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(context.Context, *sql.DB, string, map[string]string) error {
			return nil
		}).Build()
		mockey.Mock(config.FifoFilePath).To(func(string) string {
			return "/tmp/test/fifo"
		}).Build()
		mockey.Mock(serverRunning).To(func() bool {
			return false
		}).Build()

		err := Login(context.Background(), LoginConfig{
			Token:               "test-token",
			Endpoint:            "https://example.com",
			DataDir:             "/tmp/test",
			RefreshSessionToken: true,
		})
		require.NoError(t, err)
		assert.Equal(t, "stored-proof", sentProof)
	})
}

func TestLogin_MachineIDAlreadyAssignedWithChangedNodeLabelsAndMismatchedOverrideFails(t *testing.T) {
	mockey.PatchConvey("machine id already assigned with changed node labels and mismatched override", t, func() {
		mockDB := &sql.DB{}
		nvmlCreated := false
		loginRequestCreated := false
		requestSent := false

		mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, _ ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(context.Context, *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(context.Context, *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{MachineID: "existing-machine-id", Token: "existing-token", Endpoint: "https://example.com"}, nil).Build()

		mockey.Mock(pkgmetadata.ReadMetadata).To(func(_ context.Context, _ *sql.DB, key string) (string, error) {
			if key == pkgmetadata.MetadataKeyLastSentNodeLabels {
				return `{"user.node.lepton.ai/team":"old"}`, nil
			}
			return "", nil
		}).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			nvmlCreated = true
			return nvidianvml.NewNoOp(), nil
		}).Build()

		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(token, machineID, nodeGroup, gpuCount, region, instanceID string, nvmlInstance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			loginRequestCreated = true
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			requestSent = true
			return &apiv1.LoginResponse{}, nil
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:      "test-token",
			Endpoint:   "https://example.com",
			DataDir:    "/tmp/test",
			MachineID:  "different-machine-id",
			NodeLabels: map[string]string{"team": "new"},
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		// reconcileMachineID now catches the mismatch before the relogin/refresh fork,
		// failing with an actionable message that points at the --machine-id-overwrite
		// escape hatch (instead of silently skipping login on the stale persisted ID).
		assert.Contains(t, err.Error(), `persisted machine ID "existing-machine-id" differs from requested machine ID "different-machine-id"`)
		assert.Contains(t, err.Error(), "--machine-id-overwrite")
		assert.False(t, nvmlCreated)
		assert.False(t, loginRequestCreated)
		assert.False(t, requestSent)
	})
}

func TestMachineIDOverwriteCommitsOnlyAfterLogin(t *testing.T) {
	mockey.PatchConvey("failed re-registration preserves the active login", t, func() {
		dir := t.TempDir()
		db, err := sqlite.Open(config.StateFilePath(dir))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		ctx := t.Context()
		original := map[string]string{
			pkgmetadata.MetadataKeyMachineID:    "old-machine",
			pkgmetadata.MetadataKeyToken:        "old-token",
			pkgmetadata.MetadataKeyMachineProof: "old-proof",
		}
		require.NoError(t, pkgmetadata.CreateTableMetadata(ctx, db))
		require.NoError(t, pkgmetadata.SetMetadataBatch(ctx, db, original))
		mockey.Mock(nvidianvml.New).Return(nvidianvml.NewNoOp(), nil).Build()
		accept := false
		issuedToken := ""
		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, id, _, _, _, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			require.Equal(t, "new-machine", id)
			return &apiv1.LoginRequest{MachineID: id, Network: &apiv1.MachineNetwork{}}, nil
		}).Build()
		mockey.Mock(sendLoginRequest).To(func(_ context.Context, _ string, req apiv1.LoginRequest, proof, _ string) (*apiv1.LoginResponse, error) {
			require.Equal(t, "new-machine", req.MachineID)
			require.Empty(t, proof)
			if accept {
				return &apiv1.LoginResponse{MachineID: "new-machine", Token: issuedToken}, nil
			}
			return nil, errors.New("registration rejected")
		}).Build()
		cfg := LoginConfig{DataDir: dir, MachineID: "new-machine", MachineIDOverwrite: true, Token: "test", StartingServer: true}
		err = Login(ctx, cfg)
		require.ErrorContains(t, err, "registration rejected")
		current, err := pkgmetadata.ReadAllMetadata(ctx, db)
		require.NoError(t, err)
		require.Equal(t, original, current)
		accept = true
		require.ErrorContains(t, Login(ctx, cfg), "empty session token")
		current, err = pkgmetadata.ReadAllMetadata(ctx, db)
		require.NoError(t, err)
		require.Equal(t, original, current)
		issuedToken = "new-token"
		require.NoError(t, Login(ctx, cfg))
		current, err = pkgmetadata.ReadAllMetadata(ctx, db)
		require.NoError(t, err)
		require.Equal(t, "new-machine", current[pkgmetadata.MetadataKeyMachineID])
		require.Equal(t, "new-token", current[pkgmetadata.MetadataKeyToken])
		require.NotContains(t, current, pkgmetadata.MetadataKeyMachineProof)

		// A partially restored database can have a proof with no owning identity.
		// A proofless registration for a new machine must not inherit it.
		require.NoError(t, pkgmetadata.SetMetadataBatch(ctx, db, map[string]string{
			pkgmetadata.MetadataKeyMachineID: "", pkgmetadata.MetadataKeyMachineProof: "orphaned-proof",
		}))
		require.NoError(t, Login(ctx, cfg))
		creds, err := pkgmetadata.ReadSessionCredentials(ctx, db)
		require.NoError(t, err)
		require.Equal(t, "new-machine", creds.MachineID)
		require.Empty(t, creds.MachineProof)
	})
}

func TestLogin_InvalidNodeLabels(t *testing.T) {
	ctx := context.Background()
	cfg := LoginConfig{
		Token:      "test-token",
		Endpoint:   "https://example.com",
		DataDir:    "/tmp/test",
		NodeLabels: map[string]string{"example.com/team": "ml"},
	}

	err := Login(ctx, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid node labels")
}

// TestLogin_CreateNVMLInstanceError tests error handling when NVML instance creation fails.
func TestLogin_CreateNVMLInstanceError(t *testing.T) {
	mockey.PatchConvey("create nvml instance error", t, func() {
		mockDB := &sql.DB{}

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return nil, errors.New("nvml not found")
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create nvml instance")
	})
}

// TestLogin_CreateLoginRequestError tests error handling when creating login request fails.
func TestLogin_CreateLoginRequestError(t *testing.T) {
	mockey.PatchConvey("create login request error", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()
		sendCalled := false
		persistCalled := false

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, _, _, _, _, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return nil, errors.New("provider nscale IMDS did not return an instance ID")
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(context.Context, string, apiv1.LoginRequest, string, string) (*apiv1.LoginResponse, error) {
			sendCalled = true
			return nil, nil
		}).Build()

		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(context.Context, *sql.DB, string, map[string]string) error {
			persistCalled = true
			return nil
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create login request")
		assert.False(t, sendCalled)
		assert.False(t, persistCalled)
	})
}

func TestLogin_WithContainerdConfig(t *testing.T) {
	mockey.PatchConvey("configured containerd request builder", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()
		builderErr := errors.New("containerd request failed")
		cfg := LoginConfig{
			Token: "test-token", MachineID: "machine-123", NodeGroup: "group-123",
			GPUCount: "4", Region: "region-1", InstanceID: "instance-123",
			DataDir: "/tmp/test", Endpoint: "https://example.com",
			Containerd: configcommon.ContainerdConfig{Endpoint: "unix:///run/custom/containerd.sock", ServiceName: "custom-containerd"},
		}
		builderCalls, defaultCalls := 0, 0

		mockey.Mock(config.ResolveDataDir).To(func(string) (string, error) { return "/tmp/test", nil }).Build()
		mockey.Mock(sqlite.Open).To(func(string, ...sqlite.OpOption) (*sql.DB, error) { return mockDB, nil }).Build()
		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error { return nil }).Build()
		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(context.Context, *sql.DB) error { return nil }).Build()
		mockey.Mock(sessionstates.CreateTable).To(func(context.Context, *sql.DB) error { return nil }).Build()
		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()
		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) { return mockNVML, nil }).Build()
		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error { return nil }).Build()
		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, _, _, _, _, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			defaultCalls++
			return nil, builderErr
		}).Build()
		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithContainerd).To(func(token, machineID, nodeGroup, gpuCount, region, instanceID string, instance nvidianvml.Instance, containerd configcommon.ContainerdConfig) (*apiv1.LoginRequest, error) {
			builderCalls++
			assert.Equal(t, cfg.Token, token)
			assert.Equal(t, cfg.MachineID, machineID)
			assert.Equal(t, cfg.NodeGroup, nodeGroup)
			assert.Equal(t, cfg.GPUCount, gpuCount)
			assert.Equal(t, cfg.Region, region)
			assert.Equal(t, cfg.InstanceID, instanceID)
			assert.Same(t, mockNVML, instance)
			assert.Equal(t, cfg.Containerd, containerd)
			return nil, builderErr
		}).Build()

		err := Login(context.Background(), cfg)
		require.ErrorIs(t, err, builderErr)
		assert.Contains(t, err.Error(), "failed to create login request")
		assert.Equal(t, 1, builderCalls)
		assert.Zero(t, defaultCalls)
	})
}

// TestLogin_SendRequestError tests error handling when sending request fails.
func TestLogin_SendRequestError(t *testing.T) {
	mockey.PatchConvey("send request error", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, _, _, _, _, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return &apiv1.LoginRequest{
				Network: &apiv1.MachineNetwork{
					PublicIP:  "1.2.3.4",
					PrivateIP: "10.0.0.1",
				},
			}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return nil, errors.New("network error")
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "network error")
	})
}

// TestLogin_SendRequestErrorWithResponse tests error handling when send request returns error with response.
func TestLogin_SendRequestErrorWithResponse(t *testing.T) {
	mockey.PatchConvey("send request error with response", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, _, _, _, _, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		response := &apiv1.LoginResponse{Code: "401", Message: "invalid token"}
		requestErr := errors.New("authentication failed")
		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return response, requestErr
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to login")
		assert.Contains(t, err.Error(), "401")
		assert.Contains(t, err.Error(), "invalid token")

		// A gateway response without recognized error fields must preserve the
		// safe transport error, including HTTP status, in the user-visible error.
		response = &apiv1.LoginResponse{}
		requestErr = errors.New("unexpected status code 502")
		err = Login(ctx, cfg)
		require.ErrorIs(t, err, requestErr)
		assert.Contains(t, err.Error(), "failed to login: unexpected status code 502")

		requestErr = ErrEmptyMachineID
		err = Login(ctx, cfg)
		require.ErrorIs(t, err, ErrEmptyMachineID)
	})
}

// TestLogin_SetMetadataEndpointError tests error handling when setting endpoint fails.
func TestLogin_SetMetadataEndpointError(t *testing.T) {
	mockey.PatchConvey("set metadata endpoint error", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, _, _, _, _, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return &apiv1.LoginResponse{
				MachineID: "machine-123",
				Token:     "session-token",
			}, nil
		}).Build()

		// The credential transaction fails.
		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(ctx context.Context, db *sql.DB, _ string, values map[string]string) error {
			return errors.New("failed to record endpoint")
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to record endpoint")
	})
}

// TestLogin_Success tests successful login flow.
func TestLogin_Success(t *testing.T) {
	mockey.PatchConvey("successful login", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()
		machineProofPersisted := false

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, _, _, _, _, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return &apiv1.LoginRequest{
				Network: &apiv1.MachineNetwork{
					PublicIP:  "1.2.3.4",
					PrivateIP: "10.0.0.1",
				},
			}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return &apiv1.LoginResponse{
				MachineID:    "machine-123",
				Token:        "session-token",
				MachineProof: "machine-proof",
			}, nil
		}).Build()

		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(ctx context.Context, db *sql.DB, _ string, values map[string]string) error {
			if value, ok := values[pkgmetadata.MetadataKeyMachineProof]; ok {
				assert.Equal(t, "machine-proof", value)
				machineProofPersisted = true
			}
			return nil
		}).Build()

		mockey.Mock(config.FifoFilePath).To(func(dataDir string) string {
			return "/tmp/test/fifo"
		}).Build()

		mockey.Mock(serverRunning).To(func() bool {
			return false
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)
		assert.True(t, machineProofPersisted)
	})
}

// TestLogin_SuccessWithPublicPrivateIPOverride tests successful login with IP overrides.
func TestLogin_SuccessWithPublicPrivateIPOverride(t *testing.T) {
	mockey.PatchConvey("successful login with IP overrides", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		receivedRequest := &apiv1.LoginRequest{}
		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, _, _, _, _, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return &apiv1.LoginRequest{
				Network: &apiv1.MachineNetwork{
					PublicIP:  "1.2.3.4",
					PrivateIP: "10.0.0.1",
				},
			}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			*receivedRequest = req
			return &apiv1.LoginResponse{
				MachineID: "machine-123",
				Token:     "session-token",
			}, nil
		}).Build()

		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(ctx context.Context, db *sql.DB, _ string, values map[string]string) error {
			return nil
		}).Build()

		mockey.Mock(config.FifoFilePath).To(func(dataDir string) string {
			return "/tmp/test/fifo"
		}).Build()

		mockey.Mock(serverRunning).To(func() bool {
			return false
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:     "test-token",
			Endpoint:  "https://example.com",
			DataDir:   "/tmp/test",
			PublicIP:  "5.6.7.8",
			PrivateIP: "192.168.1.1",
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)

		// Verify IP overrides were applied
		assert.Equal(t, "5.6.7.8", receivedRequest.Network.PublicIP)
		assert.Equal(t, "192.168.1.1", receivedRequest.Network.PrivateIP)
	})
}

// TestLogin_SuccessWithServerRunning tests successful login when server is already running.
func TestLogin_SuccessWithServerRunning(t *testing.T) {
	mockey.PatchConvey("successful login with server running", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(token, machineID, nodeGroup, gpuCount, region, instanceID string, nvmlInstance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return &apiv1.LoginResponse{
				MachineID: "machine-123",
				Token:     "session-token",
			}, nil
		}).Build()

		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(ctx context.Context, db *sql.DB, _ string, values map[string]string) error {
			return nil
		}).Build()

		fifo := filepath.Join(t.TempDir(), "token.fifo")
		mockey.Mock(config.FifoFilePath).To(func(dataDir string) string {
			return fifo
		}).Build()

		serviceActive := true
		mockey.Mock(serverRunning).To(func() bool {
			return serviceActive
		}).Build()

		writeTokenCalled := false
		mockey.Mock(server.WriteToken).To(func(token, fifoFile string) error {
			writeTokenCalled = true
			return nil
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)
		assert.True(t, writeTokenCalled, "expected WriteToken to be called")
		writeTokenCalled = false
		cfg.StartingServer = true
		require.NoError(t, Login(ctx, cfg))
		assert.False(t, writeTokenCalled, "startup reads credentials from state")

		t.Run("foreground daemon", func(t *testing.T) {
			if runtime.GOOS != "linux" {
				t.Skip("requires Linux named FIFO polling")
			}
			serviceActive = false
			cfg.StartingServer = false
			require.NoError(t, syscall.Mkfifo(fifo, 0600))
			reader, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			require.NoError(t, err)
			defer func() { _ = reader.Close() }()
			require.NoError(t, Login(ctx, cfg))
			var received [64]byte
			n, err := reader.Read(received[:])
			require.NoError(t, err)
			require.Equal(t, "session-token", string(received[:n]))
			require.NoError(t, os.Chmod(fifo, 0644))
			require.NoError(t, Login(ctx, cfg))
			_, err = reader.Read(received[:])
			require.ErrorIs(t, err, io.EOF)
		})
	})
}

// TestLogin_SuccessWithValidationResults tests successful login with validation results.
func TestLogin_SuccessWithValidationResults(t *testing.T) {
	mockey.PatchConvey("successful login with validation results", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(token, machineID, nodeGroup, gpuCount, region, instanceID string, nvmlInstance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return &apiv1.LoginResponse{
				MachineID: "machine-123",
				Token:     "session-token",
				ValidationResults: []apiv1.ValidationResult{
					{Name: "check1", Valid: true},
					{Name: "check2", Valid: false, Reason: "failed", Suggestion: "fix it"},
				},
			}, nil
		}).Build()

		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(ctx context.Context, db *sql.DB, _ string, values map[string]string) error {
			return nil
		}).Build()

		mockey.Mock(config.FifoFilePath).To(func(dataDir string) string {
			return "/tmp/test/fifo"
		}).Build()

		mockey.Mock(serverRunning).To(func() bool {
			return false
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)
	})
}

// TestServerRunning_NoSystemctl tests serverRunning when systemctl doesn't exist.
func TestServerRunning_NoSystemctl(t *testing.T) {
	mockey.PatchConvey("no systemctl", t, func() {
		mockey.Mock(systemd.SystemctlExists).To(func() bool {
			return false
		}).Build()

		result := serverRunning()
		assert.False(t, result)
	})
}

// TestServerRunning_SystemctlExistsInactive tests serverRunning when service is inactive.
func TestServerRunning_SystemctlExistsInactive(t *testing.T) {
	mockey.PatchConvey("systemctl exists but service inactive", t, func() {
		mockey.Mock(systemd.SystemctlExists).To(func() bool {
			return true
		}).Build()

		mockey.Mock(systemd.IsActive).To(func(_ string) (bool, error) {
			return false, nil
		}).Build()

		result := serverRunning()
		assert.False(t, result)
	})
}

// TestServerRunning_SystemctlExistsActive tests serverRunning when service is active.
func TestServerRunning_SystemctlExistsActive(t *testing.T) {
	mockey.PatchConvey("systemctl exists and service active", t, func() {
		mockey.Mock(systemd.SystemctlExists).To(func() bool {
			return true
		}).Build()

		mockey.Mock(systemd.IsActive).To(func(_ string) (bool, error) {
			return true, nil
		}).Build()

		result := serverRunning()
		assert.True(t, result)
	})
}

// TestServerRunning_SystemctlError tests serverRunning when systemctl check fails.
func TestServerRunning_SystemctlError(t *testing.T) {
	mockey.PatchConvey("systemctl check error", t, func() {
		mockey.Mock(systemd.SystemctlExists).To(func() bool {
			return true
		}).Build()

		mockey.Mock(systemd.IsActive).To(func(_ string) (bool, error) {
			return false, errors.New("systemctl failed")
		}).Build()

		result := serverRunning()
		assert.False(t, result)
	})
}

// TestErrEmptyToken tests that the error constant exists and has a meaningful message.
func TestErrEmptyToken(t *testing.T) {
	assert.NotNil(t, ErrEmptyToken)
	assert.Contains(t, ErrEmptyToken.Error(), "token")
}

// TestLoginConfig_ZeroValue tests the zero value of LoginConfig.
func TestLoginConfig_ZeroValue(t *testing.T) {
	var cfg LoginConfig
	assert.Empty(t, cfg.Token)
	assert.Empty(t, cfg.Endpoint)
	assert.Empty(t, cfg.MachineID)
	assert.Empty(t, cfg.NodeGroup)
	assert.Empty(t, cfg.DataDir)
	assert.Empty(t, cfg.GPUCount)
	assert.Nil(t, cfg.NodeLabels)
	assert.Empty(t, cfg.PublicIP)
	assert.Empty(t, cfg.PrivateIP)
}

// TestLogin_WithMachineIDAndNodeGroup tests login with both machine ID and node group specified.
func TestLogin_WithMachineIDAndNodeGroup(t *testing.T) {
	mockey.PatchConvey("login with machine ID and node group", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		var receivedMachineID, receivedNodeGroup string
		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(token, machineID, nodeGroup, gpuCount, region, instanceID string, nvmlInstance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			receivedMachineID = machineID
			receivedNodeGroup = nodeGroup
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return &apiv1.LoginResponse{
				MachineID: "machine-123",
				Token:     "session-token",
			}, nil
		}).Build()

		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(ctx context.Context, db *sql.DB, _ string, values map[string]string) error {
			return nil
		}).Build()

		mockey.Mock(config.FifoFilePath).To(func(dataDir string) string {
			return "/tmp/test/fifo"
		}).Build()

		mockey.Mock(serverRunning).To(func() bool {
			return false
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:     "test-token",
			Endpoint:  "https://example.com",
			DataDir:   "/tmp/test",
			MachineID: "my-machine-id",
			NodeGroup: "my-node-group",
			GPUCount:  "8",
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)

		assert.Equal(t, "my-machine-id", receivedMachineID)
		assert.Equal(t, "my-node-group", receivedNodeGroup)
	})
}

// TestLogin_NVMLShutdownError tests that NVML shutdown errors don't fail the login.
func TestLogin_NVMLShutdownError(t *testing.T) {
	mockey.PatchConvey("nvml shutdown error doesn't fail login", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		// NVML shutdown fails but shouldn't prevent successful login
		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return errors.New("shutdown failed")
		}).Build()

		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(token, machineID, nodeGroup, gpuCount, region, instanceID string, nvmlInstance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return &apiv1.LoginResponse{
				MachineID: "machine-123",
				Token:     "session-token",
			}, nil
		}).Build()

		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(ctx context.Context, db *sql.DB, _ string, values map[string]string) error {
			return nil
		}).Build()

		mockey.Mock(config.FifoFilePath).To(func(dataDir string) string {
			return "/tmp/test/fifo"
		}).Build()

		mockey.Mock(serverRunning).To(func() bool {
			return false
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)
	})
}

// TestLogin_WithGPUCount tests login with GPU count specified.
func TestLogin_WithGPUCount(t *testing.T) {
	mockey.PatchConvey("login with GPU count", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		var receivedGPUCount string
		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(token, machineID, nodeGroup, gpuCount, region, instanceID string, nvmlInstance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			receivedGPUCount = gpuCount
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return &apiv1.LoginResponse{
				MachineID: "machine-123",
				Token:     "session-token",
			}, nil
		}).Build()

		mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(ctx context.Context, db *sql.DB, _ string, values map[string]string) error {
			return nil
		}).Build()

		mockey.Mock(config.FifoFilePath).To(func(dataDir string) string {
			return "/tmp/test/fifo"
		}).Build()

		mockey.Mock(serverRunning).To(func() bool {
			return false
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
			GPUCount: "16",
		}

		err := Login(ctx, cfg)
		require.NoError(t, err)
		assert.Equal(t, "16", receivedGPUCount)
	})
}

// TestLogin_SendRequestWithDeprecatedErrorField tests error handling with deprecated Error field.
func TestLogin_SendRequestWithDeprecatedErrorField(t *testing.T) {
	mockey.PatchConvey("send request with deprecated error field", t, func() {
		mockDB := &sql.DB{}
		mockNVML := nvidianvml.NewNoOp()

		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(dbPath string, opts ...sqlite.OpOption) (*sql.DB, error) {
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()

		mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
			return mockNVML, nil
		}).Build()

		mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
			return nil
		}).Build()

		mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(token, machineID, nodeGroup, gpuCount, region, instanceID string, nvmlInstance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return &apiv1.LoginRequest{Network: &apiv1.MachineNetwork{}}, nil
		}).Build()

		mockey.Mock(sendLoginRequest).To(func(ctx context.Context, endpoint string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return &apiv1.LoginResponse{
				Status: "400",                  //nolint:staticcheck // SA1019 deprecated field under test
				Error:  "invalid request body", //nolint:staticcheck // SA1019 deprecated field under test
			}, errors.New("bad request")
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to login")
		assert.Contains(t, err.Error(), "400")
		assert.Contains(t, err.Error(), "invalid request body")
	})
}

// TestSendRequest_URLCreationError tests error handling when URL creation fails.
func TestSendRequestWrapper_URLCreationError(t *testing.T) {
	mockey.PatchConvey("URL creation error", t, func() {
		mockey.Mock(httputil.CreateURL).To(func(_, _, _ string) (string, error) {
			return "", errors.New("invalid URL format")
		}).Build()

		ctx := context.Background()
		req := apiv1.LoginRequest{}

		resp, err := SendRequest(ctx, "invalid-endpoint", req, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error creating URL")
		assert.Nil(t, resp)
	})
}

// TestSendRequest_Success tests successful URL creation and delegation to sendRequest.
func TestSendRequestWrapper_Success(t *testing.T) {
	mockey.PatchConvey("successful send request", t, func() {
		expectedURL := "https://example.com/api/v1/login"
		mockey.Mock(httputil.CreateURL).To(func(_, _, _ string) (string, error) {
			return expectedURL, nil
		}).Build()

		var receivedURL string
		mockey.Mock(sendRequest).To(func(ctx context.Context, endpointURL string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			receivedURL = endpointURL
			return &apiv1.LoginResponse{
				MachineID: "test-machine-id",
				Token:     "test-token",
			}, nil
		}).Build()

		ctx := context.Background()
		req := apiv1.LoginRequest{}

		resp, err := SendRequest(ctx, "example.com", req, "")
		require.NoError(t, err)
		assert.NotNil(t, resp)
		assert.Equal(t, "test-machine-id", resp.MachineID)
		assert.Equal(t, expectedURL, receivedURL)
	})
}

// TestSendRequest_SendRequestError tests error propagation from sendRequest.
func TestSendRequestWrapper_SendRequestError(t *testing.T) {
	mockey.PatchConvey("sendRequest returns error", t, func() {
		mockey.Mock(httputil.CreateURL).To(func(_, _, _ string) (string, error) {
			return "https://example.com/api/v1/login", nil
		}).Build()

		mockey.Mock(sendRequest).To(func(ctx context.Context, endpointURL string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
			return nil, errors.New("network timeout")
		}).Build()

		ctx := context.Background()
		req := apiv1.LoginRequest{}

		resp, err := SendRequest(ctx, "example.com", req, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "network timeout")
		assert.Nil(t, resp)
	})
}

// TestLogin_RegionOverride verifies that Login passes the override to provider detection.
func TestLogin_RegionOverride(t *testing.T) {
	type step struct {
		name           string
		regionOverride string
		detected       *apiv1.MachineLocation
		wantRegion     string
		wantNilLoc     bool
	}
	steps := []step{
		{
			name:           "overrides provider-native region",
			regionOverride: "eu-north-1",
			detected:       &apiv1.MachineLocation{Region: "d0ba550d-1be4-4c4e-8ef9-3adb23b3fe3b"},
			wantRegion:     "eu-north-1",
		},
		{
			name:           "sets location when detection returned none",
			regionOverride: "eu-north-1",
			detected:       nil,
			wantRegion:     "eu-north-1",
		},
		{
			name:           "empty override keeps detected region",
			regionOverride: "",
			detected:       &apiv1.MachineLocation{Region: "us-west-2"},
			wantRegion:     "us-west-2",
		},
		{
			name:           "empty override with no detected location stays nil",
			regionOverride: "",
			detected:       nil,
			wantNilLoc:     true,
		},
	}

	for _, tc := range steps {
		t.Run(tc.name, func(t *testing.T) {
			mockey.PatchConvey("login region override", t, func() {
				mockDB := &sql.DB{}

				mockey.Mock(config.ResolveDataDir).To(func(_ string) (string, error) {
					return "/tmp/test", nil
				}).Build()
				mockey.Mock(sqlite.Open).To(func(_ string, _ ...sqlite.OpOption) (*sql.DB, error) {
					return mockDB, nil
				}).Build()
				mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
					return nil
				}).Build()
				mockey.Mock(pkgmetadata.CreateTableMetadata).To(func(context.Context, *sql.DB) error {
					return nil
				}).Build()
				mockey.Mock(sessionstates.CreateTable).To(func(context.Context, *sql.DB) error {
					return nil
				}).Build()
				mockey.Mock(pkgmetadata.ReadSessionCredentials).Return(pkgmetadata.SessionCredentials{}, nil).Build()
				mockey.Mock(pkgmetadata.ReadMetadata).To(func(context.Context, *sql.DB, string) (string, error) {
					return "", nil
				}).Build()
				mockey.Mock(nvidianvml.New).To(func() (nvidianvml.Instance, error) {
					return nvidianvml.NewNoOp(), nil
				}).Build()
				mockey.Mock((nvidianvml.Instance).Shutdown).To(func() error {
					return nil
				}).Build()

				var receivedRegionOverride string
				mockey.Mock(pkgmachineinfo.CreateLoginRequestWithOverrides).To(func(_, _, _, _, region, _ string, _ nvidianvml.Instance) (*apiv1.LoginRequest, error) {
					receivedRegionOverride = region
					location := tc.detected
					if region != "" {
						location = &apiv1.MachineLocation{Region: region}
					}
					return &apiv1.LoginRequest{
						Network:  &apiv1.MachineNetwork{},
						Location: location,
					}, nil
				}).Build()

				var receivedRequest apiv1.LoginRequest
				mockey.Mock(sendLoginRequest).To(func(_ context.Context, _ string, req apiv1.LoginRequest, _, _ string) (*apiv1.LoginResponse, error) {
					receivedRequest = req
					return &apiv1.LoginResponse{
						MachineID: "new-machine-id",
						Token:     "session-token",
					}, nil
				}).Build()

				mockey.Mock(pkgmetadata.SetMachineMetadata).To(func(context.Context, *sql.DB, string, map[string]string) error {
					return nil
				}).Build()
				mockey.Mock(config.FifoFilePath).To(func(string) string {
					return "/tmp/test/fifo"
				}).Build()
				mockey.Mock(serverRunning).To(func() bool {
					return false
				}).Build()

				err := Login(context.Background(), LoginConfig{
					Token:    "test-token",
					Endpoint: "https://example.com",
					DataDir:  "/tmp/test",
					Region:   tc.regionOverride,
				})
				require.NoError(t, err)
				assert.Equal(t, tc.regionOverride, receivedRegionOverride)

				if tc.wantNilLoc {
					assert.Nil(t, receivedRequest.Location)
					return
				}
				require.NotNil(t, receivedRequest.Location)
				assert.Equal(t, tc.wantRegion, receivedRequest.Location.Region)
			})
		})
	}
}

// TestLogin_OpenReadOnlyStateFileError verifies that failing to open the
// read-only state file handle aborts the login.
func TestLogin_OpenReadOnlyStateFileError(t *testing.T) {
	mockey.PatchConvey("open read-only state file error", t, func() {
		mockDB := &sql.DB{}
		openCalls := 0

		mockey.Mock(config.ResolveDataDir).To(func(string) (string, error) {
			return "/tmp/test", nil
		}).Build()

		mockey.Mock(sqlite.Open).To(func(_ string, opts ...sqlite.OpOption) (*sql.DB, error) {
			openCalls++
			if openCalls == 2 {
				return nil, errors.New("failed to open read-only state file")
			}
			return mockDB, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		ctx := context.Background()
		cfg := LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to open state file")
	})
}
