// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fuse

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeConnectionFiles(t *testing.T, dir, congestionThreshold, maxBackground, waiting string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "congestion_threshold"), []byte(congestionThreshold), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "max_background"), []byte(maxBackground), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "waiting"), []byte(waiting), 0o644))
}

func TestListConnectionsNonDirectoryEntriesIgnored(t *testing.T) {
	base := t.TempDir()

	writeConnectionFiles(t, filepath.Join(base, "42"), "100\n", "200\n", "10\n")
	require.NoError(t, os.WriteFile(filepath.Join(base, "not-a-dir"), []byte("ignore me"), 0o644))

	infos, err := listConnections(base)
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.Equal(t, 42, infos[0].Device)
}

func TestListConnectionsErrors(t *testing.T) {
	tests := []struct {
		name       string
		build      func(t *testing.T, root string)
		errSnippet string
	}{
		{
			name: "invalid device directory name",
			build: func(t *testing.T, root string) {
				writeConnectionFiles(t, filepath.Join(root, "abc"), "100\n", "200\n", "10\n")
			},
			errSnippet: "invalid syntax",
		},
		{
			name: "missing waiting file",
			build: func(t *testing.T, root string) {
				dir := filepath.Join(root, "12")
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "congestion_threshold"), []byte("100\n"), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "max_background"), []byte("200\n"), 0o644))
			},
			errSnippet: "waiting",
		},
		{
			name: "missing congestion threshold file",
			build: func(t *testing.T, root string) {
				dir := filepath.Join(root, "16")
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "max_background"), []byte("200\n"), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "waiting"), []byte("10\n"), 0o644))
			},
			errSnippet: "congestion_threshold",
		},
		{
			name: "missing max background file",
			build: func(t *testing.T, root string) {
				dir := filepath.Join(root, "17")
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "congestion_threshold"), []byte("100\n"), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "waiting"), []byte("10\n"), 0o644))
			},
			errSnippet: "max_background",
		},
		{
			name: "invalid waiting content",
			build: func(t *testing.T, root string) {
				writeConnectionFiles(t, filepath.Join(root, "13"), "100\n", "200\n", "not-an-int\n")
			},
			errSnippet: "invalid syntax",
		},
		{
			name: "invalid congestion threshold content",
			build: func(t *testing.T, root string) {
				writeConnectionFiles(t, filepath.Join(root, "14"), "bad\n", "200\n", "10\n")
			},
			errSnippet: "invalid syntax",
		},
		{
			name: "invalid max background content",
			build: func(t *testing.T, root string) {
				writeConnectionFiles(t, filepath.Join(root, "15"), "100\n", "bad\n", "10\n")
			},
			errSnippet: "invalid syntax",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			tt.build(t, base)

			_, err := listConnections(base)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errSnippet)
		})
	}
}

func TestListConnectionsWithFinderMixedResults(t *testing.T) {
	base := t.TempDir()
	writeConnectionFiles(t, filepath.Join(base, "100"), "100\n", "200\n", "10\n")
	writeConnectionFiles(t, filepath.Join(base, "101"), "150\n", "300\n", "15\n")

	finder := func(minor int) (string, string, error) {
		if minor == 100 {
			return "", "", fmt.Errorf("simulated lookup failure")
		}
		return "fuse.test", "test-device", nil
	}

	infos, err := listConnectionsWithFinder(finder, base)
	require.NoError(t, err)
	require.Len(t, infos, 2)

	byDevice := make(map[int]ConnectionInfo, len(infos))
	for _, info := range infos {
		byDevice[info.Device] = info
	}

	assert.Empty(t, byDevice[100].Fstype)
	assert.Empty(t, byDevice[100].DeviceName)
	assert.Equal(t, "fuse.test", byDevice[101].Fstype)
	assert.Equal(t, "test-device", byDevice[101].DeviceName)
}

func TestListConnectionsDefaultDispatch(t *testing.T) {
	const minor = 42
	wantInfos := ConnectionInfos{{Device: minor, Fstype: "fuse.test", DeviceName: "test-device"}}
	wantErr := fmt.Errorf("connection directory unavailable")

	originalFinder := defaultFindFsTypeAndDeviceByMinorNumber
	t.Cleanup(func() { defaultFindFsTypeAndDeviceByMinorNumber = originalFinder })
	finderCalls := 0
	defaultFindFsTypeAndDeviceByMinorNumber = func(gotMinor int) (string, string, error) {
		finderCalls++
		assert.Equal(t, minor, gotMinor)
		return "fuse.test", "test-device", nil
	}

	tests := []struct {
		name  string
		infos ConnectionInfos
		err   error
	}{
		{name: "success", infos: wantInfos},
		{name: "error", err: wantErr},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			finderCalls = 0
			mockey.PatchConvey(tt.name, t, func() {
				delegateCalls := 0
				mockey.Mock(listConnectionsWithFinder).To(func(finder findFsTypeAndDeviceByMinorNumberFunc, dir string) (ConnectionInfos, error) {
					delegateCalls++
					assert.Equal(t, DefaultConnectionsDir, dir)
					if tt.err == nil {
						fsType, device, err := finder(minor)
						assert.NoError(t, err)
						assert.Equal(t, "fuse.test", fsType)
						assert.Equal(t, "test-device", device)
					}
					return tt.infos, tt.err
				}).Build()

				infos, err := ListConnections()
				assert.Equal(t, 1, delegateCalls)
				assert.Equal(t, tt.infos, infos)
				assert.True(t, err == tt.err, "error was not propagated unchanged: %v", err)
				if tt.err == nil {
					assert.Equal(t, 1, finderCalls)
				} else {
					assert.Zero(t, finderCalls)
				}
			})
		})
	}
}
