// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package persistencemode

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// CLOCK_BOOTTIME includes time spent suspended and is comparable across
// process restarts on the same boot, even if the wall clock changes.
func bootElapsed() (time.Duration, error) {
	var ts unix.Timespec
	err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts)
	return time.Duration(ts.Nano()), err
}

// daemonPersistenceModes returns the GPU minor numbers that a live
// nvidia-persistenced process currently holds open. NVIDIA's daemon
// implementation opens a GPU device when persistence is enabled and closes
// it when disabled; those handles are the mechanism that keeps driver state
// loaded. Reading them from proc therefore observes current per-GPU state
// without executing nvidia-smi or inferring state from startup arguments.
// On a partial scan, the returned handles are still positive evidence, but
// an unlisted minor cannot be used to confirm disabled persistence.
func daemonPersistenceModes(procRoot string) (map[int]bool, error) {
	// NV_MAJOR_DEVICE_NUMBER in NVIDIA's nvidia-modprobe device-node implementation.
	return daemonDeviceMinors(procRoot, 195)
}

func daemonDeviceMinors(procRoot string, deviceMajor uint32) (map[int]bool, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	modes := make(map[int]bool)
	var scanErr error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		pidRoot := filepath.Join(procRoot, entry.Name())
		exe, err := os.Readlink(filepath.Join(pidRoot, "exe"))
		if err != nil {
			// Exited processes and kernel threads have no executable.
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ESRCH) {
				scanErr = err
			}
			continue
		}
		if filepath.Base(strings.TrimSuffix(exe, " (deleted)")) != "nvidia-persistenced" {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(pidRoot, "fd"))
		if err != nil {
			scanErr = err
			continue
		}
		for _, fd := range fds {
			// Stat the open file itself. Container mounts can give the same
			// device different names, and other drivers can reuse its minor.
			var st unix.Stat_t
			fdPath := filepath.Join(pidRoot, "fd", fd.Name())
			if err := unix.Stat(fdPath, &st); err != nil {
				scanErr = &os.PathError{Op: "stat", Path: fdPath, Err: err}
				continue
			}
			if isGPUDevice(&st, deviceMajor) {
				modes[int(unix.Minor(st.Rdev))] = true
			}
		}
	}
	if scanErr != nil {
		return modes, scanErr
	}
	return modes, checkHostProcView(procRoot)
}

func isGPUDevice(st *unix.Stat_t, deviceMajor uint32) bool {
	// nvidia-modprobe reserves these minors on the GPU major for
	// /dev/nvidia-modeset and /dev/nvidiactl. Neither identifies a GPU.
	const modesetMinor, controlMinor = 254, 255
	minor := unix.Minor(st.Rdev)
	return st.Mode&unix.S_IFMT == unix.S_IFCHR && unix.Major(st.Rdev) == deviceMajor &&
		minor != modesetMinor && minor != controlMinor
}

// A nested PID namespace and procfs hidepid mounts can silently omit a daemon
// from ReadDir even when every visible process was read successfully.
func checkHostProcView(procRoot string) error {
	ns, err := os.Readlink(filepath.Join(procRoot, "1/ns/pid"))
	if err != nil {
		return err
	}
	// PID_NS_INIT_INO from linux/nsfs.h identifies the initial PID namespace.
	if ns != "pid:[4026531836]" {
		return fmt.Errorf("procfs shows a nested PID namespace: %s", ns)
	}
	mounts, err := os.ReadFile(filepath.Join(procRoot, "self/mounts"))
	if err != nil {
		return err
	}
	found := false
	for line := range strings.SplitSeq(string(mounts), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[1] != procRoot || f[2] != "proc" {
			continue
		}
		found = true
		for opt := range strings.SplitSeq(f[3], ",") {
			if v, ok := strings.CutPrefix(opt, "hidepid="); ok && v != "0" && v != "off" && v != "1" && v != "noaccess" {
				return fmt.Errorf("procfs restricts process visibility: %s", opt)
			}
		}
	}
	if !found {
		return fmt.Errorf("cannot verify procfs mount at %s", procRoot)
	}
	return nil
}
