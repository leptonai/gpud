package persistencemode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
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
	procRoot := testProcView(t, "pid:[4026531836]", "rw,hidepid=off")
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

	// One inaccessible PID could be another daemon holding additional GPUs.
	require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "124", "exe"), 0o755))
	modes, err = daemonDeviceMinors(procRoot, 1)
	require.Error(t, err)
	require.NotErrorIs(t, err, errDaemonNotFound)
	require.Equal(t, map[int]bool{3: true, 5: true}, modes)
}

func TestRestrictedProcViewCannotConfirmDaemonAbsence(t *testing.T) {
	for _, tc := range []struct{ name, ns, options string }{
		{"nested namespace", "pid:[4026533000]", "rw"},
		{"invisible PIDs", "pid:[4026531836]", "rw,hidepid=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := daemonPersistenceModes(testProcView(t, tc.ns, tc.options))
			require.Error(t, err)
			require.NotErrorIs(t, err, errDaemonNotFound)
		})
	}
}

func TestDaemonPersistenceModesErrors(t *testing.T) {
	_, err := daemonPersistenceModes(filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)

	procRoot := testProcView(t, "pid:[4026531836]", "rw")
	require.NoError(t, os.Mkdir(filepath.Join(procRoot, "456"), 0o755))
	require.NoError(t, os.Symlink("/usr/bin/unrelated", filepath.Join(procRoot, "456/exe")))
	_, err = daemonPersistenceModes(procRoot)
	require.ErrorIs(t, err, errDaemonNotFound)

	// An unreadable process identity is distinct from a confirmed absence.
	require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "457", "exe"), 0o755))
	_, err = daemonPersistenceModes(procRoot)
	require.Error(t, err)
	require.NotErrorIs(t, err, errDaemonNotFound)

	partialRoot := t.TempDir()
	partialPIDRoot := filepath.Join(partialRoot, "789")
	require.NoError(t, os.MkdirAll(filepath.Join(partialPIDRoot, "fd"), 0o755))
	require.NoError(t, os.Symlink("/usr/bin/nvidia-persistenced", filepath.Join(partialPIDRoot, "exe")))
	// Verify that a missing fd directory makes the scan incomplete.
	require.NoError(t, os.Remove(filepath.Join(partialPIDRoot, "fd")))
	_, err = daemonPersistenceModes(partialRoot)
	require.Error(t, err)
}
