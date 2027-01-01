// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//nolint:revive // package name follows the directory import path used across the codebase.
package os

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/process"
)

// This file implements tracking of processes stuck in uninterruptible sleep
// (Linux "D" state, surfaced by gopsutil as "blocked") for LEP-6029.
//
// # What D-state is
//
// A D-state task is waiting inside a kernel syscall -- usually I/O (disk,
// NFS, device-mapper) or a device driver (e.g., an NVIDIA UVM ioctl) -- and
// the kernel does not deliver signals to it until that wait completes. Even
// SIGKILL is only queued, so a D-state process cannot be killed, stopped, or
// restarted from user space; it exits only when the kernel wait finishes or
// the machine reboots.
//
// # Why it happens, and when it is fine to ignore
//
// Not every D-state process is bad. Most blocking disk I/O (reads, writes,
// page faults hitting storage) passes through D briefly, so catching a
// healthy process in D for a few milliseconds or seconds is normal, especially under I/O load. Such
// transient waits must not change node health: this is why flagging requires
// a persistence threshold of consecutive one-minute checks rather than a
// single observation. Validation on healthy production GPU nodes
// (2026-08-12, two iad nodes, 2,305 processes enumerated, plus a 30x10s
// sampling window) found zero D-state processes, so the default threshold
// has wide margin against false flags on this fleet.
//
// # When it is NOT fine to ignore
//
// A process that stays in D for minutes means its kernel wait is not
// completing: a wedged driver, a suspended device, a dead NFS server, or
// failing hardware. Because SIGKILL cannot clear it, the stuck task wedges
// whatever sits behind it. The LEP-6029 incident had nvidia-smi in D blocking
// a kubelet package-upgrade script. The 2026-08-12 dev01 validation
// reproduced the same wedge class deterministically (dd on a suspended
// device-mapper device, wchan folio_wait_bit_common): the task stayed in D
// for >=6 minutes, containerd could not SIGKILL it during teardown, and the
// pod kept reporting "Running" while dead -- the stale-status trap from
// LEP-5812.
//
// # What D-state does not tell you
//
// D-state says "a kernel wait is stuck"; it does not say the GPU is at
// fault. A dd waiting on a suspended dm device and an nvidia-smi waiting on a
// wedged driver show the same D state letter in /proc/<pid>/stat (both
// become process.Blocked in gopsutil). That is why escalation is name-gated
// (see threshold.go): every persistent D-state process degrades the
// component, but only names matching the escalation regexes (default ^nvidia
// on GPU machines) mark it unhealthy with a reboot suggestion, and repeated
// reboots without recovery escalate to hardware inspection.
//
// Design constraints validated against production clusters (2026-08-12):
//   - Detection reuses the existing per-minute CountProcessesByStatus scan; no
//     additional process enumeration, no external commands (nvidia-smi, NVML).
//   - Healthy GPU nodes showed zero D-state processes; a real D-state process
//     persists for minutes, so a persistence threshold of consecutive checks
//     (not a single observation) is required to avoid false flags.
//   - A tracked PID that is absent from a single check (PID churn between
//     enumeration and metadata reads, transient /proc read errors) must not
//     reset its persistence counter.
//   - Diagnostic payloads must be bounded and must not contain environment
//     variables or unbounded command lines.
//
// The configurable thresholds (persistence, process-name regexes) live in
// threshold.go, following the gpu-counts threshold pattern.

const (
	// blockedProcessAbsenceGrace is the number of consecutive checks a tracked
	// process may be missing (PID reuse/churn, transient /proc read errors)
	// before it is dropped from tracking. One missed check neither extends nor
	// resets the persistence counter.
	blockedProcessAbsenceGrace = 1

	// maxBlockedProcessesOutput bounds the number of persistent blocked
	// processes persisted in the check result payload.
	maxBlockedProcessesOutput = 20

	// checkInterval is the cadence the persistence threshold is calibrated
	// against: Start runs Check once per minute. The duration gate in update
	// makes the ticket's "five consecutive ONE-MINUTE checks" robust to
	// out-of-band Check() invocations (/v1/components/trigger-check, session
	// triggerComponent call comp.Check() directly, ungated): without it, a
	// burst of manual triggers would inflate consecutiveChecks within seconds
	// and flag a seconds-old D-state process as persistent.
	checkInterval = time.Minute

	// DefaultBlockedProcessRebootThreshold is the number of reboot events (with
	// no recovery in between) after which a persistent blocked-process
	// condition escalates from reboot suggestion to hardware inspection.
	// Kept at parity with the XID component's DefaultRebootThreshold
	// (components/accelerator/nvidia/xid).
	DefaultBlockedProcessRebootThreshold = 2
)

// BlockedProcess describes one process observed in uninterruptible sleep.
type BlockedProcess struct {
	// PID is the process ID.
	PID int32 `json:"pid"`
	// Name is the process name (Linux comm, truncated to 15 chars by the kernel).
	Name string `json:"name"`
	// FirstSeenUnixSeconds is when the process was first observed blocked.
	FirstSeenUnixSeconds int64 `json:"first_seen_unix_seconds"`
	// LastSeenUnixSeconds is when the process was most recently observed blocked.
	LastSeenUnixSeconds int64 `json:"last_seen_unix_seconds"`
	// BlockedSeconds is the observed blocked duration (last seen - first seen).
	BlockedSeconds int64 `json:"blocked_seconds"`
	// ConsecutiveChecks is the number of consecutive checks the process was blocked.
	ConsecutiveChecks int `json:"consecutive_checks"`
}

// BlockedProcesses summarizes the blocked-process state of one check.
type BlockedProcesses struct {
	// CurrentCount is the number of processes blocked at this check.
	CurrentCount int `json:"current_count"`
	// PersistentCount is the number of processes that met the persistence
	// threshold (may exceed len(Persistent) when the output is capped).
	PersistentCount int `json:"persistent_count"`
	// Persistent is the bounded list of persistent blocked processes.
	Persistent []BlockedProcess `json:"persistent,omitempty"`
}

type blockedProcessEntry struct {
	name              string
	firstSeen         time.Time
	lastSeen          time.Time
	consecutiveChecks int
	absentChecks      int
}

// blockedProcessTracker tracks blocked PIDs across checks.
type blockedProcessTracker struct {
	mu      sync.Mutex
	entries map[int32]*blockedProcessEntry
}

func newBlockedProcessTracker() *blockedProcessTracker {
	return &blockedProcessTracker{
		entries: make(map[int32]*blockedProcessEntry),
	}
}

// logBlockedProcessTransitions writes clear audit log lines for D-state
// processes whose names match the escalation regexes:
//   - first seen: the moment a matching process is observed in D-state. Nodes
//     can wedge within minutes of a persistent D-state process appearing
//     (LEP-6029 canary validation, 2026-08-13 — canary-1's kubelet froze
//     BEFORE the 5-check threshold fired), potentially before the
//     persistence-stage alarm; the first-seen log preserves the early
//     timeline in gpud.log.
//   - cleared: when a matching process leaves D-state (recovered, before or
//     after flagging).
//
// The persistence-stage alarm itself is logged separately (Warnw with the
// suggested repair action) in evaluateBlockedProcesses.
func logBlockedProcessTransitions(upd blockedProcessUpdate, thresholds BlockedProcessThresholds) {
	for _, bp := range upd.firstSeen {
		if thresholds.MatchesName(bp.Name) {
			log.Logger.Infow("found process in D-state (uninterruptible sleep) matching escalation rules; tracking its persistence",
				"pid", bp.PID, "name", bp.Name, "regexes", strings.Join(thresholds.NameRegexes, ","))
		}
	}
	for _, bp := range upd.cleared {
		if thresholds.MatchesName(bp.Name) {
			log.Logger.Infow("D-state process matching escalation rules cleared",
				"pid", bp.PID, "name", bp.Name,
				"blockedSeconds", bp.BlockedSeconds, "consecutiveChecks", bp.ConsecutiveChecks)
		}
	}
}

// reset drops all tracked processes, e.g. when an operator marks the
// component healthy: a process still blocked must re-earn the persistence
// threshold before being flagged again.
func (t *blockedProcessTracker) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries = make(map[int32]*blockedProcessEntry)
}

// blockedProcessUpdate is the result of one tracker update.
type blockedProcessUpdate struct {
	// persistentCount is the number of tracked processes that met the
	// persistence threshold (may exceed len(persistent) when the output is
	// capped).
	persistentCount int
	// persistent is the bounded list of persistent blocked processes.
	persistent []BlockedProcess
	// firstSeen lists processes observed blocked for the first time in this
	// update. The component logs these at info level when their names match
	// the escalation regexes: fast-wedging nodes can freeze before the
	// persistence threshold is met, so the first-seen log is the earliest
	// forensic trace in gpud.log.
	firstSeen []BlockedProcess
	// cleared lists processes dropped from tracking in this update (absent
	// beyond the grace window — recovered). The component logs these at info
	// level when their names match the escalation regexes.
	cleared []BlockedProcess
}

// update ingests the currently blocked processes observed at "now" and returns
// the update summary: persistent processes (consecutive checks >= threshold
// AND wall time >= (threshold-1) check intervals), plus the first-seen and
// cleared transitions for audit logging.
//
// Tolerates processes disappearing between enumeration and metadata reads:
// a process absent for at most blockedProcessAbsenceGrace consecutive checks is
// kept (its persistence counter is preserved, not extended); longer absence
// drops the entry (recovered).
func (t *blockedProcessTracker) update(now time.Time, blocked []process.ProcessStatus, persistenceThreshold int) blockedProcessUpdate {
	t.mu.Lock()
	defer t.mu.Unlock()

	if persistenceThreshold <= 0 {
		persistenceThreshold = DefaultBlockedProcessPersistenceThreshold
	}

	seen := make(map[int32]struct{}, len(blocked))
	var firstSeen []BlockedProcess
	for _, p := range blocked {
		if p == nil {
			continue
		}
		pid := p.PID()
		seen[pid] = struct{}{}

		name, err := p.Name()
		if err != nil {
			log.Logger.Warnw("failed to read blocked process name", "pid", pid, "error", err)
			name = ""
		}

		e, ok := t.entries[pid]
		if !ok {
			t.entries[pid] = &blockedProcessEntry{
				name:              name,
				firstSeen:         now,
				lastSeen:          now,
				consecutiveChecks: 1,
			}
			firstSeen = append(firstSeen, BlockedProcess{
				PID:                  pid,
				Name:                 name,
				FirstSeenUnixSeconds: now.Unix(),
				LastSeenUnixSeconds:  now.Unix(),
				ConsecutiveChecks:    1,
			})
			continue
		}
		if name != "" {
			e.name = name
		}
		e.lastSeen = now
		e.consecutiveChecks++
		e.absentChecks = 0
	}

	var cleared []BlockedProcess
	for pid, e := range t.entries {
		if _, ok := seen[pid]; ok {
			continue
		}
		e.absentChecks++
		if e.absentChecks > blockedProcessAbsenceGrace {
			cleared = append(cleared, BlockedProcess{
				PID:                  pid,
				Name:                 e.name,
				FirstSeenUnixSeconds: e.firstSeen.Unix(),
				LastSeenUnixSeconds:  e.lastSeen.Unix(),
				BlockedSeconds:       int64(e.lastSeen.Sub(e.firstSeen).Seconds()),
				ConsecutiveChecks:    e.consecutiveChecks,
			})
			delete(t.entries, pid)
		}
	}

	persistentCount := 0
	persistent := make([]BlockedProcess, 0)
	// A process must persist for at least (threshold-1) check intervals in
	// wall time, in addition to the consecutive-check count. At the normal
	// one-minute cadence the two gates coincide (5 checks span 4 minutes);
	// the duration gate only binds when Check is invoked faster than that.
	minDuration := time.Duration(persistenceThreshold-1) * checkInterval
	for pid, e := range t.entries {
		if e.consecutiveChecks < persistenceThreshold {
			continue
		}
		if now.Sub(e.firstSeen) < minDuration {
			continue
		}
		persistentCount++
		persistent = append(persistent, BlockedProcess{
			PID:                  pid,
			Name:                 e.name,
			FirstSeenUnixSeconds: e.firstSeen.Unix(),
			LastSeenUnixSeconds:  e.lastSeen.Unix(),
			BlockedSeconds:       int64(e.lastSeen.Sub(e.firstSeen).Seconds()),
			ConsecutiveChecks:    e.consecutiveChecks,
		})
	}

	sort.Slice(persistent, func(i, j int) bool {
		if persistent[i].FirstSeenUnixSeconds == persistent[j].FirstSeenUnixSeconds {
			return persistent[i].PID < persistent[j].PID
		}
		return persistent[i].FirstSeenUnixSeconds < persistent[j].FirstSeenUnixSeconds
	})

	if len(persistent) > maxBlockedProcessesOutput {
		persistent = persistent[:maxBlockedProcessesOutput]
	}

	return blockedProcessUpdate{
		persistentCount: persistentCount,
		persistent:      persistent,
		firstSeen:       firstSeen,
		cleared:         cleared,
	}
}
