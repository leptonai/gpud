// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tailscale

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"

	"github.com/leptonai/gpud/components"
	pkgfile "github.com/leptonai/gpud/pkg/file"
	"github.com/leptonai/gpud/pkg/process"
	"github.com/leptonai/gpud/pkg/systemd"
)

func TestParseTailscaleVersion(t *testing.T) {
	output := `1.80.0

	tailscale commit: abc
	other commit: def`
	version, err := parseTailscaleVersion(output)
	assert.NoError(t, err)
	assert.Equal(t, "1.80.0", version)
}

func TestParseTailscaleVersionInvalid(t *testing.T) {
	_, err := parseTailscaleVersion("no version here")
	assert.Error(t, err)
}

func TestCheckTailscaleStatus(t *testing.T) {
	tests := []struct {
		name        string
		commandBody string
		wantState   string
		wantErrors  []string
	}{
		{
			name:        "running",
			commandBody: `printf '%s\n' '{"BackendState":"Running"}'`,
			wantState:   "Running",
		},
		{
			name:        "invalid JSON",
			commandBody: `printf '%s\n' 'not JSON'`,
			wantErrors:  []string{"failed to parse tailscale status JSON"},
		},
		{
			name:        "command failure",
			commandBody: "printf '%s\\n' 'status unavailable'\nexit 1",
			wantErrors:  []string{"tailscale status --json failed", "status unavailable"},
		},
		{
			name:       "executable missing",
			wantErrors: []string{`executable "tailscale" not found in PATH`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			if tt.commandBody != "" {
				script := "#!/bin/sh\n" +
					"if [ \"$#\" -ne 2 ] || [ \"$1\" != status ] || [ \"$2\" != --json ]; then\n" +
					"  printf '%s\\n' 'unexpected arguments' >&2\n  exit 2\nfi\n" + tt.commandBody + "\n"
				if err := os.WriteFile(filepath.Join(dir, "tailscale"), []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			}

			state, err := checkTailscaleStatus()
			assert.Equal(t, tt.wantState, state)
			if len(tt.wantErrors) == 0 {
				assert.NoError(t, err)
			} else if assert.Error(t, err) {
				for _, want := range tt.wantErrors {
					assert.Contains(t, err.Error(), want)
				}
			}
		})
	}
}

func TestCheckTailscaleStatus_ProcessCreationError(t *testing.T) {
	mockey.PatchConvey("process creation failure", t, func() {
		creationErr := errors.New("process creation failed")
		mockey.Mock(pkgfile.LocateExecutable).Return("/usr/bin/tailscale", nil).Build()
		mockey.Mock(process.New).Return(nil, creationErr).Build()

		state, err := checkTailscaleStatus()
		assert.Empty(t, state)
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "failed to create tailscale status process")
			assert.ErrorIs(t, err, creationErr)
		}
	})
}

func TestCheckTailscaleInstalled_Found(t *testing.T) {
	mockey.PatchConvey("tailscale found", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(name string) (string, error) {
			if name == "tailscale" {
				return "/usr/bin/tailscale", nil
			}
			return "", errors.New("not found")
		}).Build()

		result := checkTailscaleInstalled()
		assert.True(t, result)
	})
}

func TestCheckTailscaleInstalled_NotFound(t *testing.T) {
	mockey.PatchConvey("tailscale not found", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(_ string) (string, error) {
			return "", errors.New("not found")
		}).Build()

		result := checkTailscaleInstalled()
		assert.False(t, result)
	})
}

func TestCheckTailscaledInstalled_Found(t *testing.T) {
	mockey.PatchConvey("tailscaled found", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(name string) (string, error) {
			if name == "tailscaled" {
				return "/usr/bin/tailscaled", nil
			}
			return "", errors.New("not found")
		}).Build()

		result := checkTailscaledInstalled()
		assert.True(t, result)
	})
}

func TestCheckTailscaledInstalled_NotFound(t *testing.T) {
	mockey.PatchConvey("tailscaled not found", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(_ string) (string, error) {
			return "", errors.New("not found")
		}).Build()

		result := checkTailscaledInstalled()
		assert.False(t, result)
	})
}

func TestGetTailscaleVersion_LocateError(t *testing.T) {
	mockey.PatchConvey("locate tailscale error", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(_ string) (string, error) {
			return "", errors.New("not found")
		}).Build()

		_, err := getTailscaleVersion()
		assert.Error(t, err)
	})
}

func TestCheckTailscaleInstalled_Public(t *testing.T) {
	mockey.PatchConvey("CheckTailscaleInstalled public", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(name string) (string, error) {
			if name == "tailscale" {
				return "/usr/bin/tailscale", nil
			}
			return "", errors.New("not found")
		}).Build()

		result := CheckTailscaleInstalled()
		assert.True(t, result)
	})
}

func TestGetTailscaleVersion_SuccessWithMockey(t *testing.T) {
	mockey.PatchConvey("getTailscaleVersion success", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(_ string) (string, error) {
			return "/usr/bin/tailscale", nil
		}).Build()
		mockey.Mock((*exec.Cmd).CombinedOutput).To(func(_ *exec.Cmd) ([]byte, error) {
			return []byte("1.80.0\n"), nil
		}).Build()

		version, err := getTailscaleVersion()
		assert.NoError(t, err)
		assert.Equal(t, "1.80.0", version)
	})
}

func TestGetTailscaleVersion_CommandErrorWithMockey(t *testing.T) {
	mockey.PatchConvey("getTailscaleVersion command error", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(_ string) (string, error) {
			return "/usr/bin/tailscale", nil
		}).Build()
		mockey.Mock((*exec.Cmd).CombinedOutput).To(func(_ *exec.Cmd) ([]byte, error) {
			return []byte("bad output"), errors.New("exec failed")
		}).Build()

		_, err := getTailscaleVersion()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "tailscale --version failed")
	})
}

func TestGetTailscaleVersion_PublicWrapperWithMockey(t *testing.T) {
	mockey.PatchConvey("GetTailscaleVersion public wrapper", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(_ string) (string, error) {
			return "/usr/bin/tailscale", nil
		}).Build()
		mockey.Mock((*exec.Cmd).CombinedOutput).To(func(_ *exec.Cmd) ([]byte, error) {
			return []byte("1.80.0\n"), nil
		}).Build()

		version, err := GetTailscaleVersion()
		assert.NoError(t, err)
		assert.Equal(t, "1.80.0", version)
	})
}

func TestComponentCheck_ServiceInactiveWithMockey(t *testing.T) {
	mockey.PatchConvey("component Check marks unhealthy when service inactive", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(_ string) (string, error) {
			return "/usr/bin/tailscaled", nil
		}).Build()
		mockey.Mock(systemd.IsActive).To(func(_ string) (bool, error) {
			return false, nil
		}).Build()

		comp, err := New(&components.GPUdInstance{RootCtx: context.Background()})
		assert.NoError(t, err)
		result := comp.Check()
		assert.Equal(t, "tailscaled installed but tailscaled service is not active or failed to check", result.Summary())
	})
}
