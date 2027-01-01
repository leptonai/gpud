// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package disk

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunDfCommandExecutes is a regression test for the blockdev-usage override:
// runDfCommand must Start() the process before reading it. A missing Start()
// previously surfaced at runtime as "failed to read df output: process not
// started", failing the disk component's ext4 partitions check. Using "echo"
// keeps the test portable (no dependency on df flag support).
func TestRunDfCommandExecutes(t *testing.T) {
	out, err := runDfCommand(context.Background(), "echo disk-ok")
	require.NoError(t, err)
	assert.Contains(t, out, "disk-ok")
}

func TestGetUsageWithCommandTargetsOneFilesystem(t *testing.T) {
	command := diskCommandFixture(t, `
[ "$#" -eq 5 ] && [ "$1 $2 $3 $4" = '-T -B1 -P --' ] || exit 9
[ "$5" = "$EXPECTED_TARGET" ] || exit 10
printf '%s\n' 'Filesystem Type 1B-blocks Used Available Capacity Mounted on' '/dev/root ext4 1000 400 600 40% /'
`)
	for _, target := range []string{"/", "/mount with spaces", "/mount'$(exit 99)`exit 99`"} {
		t.Run(target, func(t *testing.T) {
			t.Setenv("EXPECTED_TARGET", target)
			usage, err := GetUsageWithCommand(context.Background(), target, command)
			require.NoError(t, err)
			assert.Equal(t, &Usage{TotalBytes: 1000, UsedBytes: 400, FreeBytes: 600}, usage)
		})
	}
}

func TestGetUsageWithCommandDefaultDf(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
[ "$#" -eq 5 ] && [ "$1 $2 $3 $4 $5" = '-T -B1 -P -- /' ] || exit 9
printf '%s\n' '/dev/root ext4 1000 400 600 40% /'
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "df"), []byte(script), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	usage, err := GetUsageWithCommand(context.Background(), "/", "")
	require.NoError(t, err)
	assert.Equal(t, &Usage{TotalBytes: 1000, UsedBytes: 400, FreeBytes: 600}, usage)
}

func TestGetUsageWithCommandRejectsEmptyTarget(t *testing.T) {
	usage, err := GetUsageWithCommand(context.Background(), "", "exit 99")
	assert.Nil(t, usage)
	require.EqualError(t, err, "empty usage target")
}

func TestGetUsageWithCommandRejectsMissingUsage(t *testing.T) {
	for _, output := range []string{"", "Filesystem Type 1B-blocks Used Available Capacity Mounted on", "/dev/root ext4 invalid 0 0 0% /"} {
		t.Run(output, func(t *testing.T) {
			t.Setenv("DF_OUTPUT", output)
			usage, err := GetUsageWithCommand(context.Background(), "/", diskCommandFixture(t, `printf '%s\n' "$DF_OUTPUT"`))
			require.Error(t, err)
			assert.Nil(t, usage)
		})
	}
}

func TestTypedDfScanExcludesOtherFilesystemsBeforeCollection(t *testing.T) {
	command := diskCommandFixture(t, `
[ "$*" = '-T -B1 -P -t ext4' ] || exit 9
printf '%s\n' '/dev/root ext4 1000 400 600 40% /'
`)
	parts, err := GetPartitions(context.Background(), WithBlockdevUsageCommand(command), WithFstypeName("ext4"))
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.Equal(t, "/", parts[0].MountPoint)
	assert.Equal(t, uint64(1000), parts[0].Usage.TotalBytes)
}

func TestParseDfOutput(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		want    Partitions
		wantErr bool
	}{
		{
			name:   "empty output",
			output: "",
			want:   Partitions{},
		},
		{
			name: "typical df -T -B1 -P output",
			output: `Filesystem     Type 1B-blocks         Used     Available Capacity Mounted on
/dev/root      ext4 133003395072 36369936384   96616681472      28% /
/dev/sdb1      ext4 3063790665728      32768 2908082184192       1% /mnt`,
			want: Partitions{
				{
					Device:     "/dev/root",
					Fstype:     "ext4",
					MountPoint: "/",
					Mounted:    true,
					Usage: &Usage{
						TotalBytes: 133003395072,
						FreeBytes:  96616681472,
						UsedBytes:  36369936384,
					},
				},
				{
					Device:     "/dev/sdb1",
					Fstype:     "ext4",
					MountPoint: "/mnt",
					Mounted:    true,
					Usage: &Usage{
						TotalBytes: 3063790665728,
						FreeBytes:  2908082184192,
						UsedBytes:  32768,
					},
				},
			},
		},
		{
			name: "mount point with spaces is preserved",
			output: `Filesystem Type 1B-blocks Used Available Capacity Mounted on
/dev/sdc1 ext4 1000 100 900 10% /mnt/my disk`,
			want: Partitions{
				{
					Device:     "/dev/sdc1",
					Fstype:     "ext4",
					MountPoint: "/mnt/my disk",
					Mounted:    true,
					Usage:      &Usage{TotalBytes: 1000, FreeBytes: 900, UsedBytes: 100},
				},
			},
		},
		{
			name: "non-numeric and short lines are skipped defensively",
			output: `Filesystem Type 1B-blocks Used Available Capacity Mounted on
df: /broken: Permission denied
overlay overlay - - - - /
/dev/root ext4 1000 100 900 10% /
short line`,
			want: Partitions{
				{
					Device:     "/dev/root",
					Fstype:     "ext4",
					MountPoint: "/",
					Mounted:    true,
					Usage:      &Usage{TotalBytes: 1000, FreeBytes: 900, UsedBytes: 100},
				},
			},
		},
		{
			name: "blank lines are ignored",
			output: `
Filesystem Type 1B-blocks Used Available Capacity Mounted on

/dev/root ext4 1000 100 900 10% /
`,
			want: Partitions{
				{
					Device:     "/dev/root",
					Fstype:     "ext4",
					MountPoint: "/",
					Mounted:    true,
					Usage:      &Usage{TotalBytes: 1000, FreeBytes: 900, UsedBytes: 100},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDfOutput(tt.output)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFilterDfPartitions(t *testing.T) {
	t.Run("configured df excludes rejected mount point", func(t *testing.T) {
		command := diskCommandFixture(t, `
printf '%s\n' '/dev/keep ext4 1000 400 600 40% /keep' '/dev/drop ext4 2000 500 1500 25% /drop'
`)
		parts, err := GetPartitions(context.Background(),
			WithBlockdevUsageCommand(command),
			WithMountPoint(func(mountPoint string) bool { return mountPoint == "/keep" }),
		)
		require.NoError(t, err)
		require.Len(t, parts, 1)
		assert.Equal(t, Partition{
			Device:     "/dev/keep",
			Fstype:     "ext4",
			MountPoint: "/keep",
			Mounted:    true,
			Usage:      &Usage{TotalBytes: 1000, UsedBytes: 400, FreeBytes: 600},
		}, parts[0])
	})

	parsed := Partitions{
		{Device: "/dev/root", Fstype: "ext4", MountPoint: "/", Usage: &Usage{TotalBytes: 1000}},
		{Device: "overlay", Fstype: "overlay", MountPoint: "/", Usage: &Usage{TotalBytes: 9999}},
		{Device: "/dev/sdb1", Fstype: "ext4", MountPoint: "/mnt", Usage: &Usage{TotalBytes: 5000}},
		{Device: "nfsserver:/exp", Fstype: "nfs4", MountPoint: "/nfs", Usage: &Usage{TotalBytes: 7000}},
	}

	t.Run("ext4 filter keeps only ext4 and sorts by total desc", func(t *testing.T) {
		op := &Op{}
		require.NoError(t, op.applyOpts([]OpOption{WithFstype(DefaultExt4FsTypeFunc), WithMountPoint(DefaultMountPointFunc)}))

		got := filterDfPartitions(parsed, op)
		require.Len(t, got, 2)
		// sorted descending by total bytes: /mnt (5000) before / (1000)
		assert.Equal(t, "/mnt", got[0].MountPoint)
		assert.Equal(t, "/", got[1].MountPoint)
		for _, p := range got {
			assert.True(t, p.Mounted, "df partition should be marked mounted")
			require.NotNil(t, p.Usage)
		}
	})

	t.Run("skipUsage leaves usage nil", func(t *testing.T) {
		op := &Op{}
		require.NoError(t, op.applyOpts([]OpOption{WithFstype(DefaultExt4FsTypeFunc), WithMountPoint(DefaultMountPointFunc), WithSkipUsage()}))

		got := filterDfPartitions(parsed, op)
		for _, p := range got {
			assert.Nil(t, p.Usage, "expected usage to be nil with WithSkipUsage")
		}
	})

	t.Run("nfs filter keeps only nfs", func(t *testing.T) {
		op := &Op{}
		require.NoError(t, op.applyOpts([]OpOption{WithFstype(DefaultNFSFsTypeFunc), WithMountPoint(DefaultMountPointFunc)}))

		got := filterDfPartitions(parsed, op)
		require.Len(t, got, 1)
		assert.Equal(t, "nfs4", got[0].Fstype)
	})
}

// TestDiskCommandOptionsDefaultEmpty asserts the backward-compatibility
// invariant: with no override options, the command fields are empty, which makes
// FindMnt/lsblk/GetPartitions take the legacy in-namespace code paths.
func TestDiskCommandOptionsDefaultEmpty(t *testing.T) {
	op := &Op{}
	require.NoError(t, op.applyOpts(nil))
	assert.Empty(t, op.findmntCommand)
	assert.Empty(t, op.lsblkCommand)
	assert.Empty(t, op.blockdevUsageCommand)
}

func TestDiskCommandOptionsSet(t *testing.T) {
	op := &Op{}
	err := op.applyOpts([]OpOption{
		WithFindmntCommand("nsenter --target 1 --mount -- findmnt"),
		WithLsblkCommand("nsenter --target 1 --mount -- lsblk"),
		WithBlockdevUsageCommand("nsenter --target 1 --mount -- df"),
	})
	require.NoError(t, err)
	assert.Equal(t, "nsenter --target 1 --mount -- findmnt", op.findmntCommand)
	assert.Equal(t, "nsenter --target 1 --mount -- lsblk", op.lsblkCommand)
	assert.Equal(t, "nsenter --target 1 --mount -- df", op.blockdevUsageCommand)
}

// TestFindMntCommandWithOverrideBase verifies the command builder uses the
// override invocation prefix verbatim and still appends the flags gpud controls.
func TestFindMntCommandWithOverrideBase(t *testing.T) {
	got := findMntCommand("nsenter --target 1 --mount -- findmnt", "/var/lib/kubelet")
	assert.Equal(t, "nsenter --target 1 --mount -- findmnt --target /var/lib/kubelet --json --df", got)
}

func TestTypedDfScanHandlesNoMatchingFilesystems(t *testing.T) {
	t.Setenv("LC_ALL", "invalid-locale")
	command := diskCommandFixture(t, `
[ "$LC_ALL" = C ] || exit 9
[ "$*" = '-T -B1 -P -t ext4' ] || exit 9
printf '%s\n' 'df: no file systems processed' >&2
exit 1
`)
	parts, err := GetPartitions(t.Context(), WithBlockdevUsageCommand(command), WithFstypeName("ext4"))
	require.NoError(t, err)
	assert.Empty(t, parts)
	_, err = GetPartitions(t.Context(), WithBlockdevUsageCommand(command))
	require.Error(t, err, "an unfiltered scan failure must not be ignored")
}

func TestTypedDfScanPreservesRealFailures(t *testing.T) {
	for name, body := range map[string]string{
		"permission denied":    "printf '%s\n' 'df: /data: Permission denied' >&2; exit 1",
		"partial output":       "printf '%s\n' '/dev/root ext4 1000 400 600 40% /'; printf '%s\n' 'df: no file systems processed' >&2; exit 1",
		"multiple diagnostics": "printf '%s\n' 'df: /data: Permission denied' 'df: no file systems processed' >&2; exit 1",
		"wrapper error":        "printf '%s\n' 'df: no file systems processed' >&2; exit 7",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := GetPartitions(t.Context(), WithBlockdevUsageCommand(diskCommandFixture(t, body)), WithFstypeName("ext4"))
			require.Error(t, err)
		})
	}
}

func TestTypedDfScanRealEmptyType(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("GNU df flags")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	version, err := exec.CommandContext(ctx, "df", "--version").Output()
	if err != nil || !strings.Contains(string(version), "GNU coreutils") {
		t.Skip("GNU df unavailable")
	}
	parts, err := GetPartitions(ctx, WithBlockdevUsageCommand("df"), WithFstypeName("gpud-test-no-such-filesystem"))
	require.NoError(t, err)
	assert.Empty(t, parts)
}
