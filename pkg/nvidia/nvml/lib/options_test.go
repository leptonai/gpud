// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package lib

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	nvinfo "github.com/NVIDIA/go-nvlib/pkg/nvlib/info"
	nvdl "github.com/NVIDIA/go-nvml/pkg/dl"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/pkg/nvidia/driverroot"
	"github.com/leptonai/gpud/pkg/nvidia/nvml/testutil"
)

// TestApplyOptsDefault tests the default behavior of applyOpts when no options are provided
func TestApplyOptsDefault(t *testing.T) {
	// Create an empty Op
	op := &Op{}

	// Apply no options
	op.applyOpts([]OpOption{})

	// Verify that nvmlLib is set to a non-nil value (default nvml.New())
	assert.NotNil(t, op.nvmlLib, "nvmlLib should be set to a default value when no options are provided")
}

func TestResolveNVMLLibraryPath(t *testing.T) {
	cleanupEnvVars()
	t.Cleanup(cleanupEnvVars)

	// With no explicit override, resolution probes the well-known driver
	// roots. Neither "/host" nor "/run/nvidia/driver" exists on a test
	// machine, so the probes find nothing and go-nvml's default system
	// lookup is preserved -- the same outcome bare-metal/systemd runs get.
	assert.Empty(t, resolveNVMLLibraryPath())

	// An explicit library path always wins over the driver-root probes.
	explicit := "/custom/libnvidia-ml.so.1"
	t.Setenv(EnvNVMLLibraryPath, explicit)
	assert.Equal(t, explicit, resolveNVMLLibraryPath())
}

func TestResolveFromDriverRootsFallbacks(t *testing.T) {
	driverRoot := t.TempDir()

	// A mounted but empty driver root (e.g. the GPU Operator has not
	// finished installing the driver yet) must retain the system-library
	// fallback.
	assert.Empty(t, resolveFromDriverRoots(t.TempDir(), driverRoot))

	// Exercise the common non-multiarch layout after the architecture-specific
	// candidate is absent.
	libraryPath := filepath.Join(driverRoot, "usr", "lib64", "libnvidia-ml.so.1")
	require.NoError(t, os.MkdirAll(filepath.Dir(libraryPath), 0o755))
	require.NoError(t, os.WriteFile(libraryPath, nil, 0o644))
	assert.Equal(t, libraryPath, resolveFromDriverRoots(t.TempDir(), driverRoot))
}

// TestResolveFromDriverRootsHostRootPrecedence verifies that a pre-installed
// host driver (host root mount) takes precedence over a GPU Operator-managed
// driver root when both contain an NVML library, mirroring the GPU
// Operator's driver-validation order.
func TestResolveFromDriverRootsHostRootPrecedence(t *testing.T) {
	cleanupEnvVars()
	t.Cleanup(cleanupEnvVars)

	writeLibrary := func(root string) string {
		libraryPath := filepath.Join(root, "usr", "lib", nvmlArchLibraryDir(runtime.GOARCH), "libnvidia-ml.so.1")
		require.NoError(t, os.MkdirAll(filepath.Dir(libraryPath), 0o755))
		require.NoError(t, os.WriteFile(libraryPath, nil, 0o644))
		return libraryPath
	}

	hostRoot := t.TempDir()
	hostLibrary := writeLibrary(hostRoot)
	driverRoot := t.TempDir()
	driverLibrary := writeLibrary(driverRoot)

	// Both present: the pre-installed host driver wins.
	assert.Equal(t, hostLibrary, resolveFromDriverRoots(hostRoot, driverRoot))

	// Host root without libraries falls through to the driver root.
	require.NoError(t, os.Remove(hostLibrary))
	assert.Equal(t, driverLibrary, resolveFromDriverRoots(hostRoot, driverRoot))

	// Neither root provides a library: preserve the system-library fallback.
	require.NoError(t, os.Remove(driverLibrary))
	assert.Empty(t, resolveFromDriverRoots(hostRoot, driverRoot))

	// An explicit library path still wins over both roots.
	explicit := "/custom/libnvidia-ml.so.1"
	t.Setenv(EnvNVMLLibraryPath, explicit)
	assert.Equal(t, explicit, resolveNVMLLibraryPath())
}

// TestResolveFromDriverRootsHostRootOnly verifies host-root resolution when
// the driver root mount is absent/empty.
func TestResolveFromDriverRootsHostRootOnly(t *testing.T) {
	hostRoot := t.TempDir()
	libraryPath := filepath.Join(hostRoot, "usr", "lib64", "libnvidia-ml.so.1")
	require.NoError(t, os.MkdirAll(filepath.Dir(libraryPath), 0o755))
	require.NoError(t, os.WriteFile(libraryPath, nil, 0o644))

	// The lib64 layout is found via the host root even with an empty driver root.
	assert.Equal(t, libraryPath, resolveFromDriverRoots(hostRoot, t.TempDir()))
}

// TestResolveFromDriverRootsDriverReadyContractParsing covers the GPU
// Operator driver-ready contract discovery through the resolver: missing
// contract, host-driver selection ("/"), rejected relative paths, quoted
// values, and a custom driver install directory. The contract parsing itself
// lives in pkg/nvidia/driverroot (shared with the other driver-root
// consumers) and has its own unit tests there.
func TestResolveFromDriverRootsDriverReadyContractParsing(t *testing.T) {
	// Missing contract file.
	assert.Empty(t, resolveFromDriverRoots(t.TempDir(), t.TempDir()))

	writeContract := func(hostRoot, contents string) {
		contractPath := filepath.Join(hostRoot, driverroot.DriverReadyContractPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(contractPath), 0o755))
		require.NoError(t, os.WriteFile(contractPath, []byte(contents), 0o644))
	}

	hostRoot := t.TempDir()

	// The contract selecting the host driver ("/") is covered by the
	// standard host-root probes, so the contract contributes no candidate.
	writeContract(hostRoot, "NVIDIA_DRIVER_ROOT=/\n")
	assert.Empty(t, resolveFromDriverRoots(hostRoot, t.TempDir()))

	// Relative paths are rejected.
	writeContract(hostRoot, "NVIDIA_DRIVER_ROOT=run/nvidia/driver\n")
	assert.Empty(t, resolveFromDriverRoots(hostRoot, t.TempDir()))

	// A custom install directory without the NVML library yields empty.
	writeContract(hostRoot, "NVIDIA_DRIVER_ROOT=\"/opt/nvidia/driver\"\n")
	assert.Empty(t, resolveFromDriverRoots(hostRoot, t.TempDir()))

	// A custom install directory with the NVML library resolves under the
	// host root.
	libraryPath := filepath.Join(hostRoot, "opt", "nvidia", "driver", "usr", "lib", nvmlArchLibraryDir(runtime.GOARCH), "libnvidia-ml.so.1")
	require.NoError(t, os.MkdirAll(filepath.Dir(libraryPath), 0o755))
	require.NoError(t, os.WriteFile(libraryPath, nil, 0o644))
	assert.Equal(t, libraryPath, resolveFromDriverRoots(hostRoot, t.TempDir()))
}

// TestResolveFromDriverRootsDriverReadyContract verifies the GPU Operator's
// driver-ready contract is honored between the host-root and driver-root
// probes: a pre-installed host driver still wins, the Operator-validated
// custom install directory wins over the static driver root, and without the
// contract the static driver root is used.
func TestResolveFromDriverRootsDriverReadyContract(t *testing.T) {
	hostRoot := t.TempDir()
	contractPath := filepath.Join(hostRoot, driverroot.DriverReadyContractPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(contractPath), 0o755))
	require.NoError(t, os.WriteFile(contractPath, []byte("NVIDIA_DRIVER_ROOT=/opt/nvidia/driver\nDRIVER_ROOT_CTR_PATH=/driver-root\n"), 0o644))
	contractLibrary := filepath.Join(hostRoot, "opt", "nvidia", "driver", "usr", "lib64", "libnvidia-ml.so.1")
	require.NoError(t, os.MkdirAll(filepath.Dir(contractLibrary), 0o755))
	require.NoError(t, os.WriteFile(contractLibrary, nil, 0o644))

	driverRoot := t.TempDir()
	staticLibrary := filepath.Join(driverRoot, "usr", "lib", nvmlArchLibraryDir(runtime.GOARCH), "libnvidia-ml.so.1")
	require.NoError(t, os.MkdirAll(filepath.Dir(staticLibrary), 0o755))
	require.NoError(t, os.WriteFile(staticLibrary, nil, 0o644))

	// A pre-installed host driver takes precedence over the contract.
	hostLibrary := filepath.Join(hostRoot, "usr", "lib", nvmlArchLibraryDir(runtime.GOARCH), "libnvidia-ml.so.1")
	require.NoError(t, os.MkdirAll(filepath.Dir(hostLibrary), 0o755))
	require.NoError(t, os.WriteFile(hostLibrary, nil, 0o644))
	assert.Equal(t, hostLibrary, resolveFromDriverRoots(hostRoot, driverRoot))
	require.NoError(t, os.Remove(hostLibrary))

	// The Operator-validated custom install directory wins over the static
	// driver root.
	assert.Equal(t, contractLibrary, resolveFromDriverRoots(hostRoot, driverRoot))

	// Without the contract file, the static driver root is used.
	require.NoError(t, os.Remove(contractPath))
	assert.Equal(t, staticLibrary, resolveFromDriverRoots(hostRoot, driverRoot))
}

// TestFindNVMLCompanionLibraries covers the companion-library selection that
// preloadNVMLCompanionLibraries relies on: only the NVIDIA companions that
// libnvidia-ml needs (libcuda, libnvidia-cfg, libnvidia-gpucomp) may be
// selected from the resolved library's directory.
//
// The critical negative assertion is that libc.so.6 is NEVER selected: the
// GPU Operator driver tree bundles its own glibc, and loading that copy (or
// exposing the whole directory via LD_LIBRARY_PATH) crashes the host process
// with "undefined symbol: __tunable_is_initialized, version GLIBC_PRIVATE".
func TestFindNVMLCompanionLibraries(t *testing.T) {
	writeFiles := func(dir string, names ...string) {
		t.Helper()
		for _, name := range names {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o644))
		}
	}

	// A bare SONAME (no directory) means the system lookup is in use, which
	// also provides the companions -- nothing to preload.
	assert.Nil(t, findNVMLCompanionLibraries("libnvidia-ml.so.1"))

	// A nonexistent or empty driver tree provides nothing.
	assert.Nil(t, findNVMLCompanionLibraries(filepath.Join(t.TempDir(), "does-not-exist", "libnvidia-ml.so.1")))
	emptyDir := t.TempDir()
	assert.Nil(t, findNVMLCompanionLibraries(filepath.Join(emptyDir, "libnvidia-ml.so.1")))

	// Full 580.x driver tree: all three companion families are found, the
	// SONAME symlinks are preferred for libcuda/libnvidia-cfg, the versioned
	// file is used for libnvidia-gpucomp (the only name it ships under), and
	// the bundled glibc is deliberately left out.
	fullDir := t.TempDir()
	writeFiles(fullDir,
		"libnvidia-ml.so.1", "libnvidia-ml.so.580.82.07",
		"libcuda.so", "libcuda.so.1", "libcuda.so.580.82.07",
		"libnvidia-cfg.so", "libnvidia-cfg.so.1", "libnvidia-cfg.so.580.82.07",
		"libnvidia-gpucomp.so.580.82.07",
		"libc.so.6", "libpthread.so.0", "libm.so.6", // operator tree's bundled glibc: must never be preloaded
	)
	assert.Equal(t, []string{
		filepath.Join(fullDir, "libcuda.so.1"),
		filepath.Join(fullDir, "libnvidia-cfg.so.1"),
		filepath.Join(fullDir, "libnvidia-gpucomp.so.580.82.07"),
	}, findNVMLCompanionLibraries(filepath.Join(fullDir, "libnvidia-ml.so.1")))

	// Older drivers ship no libnvidia-gpucomp: selection degrades to the
	// families that exist.
	olderDir := t.TempDir()
	writeFiles(olderDir, "libcuda.so.1", "libcuda.so.535.154.05")
	assert.Equal(t, []string{
		filepath.Join(olderDir, "libcuda.so.1"),
	}, findNVMLCompanionLibraries(filepath.Join(olderDir, "libnvidia-ml.so.1")))

	// Without the SONAME symlink, the versioned file is still usable.
	versionedOnlyDir := t.TempDir()
	writeFiles(versionedOnlyDir, "libcuda.so.580.82.07")
	assert.Equal(t, []string{
		filepath.Join(versionedOnlyDir, "libcuda.so.580.82.07"),
	}, findNVMLCompanionLibraries(filepath.Join(versionedOnlyDir, "libnvidia-ml.so.1")))
}

// TestPreloadNVMLCompanionLibrariesNoCompanions verifies that preloading is a
// safe no-op when the resolved library has no companions (the unit-test
// machine has no driver tree), so applyOpts behavior is unchanged there.
func TestPreloadNVMLCompanionLibrariesNoCompanions(t *testing.T) {
	preloadNVMLCompanionLibraries("libnvidia-ml.so.1")
	preloadNVMLCompanionLibraries(filepath.Join(t.TempDir(), "libnvidia-ml.so.1"))
}

func TestPreloadNVMLCompanionLibrariesContinuesAfterFailure(t *testing.T) {
	dir := t.TempDir()
	cuda := filepath.Join(dir, "libcuda.so.1")
	cfg := filepath.Join(dir, "libnvidia-cfg.so.1")
	require.NoError(t, os.WriteFile(cuda, nil, 0o644))
	require.NoError(t, os.WriteFile(cfg, nil, 0o644))

	type openCall struct {
		name  string
		flags int
	}
	mockey.PatchConvey("continue preloading after an open failure", t, func() {
		var calls []openCall
		mockey.Mock((*nvdl.DynamicLibrary).Open).To(func(lib *nvdl.DynamicLibrary) error {
			calls = append(calls, openCall{name: lib.Name, flags: lib.Flags})
			if lib.Name == cuda {
				return errors.New("open failed")
			}
			return nil
		}).Build()

		preloadNVMLCompanionLibraries(filepath.Join(dir, "libnvidia-ml.so.1"))

		assert.Equal(t, []openCall{
			{name: cuda, flags: nvdl.RTLD_LAZY | nvdl.RTLD_GLOBAL},
			{name: cfg, flags: nvdl.RTLD_LAZY | nvdl.RTLD_GLOBAL},
		}, calls)
	})
}

// TestFindNVMLCompanionLibrariesBrokenDirectoryListing covers the stale GPU
// Operator driver-root case: the directory LISTING returns nothing (broken
// readdir on a leftover driver-container overlay) while file lookups still
// work. The stat-based fallback must still find the companions.
func TestFindNVMLCompanionLibrariesBrokenDirectoryListing(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(name string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o644))
	}
	writeFile("libnvidia-ml.so.580.126.20")
	require.NoError(t, os.Symlink("libnvidia-ml.so.580.126.20", filepath.Join(dir, "libnvidia-ml.so.1")))
	writeFile("libcuda.so.580.126.20")
	require.NoError(t, os.Symlink("libcuda.so.580.126.20", filepath.Join(dir, "libcuda.so.1")))
	writeFile("libnvidia-cfg.so.580.126.20")
	require.NoError(t, os.Symlink("libnvidia-cfg.so.580.126.20", filepath.Join(dir, "libnvidia-cfg.so.1")))
	writeFile("libnvidia-gpucomp.so.580.126.20")

	mockey.PatchConvey("directory listing returns nothing but lookups work", t, func() {
		mockey.Mock(filepath.Glob).To(func(pattern string) ([]string, error) {
			return nil, nil
		}).Build()

		assert.Equal(t, []string{
			filepath.Join(dir, "libcuda.so.1"),
			filepath.Join(dir, "libnvidia-cfg.so.1"),
			filepath.Join(dir, "libnvidia-gpucomp.so.580.126.20"),
		}, findNVMLCompanionLibraries(filepath.Join(dir, "libnvidia-ml.so.1")))
	})
}

func TestProbeCompanionLibrary(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "libcuda.so.1"), nil, 0o644))

	// SONAME probe finds the library
	assert.Equal(t, filepath.Join(dir, "libcuda.so.1"),
		probeCompanionLibrary(dir, nvmlCompanionLibrary{sonames: []string{"libcuda.so.1", "libcuda.so"}}, ""))

	// missing library returns empty
	assert.Empty(t, probeCompanionLibrary(dir, nvmlCompanionLibrary{sonames: []string{"libnvidia-cfg.so.1"}}, ""))

	// versioned family with an underivable version returns empty
	assert.Empty(t, probeCompanionLibrary(dir, nvmlCompanionLibrary{versionedPrefix: "libnvidia-gpucomp.so."}, filepath.Join(dir, "libnvidia-ml.so.1")))
}

func TestNVMLLibraryVersion(t *testing.T) {
	dir := t.TempDir()

	// versioned filename directly
	require.NoError(t, os.WriteFile(filepath.Join(dir, "libnvidia-ml.so.580.126.20"), nil, 0o644))
	assert.Equal(t, "580.126.20", nvmlLibraryVersion(filepath.Join(dir, "libnvidia-ml.so.580.126.20")))

	// SONAME symlink to a versioned file
	require.NoError(t, os.Symlink("libnvidia-ml.so.580.126.20", filepath.Join(dir, "libnvidia-ml.so.1")))
	assert.Equal(t, "580.126.20", nvmlLibraryVersion(filepath.Join(dir, "libnvidia-ml.so.1")))

	// absolute symlink to a versioned file
	absDir := t.TempDir()
	absTarget := filepath.Join(absDir, "libnvidia-ml.so.580.126.20")
	require.NoError(t, os.WriteFile(absTarget, nil, 0o644))
	require.NoError(t, os.Symlink(absTarget, filepath.Join(absDir, "libnvidia-ml.so.1")))
	assert.Equal(t, "580.126.20", nvmlLibraryVersion(filepath.Join(absDir, "libnvidia-ml.so.1")))

	// bare SONAME file (no version) yields nothing
	plainDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(plainDir, "libnvidia-ml.so.1"), nil, 0o644))
	assert.Equal(t, "", nvmlLibraryVersion(filepath.Join(plainDir, "libnvidia-ml.so.1")))

	// nonexistent path yields nothing
	assert.Equal(t, "", nvmlLibraryVersion(filepath.Join(plainDir, "does-not-exist.so.1")))
}

func TestNVMLArchLibraryDir(t *testing.T) {
	tests := map[string]string{
		"amd64":   "x86_64-linux-gnu",
		"arm64":   "aarch64-linux-gnu",
		"ppc64le": "powerpc64le-linux-gnu",
		"unknown": "x86_64-linux-gnu",
	}
	for goarch, expected := range tests {
		t.Run(goarch, func(t *testing.T) {
			assert.Equal(t, expected, nvmlArchLibraryDir(goarch))
		})
	}
}

func TestApplyOptsWithResolvedNVMLLibrary(t *testing.T) {
	cleanupEnvVars()
	t.Cleanup(cleanupEnvVars)

	libraryPath := filepath.Join(t.TempDir(), "libnvidia-ml.so.1")
	require.NoError(t, os.WriteFile(libraryPath, nil, 0o644))
	t.Setenv(EnvNVMLLibraryPath, libraryPath)

	op := &Op{}
	op.applyOpts(nil)
	assert.NotNil(t, op.nvmlLib)
}

// TestWithNVML tests that WithNVML correctly sets the nvmlLib field
func TestWithNVML(t *testing.T) {
	// Create a mock NVML interface
	mockNVML := &mock.Interface{}

	// Create an empty Op
	op := &Op{}

	// Apply the WithNVML option
	op.applyOpts([]OpOption{WithNVML(mockNVML)})

	// Verify that nvmlLib is set to our mock
	assert.Equal(t, mockNVML, op.nvmlLib, "nvmlLib should be set to the provided mock")
}

// TestWithInitReturn tests that WithInitReturn correctly sets the initReturn field
func TestWithInitReturn(t *testing.T) {
	// Create an empty Op
	op := &Op{}

	// Test value
	testReturn := nvml.ERROR_UNKNOWN

	// Apply the WithInitReturn option
	op.applyOpts([]OpOption{WithInitReturn(testReturn)})

	// Verify that initReturn is set and points to our test value
	assert.NotNil(t, op.initReturn, "initReturn should not be nil")
	assert.Equal(t, testReturn, *op.initReturn, "initReturn should be set to the provided value")
}

// TestWithPropertyExtractor tests that WithPropertyExtractor correctly sets the propertyExtractor field
func TestWithPropertyExtractor(t *testing.T) {
	// Create a mock PropertyExtractor
	mockExtractor := &nvinfo.PropertyExtractorMock{}

	// Create an empty Op
	op := &Op{}

	// Apply the WithPropertyExtractor option
	op.applyOpts([]OpOption{WithPropertyExtractor(mockExtractor)})

	// Verify that propertyExtractor is set to our mock
	assert.Equal(t, mockExtractor, op.propertyExtractor, "propertyExtractor should be set to the provided mock")
}

// TestWithDevice tests that WithDevice correctly adds to the devicesToReturn slice
func TestWithDevice(t *testing.T) {
	// Create a mock Device using testutil
	mockDevice := testutil.NewMockDevice(&mock.Device{}, "test-arch", "test-brand", "test-cuda", "test-pci")

	// Create an empty Op
	op := &Op{}

	// Apply the WithDevice option
	op.applyOpts([]OpOption{WithDevice(mockDevice)})

	// Verify that devicesToReturn contains our mock device
	assert.Len(t, op.devicesToReturn, 1, "devicesToReturn should have one device")
	assert.Equal(t, mockDevice, op.devicesToReturn[0], "devicesToReturn should contain the provided device")

	// Add another device and verify both are present
	mockDevice2 := testutil.NewMockDevice(&mock.Device{}, "test-arch2", "test-brand2", "test-cuda2", "test-pci2")
	op.applyOpts([]OpOption{WithDevice(mockDevice2)})

	assert.Len(t, op.devicesToReturn, 2, "devicesToReturn should have two devices")
	assert.Equal(t, mockDevice, op.devicesToReturn[0], "First device should still be present")
	assert.Equal(t, mockDevice2, op.devicesToReturn[1], "Second device should be added")
}

// TestWithDeviceGetRemappedRowsForAllDevs tests that WithDeviceGetRemappedRowsForAllDevs correctly sets the function
func TestWithDeviceGetRemappedRowsForAllDevs(t *testing.T) {
	// Create a test function
	testFunc := func() (corrRows int, uncRows int, isPending bool, failureOccurred bool, ret nvml.Return) {
		return 1, 2, true, false, nvml.SUCCESS
	}

	// Create an empty Op
	op := &Op{}

	// Apply the WithDeviceGetRemappedRowsForAllDevs option
	op.applyOpts([]OpOption{WithDeviceGetRemappedRowsForAllDevs(testFunc)})

	// Verify that the function is set
	assert.NotNil(t, op.devGetRemappedRowsForAllDevs, "devGetRemappedRowsForAllDevs should be set")

	// Call the function and verify it returns the expected values
	corrRows, uncRows, isPending, failureOccurred, ret := op.devGetRemappedRowsForAllDevs()
	assert.Equal(t, 1, corrRows, "corrRows should match")
	assert.Equal(t, 2, uncRows, "uncRows should match")
	assert.True(t, isPending, "isPending should match")
	assert.False(t, failureOccurred, "failureOccurred should match")
	assert.Equal(t, nvml.SUCCESS, ret, "ret should match")
}

// TestWithDeviceGetCurrentClocksEventReasonsForAllDevs tests that WithDeviceGetCurrentClocksEventReasonsForAllDevs correctly sets the function
func TestWithDeviceGetCurrentClocksEventReasonsForAllDevs(t *testing.T) {
	// Create a test function
	testFunc := func() (uint64, nvml.Return) {
		return 42, nvml.SUCCESS
	}

	// Create an empty Op
	op := &Op{}

	// Apply the WithDeviceGetCurrentClocksEventReasonsForAllDevs option
	op.applyOpts([]OpOption{WithDeviceGetCurrentClocksEventReasonsForAllDevs(testFunc)})

	// Verify that the function is set
	assert.NotNil(t, op.devGetCurrentClocksEventReasonsForAllDevs, "devGetCurrentClocksEventReasonsForAllDevs should be set")

	// Call the function and verify it returns the expected values
	reasons, ret := op.devGetCurrentClocksEventReasonsForAllDevs()
	assert.Equal(t, uint64(42), reasons, "reasons should match")
	assert.Equal(t, nvml.SUCCESS, ret, "ret should match")
}

// TestMultipleOptions tests that multiple options can be applied correctly
func TestMultipleOptions(t *testing.T) {
	// Create mocks and test values
	mockNVML := &mock.Interface{}
	mockExtractor := &nvinfo.PropertyExtractorMock{}
	mockDevice := testutil.NewMockDevice(&mock.Device{}, "test-arch", "test-brand", "test-cuda", "test-pci")
	testReturn := nvml.ERROR_UNKNOWN

	// Create test functions
	remappedRowsFunc := func() (corrRows int, uncRows int, isPending bool, failureOccurred bool, ret nvml.Return) {
		return 1, 2, true, false, nvml.SUCCESS
	}

	clockEventsFunc := func() (uint64, nvml.Return) {
		return 42, nvml.SUCCESS
	}

	// Create an empty Op
	op := &Op{}

	// Apply all options at once
	op.applyOpts([]OpOption{
		WithNVML(mockNVML),
		WithInitReturn(testReturn),
		WithPropertyExtractor(mockExtractor),
		WithDevice(mockDevice),
		WithDeviceGetRemappedRowsForAllDevs(remappedRowsFunc),
		WithDeviceGetCurrentClocksEventReasonsForAllDevs(clockEventsFunc),
	})

	// Verify all fields are set correctly
	assert.Equal(t, mockNVML, op.nvmlLib, "nvmlLib should be set correctly")
	assert.NotNil(t, op.initReturn, "initReturn should not be nil")
	assert.Equal(t, testReturn, *op.initReturn, "initReturn should be set correctly")
	assert.Equal(t, mockExtractor, op.propertyExtractor, "propertyExtractor should be set correctly")
	assert.Len(t, op.devicesToReturn, 1, "devicesToReturn should have one device")
	assert.Equal(t, mockDevice, op.devicesToReturn[0], "devicesToReturn should contain the provided device")
	assert.NotNil(t, op.devGetRemappedRowsForAllDevs, "devGetRemappedRowsForAllDevs should be set")
	assert.NotNil(t, op.devGetCurrentClocksEventReasonsForAllDevs, "devGetCurrentClocksEventReasonsForAllDevs should be set")

	// Call the functions and verify they return the expected values
	corrRows, uncRows, isPending, failureOccurred, retRows := op.devGetRemappedRowsForAllDevs()
	assert.Equal(t, 1, corrRows, "corrRows should match")
	assert.Equal(t, 2, uncRows, "uncRows should match")
	assert.True(t, isPending, "isPending should match")
	assert.False(t, failureOccurred, "failureOccurred should match")
	assert.Equal(t, nvml.SUCCESS, retRows, "retRows should match")

	reasons, retClock := op.devGetCurrentClocksEventReasonsForAllDevs()
	assert.Equal(t, uint64(42), reasons, "reasons should match")
	assert.Equal(t, nvml.SUCCESS, retClock, "retClock should match")
}
