// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package persistencemode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func testProcView(t *testing.T, ns, options string) string {
	t.Helper()
	procRoot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "1/ns"), 0o755))
	require.NoError(t, os.Symlink(ns, filepath.Join(procRoot, "1/ns/pid")))
	require.NoError(t, os.Mkdir(filepath.Join(procRoot, "self"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(procRoot, "self/mounts"), []byte("proc "+procRoot+" proc "+options+" 0 0\n"), 0o644))
	return procRoot
}

func TestDaemonPersistenceModes(t *testing.T) {
	procRoot := testProcView(t, "pid:[4026531836]", "rw,hidepid=1")
	require.NoError(t, os.WriteFile(filepath.Join(procRoot, "stat"), nil, 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(procRoot, "not-a-pid"), 0o755))
	firstPIDRoot := filepath.Join(procRoot, "122")
	require.NoError(t, os.MkdirAll(filepath.Join(firstPIDRoot, "fd"), 0o755))
	require.NoError(t, os.Symlink("/usr/bin/nvidia-persistenced", filepath.Join(firstPIDRoot, "exe")))
	// Exercise real stat(2) on character devices without a GPU or mknod.
	// The Linux memory driver (major 1) supplies minors 3 (null) and 5 (zero).
	require.NoError(t, os.Symlink("/dev/null", filepath.Join(firstPIDRoot, "fd", "3")))
	pidRoot := filepath.Join(procRoot, "123")
	require.NoError(t, os.MkdirAll(filepath.Join(pidRoot, "fd"), 0o755))
	require.NoError(t, os.Symlink("/usr/bin/nvidia-persistenced (deleted)", filepath.Join(pidRoot, "exe")))
	require.NoError(t, os.Symlink("/dev/zero", filepath.Join(pidRoot, "fd", "3")))
	lookalike := filepath.Join(procRoot, "nvidia0")
	require.NoError(t, os.WriteFile(lookalike, nil, 0o600))
	require.NoError(t, os.Symlink(lookalike, filepath.Join(pidRoot, "fd", "4")))

	modes, err := daemonPersistenceModes(procRoot)
	require.NoError(t, err)
	require.Empty(t, modes, "unrelated character devices must not count for NVIDIA")
	modes, err = daemonDeviceMinors(procRoot, 1)
	require.NoError(t, err)
	require.Equal(t, map[int]bool{3: true, 5: true}, modes)

	// A descriptor can disappear between readdir and stat. Preserve the
	// other observations and identify the descriptor that could not be read.
	badFD := filepath.Join(pidRoot, "fd", "7")
	require.NoError(t, os.Symlink("/missing-device-for-test", badFD))
	modes, err = daemonDeviceMinors(procRoot, 1)
	require.ErrorContains(t, err, badFD)
	require.Equal(t, map[int]bool{3: true, 5: true}, modes)
	require.NoError(t, os.Remove(badFD))

	// One inaccessible PID could be another daemon holding additional GPUs.
	require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "124", "exe"), 0o755))
	modes, err = daemonDeviceMinors(procRoot, 1)
	require.Error(t, err)
	require.Equal(t, map[int]bool{3: true, 5: true}, modes)
}

func TestProcViewVisibility(t *testing.T) {
	const host = "pid:[4026531836]"
	for _, option := range []string{"0", "off", "1", "noaccess"} {
		t.Run(option, func(t *testing.T) {
			_, err := daemonPersistenceModes(testProcView(t, host, "rw,hidepid="+option))
			require.NoError(t, err)
		})
	}
	for _, option := range []string{"2", "invisible", "4", "ptraceable"} {
		t.Run(option, func(t *testing.T) {
			_, err := daemonPersistenceModes(testProcView(t, host, "rw,hidepid="+option))
			require.Error(t, err)
		})
	}
	_, err := daemonPersistenceModes(testProcView(t, "pid:[4026533000]", "rw"))
	require.Error(t, err)
}

func TestDaemonPersistenceModesErrors(t *testing.T) {
	_, err := daemonPersistenceModes(filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)

	procRoot := testProcView(t, "pid:[4026531836]", "rw")
	require.NoError(t, os.Mkdir(filepath.Join(procRoot, "456"), 0o755))
	require.NoError(t, os.Symlink("/usr/bin/unrelated", filepath.Join(procRoot, "456/exe")))
	modes, err := daemonPersistenceModes(procRoot)
	require.NoError(t, err)
	require.Empty(t, modes)

	// An unreadable process identity is distinct from a confirmed absence.
	require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "457", "exe"), 0o755))
	_, err = daemonPersistenceModes(procRoot)
	require.Error(t, err)

	partialRoot := t.TempDir()
	partialPIDRoot := filepath.Join(partialRoot, "789")
	require.NoError(t, os.MkdirAll(filepath.Join(partialPIDRoot, "fd"), 0o755))
	require.NoError(t, os.Symlink("/usr/bin/nvidia-persistenced", filepath.Join(partialPIDRoot, "exe")))
	// Verify that a missing fd directory makes the scan incomplete.
	require.NoError(t, os.Remove(filepath.Join(partialPIDRoot, "fd")))
	_, err = daemonPersistenceModes(partialRoot)
	require.Error(t, err)
}

func TestSharedNVIDIADevicesDoNotIdentifyAGPU(t *testing.T) {
	for _, minor := range []uint32{254, 255} {
		st := unix.Stat_t{Mode: unix.S_IFCHR, Rdev: unix.Mkdev(195, minor)}
		require.False(t, isGPUDevice(&st, 195))
	}
}
