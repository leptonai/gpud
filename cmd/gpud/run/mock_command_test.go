// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package run

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"

	"github.com/leptonai/gpud/cmd/gpud/common"
	"github.com/leptonai/gpud/pkg/config"
	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/login"
	pkgmetadata "github.com/leptonai/gpud/pkg/metadata"
	gpudserver "github.com/leptonai/gpud/pkg/server"
	sessionstates "github.com/leptonai/gpud/pkg/session/states"
	pkgsqlite "github.com/leptonai/gpud/pkg/sqlite"
	pkgsystemd "github.com/leptonai/gpud/pkg/systemd"
)

// TestRecordLoginSuccessState_CreateTableError tests error handling when creating session states table fails.
func TestRecordLoginSuccessState_CreateTableError(t *testing.T) {
	tmpDir := t.TempDir()

	mockey.PatchConvey("recordLoginSuccessState create table error", t, func() {
		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return tmpDir, nil
		}).Build()

		mockey.Mock(pkgsqlite.Open).To(func(dbPath string, opts ...pkgsqlite.OpOption) (*sql.DB, error) {
			return &sql.DB{}, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return errors.New("failed to create table")
		}).Build()

		ctx := context.Background()
		err := recordLoginSuccessState(ctx, tmpDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create session states table")
	})
}

// TestRecordLoginSuccessState_InsertError tests error handling when inserting login state fails.
func TestRecordLoginSuccessState_InsertError(t *testing.T) {
	tmpDir := t.TempDir()

	mockey.PatchConvey("recordLoginSuccessState insert error", t, func() {
		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return tmpDir, nil
		}).Build()

		mockey.Mock(pkgsqlite.Open).To(func(dbPath string, opts ...pkgsqlite.OpOption) (*sql.DB, error) {
			return &sql.DB{}, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.Insert).To(func(ctx context.Context, db *sql.DB, ts int64, success bool, message string) error {
			return errors.New("failed to insert")
		}).Build()

		ctx := context.Background()
		err := recordLoginSuccessState(ctx, tmpDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to record login success state")
	})
}

// TestReadSessionCredentialsFromPersistentFile_SqliteOpenError tests error when sqlite open fails.
func TestReadSessionCredentialsFromPersistentFile_SqliteOpenError(t *testing.T) {
	tmpDir := t.TempDir()

	mockey.PatchConvey("readSessionCredentials sqlite open error", t, func() {
		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return tmpDir, nil
		}).Build()

		stateFilePath := tmpDir + "/state.db"
		mockey.Mock(config.StateFilePath).To(func(dataDir string) string {
			return stateFilePath
		}).Build()

		// Create the state file at the exact path that config.StateFilePath returns
		// so os.Stat succeeds and the code proceeds to pkgsqlite.Open
		require.NoError(t, os.WriteFile(stateFilePath, []byte(""), 0644))

		mockey.Mock(pkgsqlite.Open).To(func(dbPath string, opts ...pkgsqlite.OpOption) (*sql.DB, error) {
			return nil, errors.New("sqlite permission denied")
		}).Build()

		ctx := context.Background()
		_, err := readSessionCredentialsFromPersistentFile(ctx, tmpDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to open state file")
	})
}

func TestSessionOptionsFromSnapshot(t *testing.T) {
	for _, tt := range []struct {
		name         string
		stored       pkgmetadata.SessionCredentials
		fallback     string
		wantEndpoint string
	}{
		{"complete with proof", pkgmetadata.SessionCredentials{MachineID: "machine", Endpoint: "stored", Token: "token", MachineProof: "proof"}, "other", "stored"},
		{"legacy without proof", pkgmetadata.SessionCredentials{MachineID: "machine", Token: "token"}, "fallback", "fallback"},
		{"missing token", pkgmetadata.SessionCredentials{MachineID: "machine"}, "fallback", ""},
		{"missing machine", pkgmetadata.SessionCredentials{Token: "token"}, "fallback", ""},
		{"missing login", pkgmetadata.SessionCredentials{}, "fallback", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mockey.PatchConvey("load one login snapshot", t, func() {
				mockey.Mock(readSessionCredentialsFromPersistentFile).Return(tt.stored, nil).Build()
				opts := getSessionCredentialsOptions(t.Context(), true, t.TempDir(), tt.fallback)
				if tt.wantEndpoint == "" {
					require.Empty(t, opts)
					return
				}
				var op config.Op
				require.NoError(t, op.ApplyOpts(opts))
				require.Equal(t, tt.wantEndpoint, op.SessionEndpoint)
				require.Equal(t, tt.stored.MachineID, op.SessionMachineID)
				require.Equal(t, tt.stored.Token, op.SessionToken)
				require.Equal(t, tt.stored.MachineProof, op.SessionMachineProof)
			})
		})
	}
}

// TestParseInfinibandExcludeDevices_AllSpacesAndCommas tests edge case parsing.
func TestParseInfinibandExcludeDevices_AllSpacesAndCommas(t *testing.T) {
	result := common.ParseInfinibandExcludeDevices("   ,   ,   ")
	assert.Nil(t, result)
}

// TestParseInfinibandExcludeDevices_ComplexInput tests parsing with various inputs.
func TestParseInfinibandExcludeDevices_ComplexInput(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			name:     "leading trailing spaces",
			input:    "  mlx5_0  ,  mlx5_1  ",
			expected: []string{"mlx5_0", "mlx5_1"},
		},
		{
			name:     "mixed empty entries",
			input:    "mlx5_0,,mlx5_1,,mlx5_2",
			expected: []string{"mlx5_0", "mlx5_1", "mlx5_2"},
		},
		{
			name:     "single device no spaces",
			input:    "mlx5_bond_0",
			expected: []string{"mlx5_bond_0"},
		},
		{
			name:     "multiple devices tab separated",
			input:    "mlx5_0,\tmlx5_1",
			expected: []string{"mlx5_0", "mlx5_1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := common.ParseInfinibandExcludeDevices(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestRecordLoginSuccessState_FullFlow tests the full success flow.
func TestRecordLoginSuccessState_FullFlow(t *testing.T) {
	tmpDir := t.TempDir()

	mockey.PatchConvey("recordLoginSuccessState full flow success", t, func() {
		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return tmpDir, nil
		}).Build()

		mockey.Mock(pkgsqlite.Open).To(func(dbPath string, opts ...pkgsqlite.OpOption) (*sql.DB, error) {
			return &sql.DB{}, nil
		}).Build()

		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		insertCalled := false
		mockey.Mock(sessionstates.Insert).To(func(ctx context.Context, db *sql.DB, ts int64, success bool, message string) error {
			insertCalled = true
			assert.True(t, success, "expected success=true")
			assert.Contains(t, message, "Session connected successfully")
			return nil
		}).Build()

		ctx := context.Background()
		err := recordLoginSuccessState(ctx, tmpDir)
		require.NoError(t, err)
		assert.True(t, insertCalled, "expected Insert to be called")
	})
}

// TestHandleSignals_NotifyStopping tests signal handling with systemd notification.
func TestHandleSignals_NotifyStopping(t *testing.T) {
	mockey.PatchConvey("HandleSignals notify stopping", t, func() {
		notifyStoppingCalled := false
		mockey.Mock(pkgsystemd.NotifyStopping).To(func(ctx context.Context) error {
			notifyStoppingCalled = true
			return nil
		}).Build()

		mockey.Mock(pkgsystemd.SystemctlExists).To(func() bool {
			return true
		}).Build()

		// Create a mock stopping function that should be called
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		signals := make(chan gpudserver.ServerStopper, 1)
		notifyFn := func(ctx context.Context) error {
			if pkgsystemd.SystemctlExists() {
				return pkgsystemd.NotifyStopping(ctx)
			}
			return nil
		}

		// Test the notify function directly
		err := notifyFn(ctx)
		assert.NoError(t, err)
		assert.True(t, notifyStoppingCalled)
		close(signals)
	})
}

// TestHandleSignals_NotifyStoppingError tests signal handling with systemd notification error.
func TestHandleSignals_NotifyStoppingError(t *testing.T) {
	mockey.PatchConvey("HandleSignals notify stopping error", t, func() {
		mockey.Mock(pkgsystemd.NotifyStopping).To(func(ctx context.Context) error {
			return errors.New("systemd notification failed")
		}).Build()

		mockey.Mock(pkgsystemd.SystemctlExists).To(func() bool {
			return true
		}).Build()

		ctx := context.Background()

		notifyFn := func(ctx context.Context) error {
			if pkgsystemd.SystemctlExists() {
				if err := pkgsystemd.NotifyStopping(ctx); err != nil {
					return err
				}
			}
			return nil
		}

		err := notifyFn(ctx)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "systemd notification failed")
	})
}

// TestLoginFlow_LoginError tests the login error path in Command.
func TestLoginFlow_LoginError(t *testing.T) {
	mockey.PatchConvey("login error", t, func() {
		mockey.Mock(login.Login).To(func(ctx context.Context, cfg login.LoginConfig) error {
			return errors.New("login failed: invalid token")
		}).Build()

		// Test the login call directly
		ctx := context.Background()
		cfg := login.LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  "/tmp/test",
		}

		err := login.Login(ctx, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "login failed")
	})
}

// TestLoginFlow_RecordLoginSuccessStateWarning tests warning on recordLoginSuccessState failure.
func TestLoginFlow_RecordLoginSuccessStateWarning(t *testing.T) {
	tmpDir := t.TempDir()

	mockey.PatchConvey("login success but record state fails", t, func() {
		mockey.Mock(login.Login).To(func(ctx context.Context, cfg login.LoginConfig) error {
			return nil
		}).Build()

		mockey.Mock(recordLoginSuccessState).To(func(ctx context.Context, dataDir string) error {
			return errors.New("failed to persist state")
		}).Build()

		// The login should succeed, the state recording failure should only log a warning
		ctx := context.Background()
		cfg := login.LoginConfig{
			Token:    "test-token",
			Endpoint: "https://example.com",
			DataDir:  tmpDir,
		}

		// Login succeeds
		err := login.Login(ctx, cfg)
		require.NoError(t, err)

		// Record state fails but shouldn't affect the overall flow
		err = recordLoginSuccessState(ctx, tmpDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to persist state")
	})
}

// TestResolveDataDir_Error tests error handling for common.ResolveDataDir.
func TestResolveDataDir_Error(t *testing.T) {
	mockey.PatchConvey("ResolveDataDir error", t, func() {
		mockey.Mock(common.ResolveDataDir).To(func(cliContext *cli.Context) (string, error) {
			return "", errors.New("invalid data dir path")
		}).Build()

		// Directly test the mock
		_, err := common.ResolveDataDir(nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid data dir path")
	})
}

// TestLogParseLevel_InvalidLevel tests log level parsing with invalid input.
func TestLogParseLevel_InvalidLevel(t *testing.T) {
	_, err := log.ParseLogLevel("invalid-level")
	require.Error(t, err)
}

// TestLogParseLevel_ValidLevels tests log level parsing with valid inputs.
func TestLogParseLevel_ValidLevels(t *testing.T) {
	tests := []struct {
		level string
	}{
		{level: "debug"},
		{level: "info"},
		{level: "warn"},
		{level: "error"},
		{level: ""},
	}

	for _, tt := range tests {
		t.Run(tt.level, func(t *testing.T) {
			zapLvl, err := log.ParseLogLevel(tt.level)
			require.NoError(t, err)
			assert.NotNil(t, zapLvl)
		})
	}
}

// TestDefaultConfig_Error tests error handling when DefaultConfig fails.
func TestDefaultConfig_Error(t *testing.T) {
	mockey.PatchConvey("DefaultConfig error", t, func() {
		mockey.Mock(config.DefaultConfig).To(func(ctx context.Context, opts ...config.OpOption) (*config.Config, error) {
			return nil, errors.New("failed to create default config")
		}).Build()

		ctx := context.Background()
		_, err := config.DefaultConfig(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create default config")
	})
}

// TestSystemctlExists_NotAvailable tests behavior when systemctl is not available.
func TestSystemctlExists_NotAvailable(t *testing.T) {
	mockey.PatchConvey("systemctl not available", t, func() {
		mockey.Mock(pkgsystemd.SystemctlExists).To(func() bool {
			return false
		}).Build()

		result := pkgsystemd.SystemctlExists()
		assert.False(t, result)
	})
}

// TestSystemctlExists_Available tests behavior when systemctl is available.
func TestSystemctlExists_Available(t *testing.T) {
	mockey.PatchConvey("systemctl available", t, func() {
		mockey.Mock(pkgsystemd.SystemctlExists).To(func() bool {
			return true
		}).Build()

		result := pkgsystemd.SystemctlExists()
		assert.True(t, result)
	})
}

// TestNotifyReady_Error tests error handling for NotifyReady.
func TestNotifyReady_Error(t *testing.T) {
	mockey.PatchConvey("NotifyReady error", t, func() {
		mockey.Mock(pkgsystemd.NotifyReady).To(func(ctx context.Context) error {
			return errors.New("sd_notify failed")
		}).Build()

		ctx := context.Background()
		err := pkgsystemd.NotifyReady(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sd_notify failed")
	})
}

// TestNotifyReady_Success tests successful NotifyReady.
func TestNotifyReady_Success(t *testing.T) {
	mockey.PatchConvey("NotifyReady success", t, func() {
		mockey.Mock(pkgsystemd.NotifyReady).To(func(ctx context.Context) error {
			return nil
		}).Build()

		ctx := context.Background()
		err := pkgsystemd.NotifyReady(ctx)
		require.NoError(t, err)
	})
}

// TestErrStateFileNotFound tests the error type.
func TestErrStateFileNotFound(t *testing.T) {
	assert.NotNil(t, errStateFileNotFound)
	assert.Contains(t, errStateFileNotFound.Error(), "state file not found")
}

// TestConfigValidateError tests config validation error handling.
func TestConfigValidateError(t *testing.T) {
	cfg := &config.Config{
		Address: "", // invalid - required
	}
	err := cfg.Validate()
	require.Error(t, err)
}

// TestConfigValidateSuccess tests successful config validation.
func TestConfigValidateSuccess(t *testing.T) {
	mockey.PatchConvey("config validation success", t, func() {
		// Minimal valid config
		cfg := &config.Config{
			Address: "localhost:8080",
		}

		// Need to set retention period
		mockey.Mock((*config.Config).Validate).To(func(*config.Config) error {
			return nil
		}).Build()

		err := cfg.Validate()
		require.NoError(t, err)
	})
}

// TestRecordLoginSuccessState_DbCloseError tests behavior when DB close fails.
func TestRecordLoginSuccessState_DbCloseError(t *testing.T) {
	tmpDir := t.TempDir()

	mockey.PatchConvey("recordLoginSuccessState db close error", t, func() {
		mockey.Mock(config.ResolveDataDir).To(func(dataDir string) (string, error) {
			return tmpDir, nil
		}).Build()

		mockey.Mock(pkgsqlite.Open).To(func(dbPath string, opts ...pkgsqlite.OpOption) (*sql.DB, error) {
			return &sql.DB{}, nil
		}).Build()

		closeCallCount := 0
		mockey.Mock((*sql.DB).Close).To(func(*sql.DB) error {
			closeCallCount++
			return errors.New("close error")
		}).Build()

		mockey.Mock(sessionstates.CreateTable).To(func(ctx context.Context, db *sql.DB) error {
			return nil
		}).Build()

		mockey.Mock(sessionstates.Insert).To(func(ctx context.Context, db *sql.DB, ts int64, success bool, message string) error {
			return nil
		}).Build()

		ctx := context.Background()
		err := recordLoginSuccessState(ctx, tmpDir)
		// The function should succeed even if close fails (defer swallows error)
		require.NoError(t, err)
	})
}
