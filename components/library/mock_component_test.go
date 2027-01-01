// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/file"
	"github.com/leptonai/gpud/pkg/nvidia/driverroot"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/device"
	nvmllib "github.com/leptonai/gpud/pkg/nvidia/nvml/lib"
	nvidiapci "github.com/leptonai/gpud/pkg/nvidia/pci"
	nvidiaproduct "github.com/leptonai/gpud/pkg/nvidia/product"
)

type fakeNVMLInstanceLibrary struct{}

func (f *fakeNVMLInstanceLibrary) NVMLExists() bool { return true }
func (f *fakeNVMLInstanceLibrary) Library() nvmllib.Library {
	return nil
}
func (f *fakeNVMLInstanceLibrary) Devices() map[string]device.Device { return nil }
func (f *fakeNVMLInstanceLibrary) ProductName() string               { return "" }
func (f *fakeNVMLInstanceLibrary) Architecture() string              { return "" }
func (f *fakeNVMLInstanceLibrary) Brand() string                     { return "" }
func (f *fakeNVMLInstanceLibrary) DriverVersion() string             { return "" }
func (f *fakeNVMLInstanceLibrary) DriverMajor() int                  { return 0 }
func (f *fakeNVMLInstanceLibrary) CUDAVersion() string               { return "" }
func (f *fakeNVMLInstanceLibrary) FabricManagerSupported() bool      { return false }
func (f *fakeNVMLInstanceLibrary) FabricStateSupported() bool        { return false }
func (f *fakeNVMLInstanceLibrary) Capabilities() nvidiaproduct.Capabilities {
	// This fixture does not model capability-gated behavior.
	return nvidiaproduct.Capabilities{}
}
func (f *fakeNVMLInstanceLibrary) GetMemoryErrorManagementCapabilities() nvidiaproduct.MemoryErrorManagementCapabilities {
	return nvidiaproduct.MemoryErrorManagementCapabilities{}
}
func (f *fakeNVMLInstanceLibrary) Shutdown() error  { return nil }
func (f *fakeNVMLInstanceLibrary) InitError() error { return nil }

func TestCheck_WithNVMLMissingLibrariesWithMockey(t *testing.T) {
	mockey.PatchConvey("Check marks unhealthy when default libraries missing", t, func() {
		gpudInstance := &components.GPUdInstance{
			RootCtx:      context.Background(),
			NVMLInstance: &fakeNVMLInstanceLibrary{},
		}
		comp, err := New(gpudInstance)
		require.NoError(t, err)

		mockey.Mock(file.FindLibrary).To(func(_ string, _ ...file.OpOption) (string, error) {
			return "", file.ErrLibraryNotFound
		}).Build()

		result := comp.Check()
		assert.Equal(t, apiv1.HealthStateTypeUnhealthy, result.HealthStateType())
		assert.Contains(t, result.Summary(), "library")
	})
}

func TestLibraryBackgroundPCIRecheck(t *testing.T) {
	mockey.PatchConvey("background checks use the constructor PCI detector", t, func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		ticks := make(chan time.Time, 1)
		ticker.C = ticks
		mockey.Mock(time.NewTicker).To(func(_ time.Duration) *time.Ticker {
			return ticker
		}).Build()

		created, err := New(&components.GPUdInstance{})
		require.NoError(t, err)
		defer func() { assert.NoError(t, created.Close()) }()
		comp, ok := created.(*component)
		require.True(t, ok)

		calls := make(chan string, 2)
		callCount := 0 // The background check is the only caller.
		mockey.Mock(nvidiapci.HasNVIDIAGPU).To(func(dir string) (bool, error) {
			callCount++
			if callCount == 2 {
				_ = comp.Close()
			}
			calls <- dir
			return callCount == 2, nil
		}).Build()

		waitCall := func() string {
			select {
			case dir := <-calls:
				return dir
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for PCI detection")
				return ""
			}
		}
		waitResult := func(health apiv1.HealthStateType) *checkResult {
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				comp.lastMu.RLock()
				result := comp.lastCheckResult
				comp.lastMu.RUnlock()
				if result != nil && result.HealthStateType() == health {
					return result
				}
				time.Sleep(time.Millisecond)
			}
			t.Fatal("timed out waiting for background health result")
			return nil
		}

		require.NoError(t, comp.Start())
		assert.Equal(t, nvidiapci.DefaultSysfsPCIDevicesDir, waitCall())
		first := waitResult(apiv1.HealthStateTypeHealthy)
		assert.Equal(t, "NVML not loaded; no NVIDIA libraries to check", first.Summary())

		ticks <- time.Now()
		assert.Equal(t, nvidiapci.DefaultSysfsPCIDevicesDir, waitCall())
		second := waitResult(apiv1.HealthStateTypeUnhealthy)
		assert.Equal(t, "NVIDIA GPU detected but the NVIDIA NVML library is not loaded; cannot verify NVIDIA libraries", second.Summary())
	})
}

func TestLibraryDriverRootDiscovery(t *testing.T) {
	mockey.PatchConvey("library roots are captured and refreshed", t, func() {
		rootA, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		rootB, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		libraryName := "libgpud-test-" + filepath.Base(rootA) + ".so"
		pathA := filepath.Join(rootA, "usr", "lib", libraryName)
		pathB := filepath.Join(rootB, "usr", "lib", libraryName)
		require.NoError(t, os.MkdirAll(filepath.Dir(pathA), 0o755))
		require.NoError(t, os.WriteFile(pathA, []byte("test library"), 0o644))

		roots := []string{rootA}
		mockey.Mock(driverroot.Existing).To(func() []string { return roots }).Build()
		created, err := New(&components.GPUdInstance{NVMLInstance: &fakeNVMLInstanceLibrary{}})
		require.NoError(t, err)
		defer func() { assert.NoError(t, created.Close()) }()
		comp, ok := created.(*component)
		require.True(t, ok)
		comp.libraries = map[string][]string{libraryName: {}}
		assert.True(t, comp.IsSupported())

		roots = nil
		first, ok := comp.Check().(*checkResult)
		require.True(t, ok)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, first.HealthStateType())
		assert.Equal(t, []string{pathA}, first.ResolvedLibraries)

		require.NoError(t, os.Remove(pathA))
		require.NoError(t, os.MkdirAll(filepath.Dir(pathB), 0o755))
		require.NoError(t, os.WriteFile(pathB, []byte("test library"), 0o644))
		roots = []string{rootB}
		second, ok := comp.Check().(*checkResult)
		require.True(t, ok)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, second.HealthStateType())
		assert.Equal(t, []string{pathB}, second.ResolvedLibraries)
	})
}

func TestCheckResult_StringMarshalErrorWithMockey(t *testing.T) {
	mockey.PatchConvey("checkResult String returns marshal error", t, func() {
		mockey.Mock(yaml.Marshal).To(func(_ any) ([]byte, error) {
			return nil, errors.New("marshal failed")
		}).Build()

		cr := &checkResult{reason: "ok"}
		assert.Contains(t, cr.String(), "error marshaling data")
	})
}

var _ nvidianvml.Instance = &fakeNVMLInstanceLibrary{}
