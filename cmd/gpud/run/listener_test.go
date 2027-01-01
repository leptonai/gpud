// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/pkg/config"
	gpudmanager "github.com/leptonai/gpud/pkg/gpud-manager"
	"github.com/leptonai/gpud/pkg/login"
	gpudserver "github.com/leptonai/gpud/pkg/server"
)

func TestCommandOccupiedListenerSkipsLogin(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("refresh=%t", refresh), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { _ = listener.Close() }()
			dataDir := t.TempDir()
			statePath := config.StateFilePath(dataDir)
			state := []byte("existing credentials must remain untouched")
			require.NoError(t, os.WriteFile(statePath, state, 0600))
			ctx := newTestCLIContext(t, cliFlagValues{
				stringFlags: map[string]string{"log-level": "error", "data-dir": dataDir, "listen-address": listener.Addr().String(), "token": "test-token"},
				boolFlags:   map[string]bool{"refresh-session-token": refresh, "require-nvidia-driver": true},
			})
			mockey.PatchConvey("busy listener prevents credential changes", t, func() {
				driverGate := mockey.Mock(ensureNVIDIADriver).Return(errors.New("unexpected NVML probe")).Build()
				loginCalls := 0
				mockey.Mock(login.Login).To(func(context.Context, login.LoginConfig) error {
					loginCalls++
					return errors.New("unexpected login")
				}).Build()
				require.ErrorContains(t, Command(ctx), "failed to acquire listener before login")
				require.Zero(t, driverGate.Times())
				require.Zero(t, loginCalls)
				actual, err := os.ReadFile(statePath)
				require.NoError(t, err)
				require.Equal(t, state, actual)
			})
		})
	}
}

func TestCommandReleasesListenerOnStartupFailure(t *testing.T) {
	for _, stage := range []string{"login", "cancellation", "initialization"} {
		t.Run(stage, func(t *testing.T) {
			// Reserve a port to learn an address, then let Command acquire it.
			probe, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			address := probe.Addr().String()
			require.NoError(t, probe.Close())
			ctx := newTestCLIContext(t, cliFlagValues{
				stringFlags: map[string]string{"log-level": "error", "data-dir": t.TempDir(), "listen-address": address, "token": "test-token"},
				boolFlags:   map[string]bool{"refresh-session-token": true},
			})
			mockey.PatchConvey("failed startup releases its socket", t, func() {
				var cancelStartup context.CancelFunc
				mockey.Mock(gpudserver.HandleSignals).To(func(_ context.Context, cancel context.CancelFunc, _ chan os.Signal, _ chan gpudserver.ServerStopper, _ func(context.Context) error) chan struct{} {
					cancelStartup = cancel
					return make(chan struct{})
				}).Build()
				failure := errors.New("startup failure")
				loginCalled := false
				mockey.Mock(login.Login).To(func(ctx context.Context, cfg login.LoginConfig) error {
					loginCalled = true
					require.True(t, cfg.RefreshSessionToken)
					require.True(t, cfg.StartingServer)
					competitor, bindErr := net.Listen("tcp", address)
					if competitor != nil {
						_ = competitor.Close()
					}
					require.ErrorIs(t, bindErr, syscall.EADDRINUSE, "listener must remain held during login")
					switch stage {
					case "login":
						return failure
					case "cancellation":
						cancelStartup()
						// Simulate a login that is still unwinding after cancellation.
						require.Never(t, func() bool {
							next, err := net.Listen("tcp", address)
							if err != nil {
								return !errors.Is(err, syscall.EADDRINUSE)
							}
							_ = next.Close()
							return true
						}, 100*time.Millisecond, 10*time.Millisecond)
						return ctx.Err()
					default:
						return nil
					}
				}).Build()
				mockey.Mock(recordLoginSuccessState).Return(nil).Build()
				mockey.Mock(gpudmanager.New).Return(nil, failure).Build()
				err := Command(ctx)
				if stage == "cancellation" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, failure)
				}
				require.True(t, loginCalled)
				replacement, err := net.Listen("tcp", address)
				require.NoError(t, err)
				require.NoError(t, replacement.Close())
			})
		})
	}
}

// Run competing starts in separate processes: Command configures process-wide
// logging, signal handling and component defaults.
func TestCommandConcurrentStarts(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := probe.Addr().String()
	require.NoError(t, probe.Close())
	marker := filepath.Join(t.TempDir(), "login-started")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	newChild := func(role string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCommandListenerChild$")
		cmd.Env = append(os.Environ(), "GPUD_LISTENER_TEST_ROLE="+role, "GPUD_LISTENER_TEST_ADDRESS="+address, "GPUD_LISTENER_TEST_MARKER="+marker)
		return cmd
	}
	owner := newChild("owner")
	stdin, err := owner.StdinPipe()
	require.NoError(t, err)
	var output bytes.Buffer
	owner.Stdout, owner.Stderr = &output, &output
	require.NoError(t, owner.Start())
	t.Cleanup(func() {
		_ = stdin.Close()
		if owner.ProcessState == nil {
			_ = owner.Process.Kill()
			_ = owner.Wait()
		}
	})
	require.Eventually(t, func() bool { _, err := os.Stat(marker); return err == nil }, 15*time.Second, 20*time.Millisecond)
	competitorOutput, err := newChild("competitor").CombinedOutput()
	require.NoError(t, err, "%s", competitorOutput)
	require.NoError(t, stdin.Close())
	require.NoError(t, owner.Wait(), "%s", output.String())
	calls, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "login\n", string(calls), "only the socket owner may reach login")
	replacement, err := net.Listen("tcp", address)
	require.NoError(t, err)
	require.NoError(t, replacement.Close())
}

func TestCommandListenerChild(t *testing.T) {
	role := os.Getenv("GPUD_LISTENER_TEST_ROLE")
	if role == "" {
		t.Skip("subprocess helper")
	}
	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{"log-level": "error", "data-dir": t.TempDir(), "listen-address": os.Getenv("GPUD_LISTENER_TEST_ADDRESS"), "token": "test-token"},
		boolFlags:   map[string]bool{"refresh-session-token": true},
	})
	mockey.PatchConvey("socket ownership gates each process", t, func() {
		failure := errors.New("stop after login")
		mockey.Mock(login.Login).To(func(context.Context, login.LoginConfig) error {
			f, err := os.OpenFile(os.Getenv("GPUD_LISTENER_TEST_MARKER"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			require.NoError(t, err)
			_, err = f.WriteString("login\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
			if role == "owner" {
				_, _ = io.Copy(io.Discard, os.Stdin)
			}
			return failure
		}).Build()
		err := Command(ctx)
		if role == "owner" {
			require.ErrorIs(t, err, failure)
		} else {
			require.ErrorContains(t, err, "failed to acquire listener before login")
		}
	})
}
