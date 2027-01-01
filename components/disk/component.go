// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package disk tracks the disk usage of all the mount points specified in the configuration.
package disk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	humanize "github.com/dustin/go-humanize"
	"github.com/olekukonko/tablewriter"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/components/nfs"
	"github.com/leptonai/gpud/pkg/disk"
	"github.com/leptonai/gpud/pkg/eventstore"
	pkgfile "github.com/leptonai/gpud/pkg/file"
	pkghost "github.com/leptonai/gpud/pkg/host"
	"github.com/leptonai/gpud/pkg/kmsg"
	"github.com/leptonai/gpud/pkg/log"
	pkgnfschecker "github.com/leptonai/gpud/pkg/nfs-checker"
)

// Name is the ID of the disk component.
const Name = "disk"

var _ components.Component = &component{}

type kmsgSyncerCloser interface {
	Close()
}

type component struct {
	ctx    context.Context
	cancel context.CancelFunc

	retryInterval time.Duration

	getTimeNowFunc func() time.Time

	getGroupConfigsFunc func() pkgnfschecker.Configs

	getBlockDevicesFunc func(ctx context.Context) (disk.BlockDevices, error)

	getExt4PartitionsFunc func(ctx context.Context) (disk.Partitions, error)
	getNFSPartitionsFunc  func(ctx context.Context) (disk.Partitions, error)

	findMntFunc func(ctx context.Context, target string) (*disk.FindMntOutput, error)

	// Function field for testable file operations
	statWithTimeoutFunc func(ctx context.Context, path string) (os.FileInfo, error)

	mountPointsToTrackUsage map[string]struct{}

	// freeSpaceThresholdBytesDegraded is the threshold for the free space in bytes
	// when the system is considered degraded.
	// Default is 500MB.
	freeSpaceThresholdBytesDegraded uint64

	// freeSpaceThresholdPercent is the threshold for free space as a percentage
	// of total space. When free space falls below this percentage on the root
	// partition, a warning is logged. This mirrors Kubernetes' nodefs.available
	// threshold for DiskPressure detection.
	// Default is 10% (matches Kubernetes default).
	freeSpaceThresholdPercent float64

	rebootEventStore pkghost.RebootEventStore
	eventBucket      eventstore.Bucket
	kmsgSyncer       kmsgSyncerCloser

	nfsStatTimeoutMu     sync.Mutex
	nfsStatTimeoutCounts map[string]int
	nfsStatIdentities    map[string]string

	// lookbackPeriod defines how far back to query historical reboot and disk failure events
	// when evaluating suggested repair actions. Default is 14 days.
	lookbackPeriod time.Duration

	lastMu          sync.RWMutex
	lastCheckResult *checkResult
}

const (
	defaultRetryInterval  = 5 * time.Second
	defaultLookbackPeriod = 14 * 24 * time.Hour // 14 days

	defaultFreeSpaceThresholdBytesDegraded = 500 * 1024 * 1024 // 500 MB

	// defaultFreeSpaceThresholdPercent mirrors Kubernetes' default nodefs.available
	// hard eviction threshold. When free space on the root partition falls below
	// this percentage, kubelet reports DiskPressure and may evict pods.
	// ref. https://kubernetes.io/docs/concepts/scheduling-eviction/node-pressure-eviction/
	defaultFreeSpaceThresholdPercent = 10.0 // 10%

	getBlockDevicesTimeout = 10 * time.Second
	getPartitionsTimeout   = 10 * time.Second

	nfsStatTimeoutConsecutiveThreshold = 5
)

// New creates a disk component.
func New(gpudInstance *components.GPUdInstance) (components.Component, error) {
	return newComponent(gpudInstance, runtime.GOOS, os.Geteuid(), gpudInstance.NewKernelSyncer)
}

func newComponent(
	gpudInstance *components.GPUdInstance,
	goos string,
	euid int,
	newKmsgSyncerFunc func(ctx context.Context, matchFunc kmsg.MatchFunc, eventBucket eventstore.Bucket, opts ...kmsg.OpOption) (*kmsg.Syncer, error),
) (components.Component, error) {
	if newKmsgSyncerFunc == nil {
		newKmsgSyncerFunc = gpudInstance.NewKernelSyncer
	}

	cctx, ccancel := context.WithCancel(gpudInstance.RootCtx)
	nfsUsage := &disk.NFSUsageCollector{}
	c := &component{
		ctx:    cctx,
		cancel: ccancel,

		retryInterval: defaultRetryInterval,

		getTimeNowFunc: func() time.Time {
			return time.Now().UTC()
		},

		getGroupConfigsFunc: nfs.GetDefaultConfigs,

		rebootEventStore: gpudInstance.RebootEventStore,
		lookbackPeriod:   defaultLookbackPeriod,

		getExt4PartitionsFunc: func(ctx context.Context) (disk.Partitions, error) {
			timeoutCtx, cancel := context.WithTimeout(ctx, getPartitionsTimeout)
			defer cancel()
			// WithBlockdevUsageCommand is empty by default (legacy gopsutil + statfs
			// path); when configured it runs the override (e.g. nsenter df) so usage
			// is read from the host mount namespace. The getPartitionsTimeout context
			// bounds the command, so a hung filesystem cannot block indefinitely.
			return disk.GetPartitions(timeoutCtx, disk.WithFstypeName("ext4"), disk.WithMountPoint(disk.DefaultMountPointFunc), disk.WithBlockdevUsageCommand(gpudInstance.BlockdevUsageCommands))
		},
		getNFSPartitionsFunc: func(ctx context.Context) (disk.Partitions, error) {
			timeoutCtx, cancel := context.WithTimeout(ctx, getPartitionsTimeout)
			defer cancel()
			mounts, err := disk.GetMounts(timeoutCtx, disk.WithFstype(disk.DefaultNFSFsTypeFunc), disk.WithMountPoint(disk.DefaultMountPointFunc), disk.WithFindmntCommand(gpudInstance.FindmntCommands))
			if err != nil {
				return nil, err
			}
			parts := nfsUsage.Collect(timeoutCtx, mounts, gpudInstance.BlockdevUsageCommands)
			if ctx.Err() != nil {
				return parts, ctx.Err()
			}
			// Publish successful mounts even when another mount times out. The cache
			// retains failed mounts' old samples without refreshing their timestamps.
			disk.PublishNFSUsage(gpudInstance.BlockdevUsageCommands, parts)
			return parts, nil
		},

		// findMntFunc defaults to the legacy in-namespace findmnt when
		// FindmntCommands is empty (FindMntWithCommand(ctx, target, "") == FindMnt),
		// and runs the override (e.g. nsenter findmnt) when configured.
		findMntFunc: func(ctx context.Context, target string) (*disk.FindMntOutput, error) {
			return disk.FindMntWithCommand(ctx, target, gpudInstance.FindmntCommands)
		},

		// Initialize file operation function field with real implementation
		statWithTimeoutFunc: pkgfile.StatWithTimeout,

		freeSpaceThresholdBytesDegraded: defaultFreeSpaceThresholdBytesDegraded,
		freeSpaceThresholdPercent:       defaultFreeSpaceThresholdPercent,

		nfsStatTimeoutCounts: make(map[string]int),
	}

	if goos == "linux" {
		// relies on "lsblk" command
		c.getBlockDevicesFunc = func(ctx context.Context) (disk.BlockDevices, error) {
			timeoutCtx, cancel := context.WithTimeout(ctx, getBlockDevicesTimeout)
			defer cancel()
			// WithLsblkCommand/WithFindmntCommand are empty by default (legacy
			// in-namespace lsblk + findmnt back-fill); when configured they run the
			// overrides (e.g. nsenter lsblk/findmnt) so block devices and fstypes
			// are read from the host mount namespace.
			return disk.GetBlockDevicesWithLsblk(
				timeoutCtx,
				disk.WithFstype(disk.DefaultFsTypeFunc),
				disk.WithDeviceType(disk.DefaultDeviceTypeFunc),
				disk.WithMountPoint(disk.DefaultMountPointFunc),
				disk.WithLsblkCommand(gpudInstance.LsblkCommands),
				disk.WithFindmntCommand(gpudInstance.FindmntCommands),
			)
		}
	}

	muntPointsToTrackUsage := make(map[string]struct{})
	for _, mp := range gpudInstance.MountPoints {
		muntPointsToTrackUsage[mp] = struct{}{}
	}
	for _, mt := range gpudInstance.MountTargets {
		muntPointsToTrackUsage[mt] = struct{}{}
	}
	c.mountPointsToTrackUsage = muntPointsToTrackUsage

	if gpudInstance.EventStore != nil {
		var err error
		c.eventBucket, err = gpudInstance.EventStore.Bucket(Name)
		if err != nil {
			ccancel()
			return nil, err
		}

		if euid == 0 {
			c.kmsgSyncer, err = newKmsgSyncerFunc(
				cctx,
				Match,
				c.eventBucket,
				// Disk kmsg errors can burst during transient I/O issues; coalesce within 5 minutes to reduce event noise.
				kmsg.WithCacheKeyTruncateSeconds(300),
			)
			if err != nil {
				c.eventBucket.Close()
				ccancel()
				return nil, err
			}
		}
	}

	return c, nil
}

func (c *component) Name() string { return Name }

func (c *component) Tags() []string {
	return []string{
		Name,
	}
}

func (c *component) IsSupported() bool {
	return true
}

func (c *component) Start() error {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()

		for {
			_ = c.Check()

			select {
			case <-c.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return nil
}

func (c *component) LastHealthStates() apiv1.HealthStates {
	c.lastMu.RLock()
	lastCheckResult := c.lastCheckResult
	c.lastMu.RUnlock()
	return lastCheckResult.HealthStates()
}

func (c *component) Events(ctx context.Context, since time.Time) (apiv1.Events, error) {
	if c.eventBucket == nil {
		return nil, nil
	}
	evs, err := c.eventBucket.Get(ctx, since)
	if err != nil {
		return nil, err
	}
	return evs.Events(), nil
}

func (c *component) Close() error {
	log.Logger.Debugw("closing component")

	c.cancel()

	if c.kmsgSyncer != nil {
		c.kmsgSyncer.Close()
	}
	if c.eventBucket != nil {
		c.eventBucket.Close()
	}

	return nil
}

func (c *component) Check() components.CheckResult {
	log.Logger.Infow("checking disk")

	cr := &checkResult{
		ts: c.getTimeNowFunc(),

		health: apiv1.HealthStateTypeHealthy,
		reason: "ok",
	}
	defer func() {
		c.lastMu.Lock()
		c.lastCheckResult = cr
		c.lastMu.Unlock()
	}()

	// Check for disk failure events from kmsg (only if event store is available)
	if c.eventBucket != nil {
		// Query recent events to check for disk failures
		recentEvents, err := c.eventBucket.Get(c.ctx, cr.ts.Add(-c.lookbackPeriod))
		if err != nil {
			cr.err = err
			cr.health = apiv1.HealthStateTypeUnhealthy
			cr.reason = "failed to get recent events"
			log.Logger.Warnw(cr.reason, "error", cr.err)
			return cr
		}

		// Filter recent events to only include the hardware-related disk failure events
		// Group events by type for individual evaluation
		raidFailureEvents := make(eventstore.Events, 0)
		fsReadOnlyEvents := make(eventstore.Events, 0)
		nvmePathFailureEvents := make(eventstore.Events, 0)
		nvmeTimeoutEvents := make(eventstore.Events, 0)
		nvmeDeviceDisabledEvents := make(eventstore.Events, 0)
		beyondEndOfDeviceEvents := make(eventstore.Events, 0)
		bufferIOErrorEvents := make(eventstore.Events, 0)
		superblockWriteErrorEvents := make(eventstore.Events, 0)
		failureReasons := make(map[string]string)
		for _, ev := range recentEvents {
			switch ev.Name {
			case eventRAIDArrayFailure:
				raidFailureEvents = append(raidFailureEvents, ev)
				cr.health = apiv1.HealthStateTypeUnhealthy
				failureReasons[eventRAIDArrayFailure] = messageRAIDArrayFailure

			case eventFilesystemReadOnly:
				fsReadOnlyEvents = append(fsReadOnlyEvents, ev)
				cr.health = apiv1.HealthStateTypeUnhealthy
				failureReasons[eventFilesystemReadOnly] = messageFilesystemReadOnly

			case eventNVMePathFailure:
				nvmePathFailureEvents = append(nvmePathFailureEvents, ev)
				cr.health = apiv1.HealthStateTypeUnhealthy
				failureReasons[eventNVMePathFailure] = messageNVMePathFailure

			case eventNVMeTimeout:
				nvmeTimeoutEvents = append(nvmeTimeoutEvents, ev)
				cr.health = apiv1.HealthStateTypeUnhealthy
				failureReasons[eventNVMeTimeout] = messageNVMeTimeout

			case eventNVMeDeviceDisabled:
				nvmeDeviceDisabledEvents = append(nvmeDeviceDisabledEvents, ev)
				cr.health = apiv1.HealthStateTypeUnhealthy
				failureReasons[eventNVMeDeviceDisabled] = messageNVMeDeviceDisabled

			case eventBeyondEndOfDevice:
				beyondEndOfDeviceEvents = append(beyondEndOfDeviceEvents, ev)
				cr.health = apiv1.HealthStateTypeUnhealthy
				failureReasons[eventBeyondEndOfDevice] = messageBeyondEndOfDevice

			case eventBufferIOError:
				bufferIOErrorEvents = append(bufferIOErrorEvents, ev)
				cr.health = apiv1.HealthStateTypeUnhealthy
				failureReasons[eventBufferIOError] = messageBufferIOError

			case eventSuperblockWriteError:
				superblockWriteErrorEvents = append(superblockWriteErrorEvents, ev)
				cr.health = apiv1.HealthStateTypeUnhealthy
				failureReasons[eventSuperblockWriteError] = messageSuperblockWriteError
			}
		}

		// Evaluate suggested actions for each event type
		// this remains null if no failures are detected
		// especially the case where no failure after reboot is detected
		var allSuggestedActions []*apiv1.SuggestedActions

		// If we found disk failures, evaluate suggested actions for each type
		hasFailures := len(raidFailureEvents) > 0 ||
			len(fsReadOnlyEvents) > 0 ||
			len(nvmePathFailureEvents) > 0 ||
			len(nvmeTimeoutEvents) > 0 ||
			len(nvmeDeviceDisabledEvents) > 0 ||
			len(beyondEndOfDeviceEvents) > 0 ||
			len(bufferIOErrorEvents) > 0 ||
			len(superblockWriteErrorEvents) > 0
		var rebootEvents eventstore.Events
		canSuggestRepair := hasFailures && c.rebootEventStore != nil
		if canSuggestRepair {
			rebootEvents, err = c.rebootEventStore.GetRebootEvents(c.ctx, cr.ts.Add(-c.lookbackPeriod))
			if err != nil {
				canSuggestRepair = false
				cr.err = err
				cr.reason = "failed to get reboot events"
				log.Logger.Warnw(cr.reason, "error", cr.err)
			}
		}
		if canSuggestRepair {
			// Process RAID failure events
			if len(raidFailureEvents) > 0 {
				suggestedActions := eventstore.EvaluateSuggestedActions(rebootEvents, raidFailureEvents, 2)
				if suggestedActions != nil {
					allSuggestedActions = append(allSuggestedActions, suggestedActions)
				} else {
					// e.g., failure -> reboot -> no failure
					delete(failureReasons, eventRAIDArrayFailure)
				}
			}

			// Process filesystem read-only events
			if len(fsReadOnlyEvents) > 0 {
				suggestedActions := eventstore.EvaluateSuggestedActions(rebootEvents, fsReadOnlyEvents, 2)
				if suggestedActions != nil {
					allSuggestedActions = append(allSuggestedActions, suggestedActions)
				} else {
					// e.g., failure -> reboot -> no failure
					delete(failureReasons, eventFilesystemReadOnly)
				}
			}

			// Process NVMe path failure events
			if len(nvmePathFailureEvents) > 0 {
				suggestedActions := eventstore.EvaluateSuggestedActions(rebootEvents, nvmePathFailureEvents, 2)
				if suggestedActions != nil {
					allSuggestedActions = append(allSuggestedActions, suggestedActions)
				} else {
					// e.g., failure -> reboot -> no failure
					delete(failureReasons, eventNVMePathFailure)
				}
			}

			// Process NVME controller timeout events
			if len(nvmeTimeoutEvents) > 0 {
				suggestedActions := eventstore.EvaluateSuggestedActions(rebootEvents, nvmeTimeoutEvents, 2)
				if suggestedActions != nil {
					allSuggestedActions = append(allSuggestedActions, suggestedActions)
				} else {
					// e.g., failure -> reboot -> no failure
					delete(failureReasons, eventNVMeTimeout)
				}
			}

			// Process NVME device disabled events
			if len(nvmeDeviceDisabledEvents) > 0 {
				suggestedActions := eventstore.EvaluateSuggestedActions(rebootEvents, nvmeDeviceDisabledEvents, 2)
				if suggestedActions != nil {
					allSuggestedActions = append(allSuggestedActions, suggestedActions)
				} else {
					// e.g., failure -> reboot -> no failure
					delete(failureReasons, eventNVMeDeviceDisabled)
				}
			}

			// Process I/O beyond device boundaries events
			if len(beyondEndOfDeviceEvents) > 0 {
				suggestedActions := eventstore.EvaluateSuggestedActions(rebootEvents, beyondEndOfDeviceEvents, 2)
				if suggestedActions != nil {
					allSuggestedActions = append(allSuggestedActions, suggestedActions)
				} else {
					// e.g., failure -> reboot -> no failure
					delete(failureReasons, eventBeyondEndOfDevice)
				}
			}

			// Process buffer I/O error events
			if len(bufferIOErrorEvents) > 0 {
				suggestedActions := eventstore.EvaluateSuggestedActions(rebootEvents, bufferIOErrorEvents, 2)
				if suggestedActions != nil {
					allSuggestedActions = append(allSuggestedActions, suggestedActions)
				} else {
					// e.g., failure -> reboot -> no failure
					delete(failureReasons, eventBufferIOError)
				}
			}

			// Process superblock write error events
			if len(superblockWriteErrorEvents) > 0 {
				suggestedActions := eventstore.EvaluateSuggestedActions(rebootEvents, superblockWriteErrorEvents, 2)
				if suggestedActions != nil {
					allSuggestedActions = append(allSuggestedActions, suggestedActions)
				} else {
					// e.g., failure -> reboot -> no failure
					delete(failureReasons, eventSuperblockWriteError)
				}
			}

			// Aggregate suggested actions with HW_INSPECTION priority
			cr.suggestedActions = eventstore.AggregateSuggestedActions(allSuggestedActions)
		}

		// Append failure reasons to existing reason if any failures were detected
		if len(failureReasons) > 0 {
			// reset since it's not healhty, not "ok" anymore
			if cr.reason == "ok" {
				cr.reason = ""
			}

			// Sort the keys lexicographically
			var sortedReasons []string
			for _, reason := range failureReasons {
				sortedReasons = append(sortedReasons, reason)
			}
			sort.Strings(sortedReasons)

			newReason := strings.Join(sortedReasons, ", ")
			if cr.reason != "" {
				cr.reason += "; " + newReason
			} else {
				cr.reason = newReason
			}
		} else if hasFailures {
			// If we had failures initially but all were resolved after reboot,
			// reset the health state back to healthy
			cr.health = apiv1.HealthStateTypeHealthy
		}
	}

	if c.getBlockDevicesFunc != nil {
		if !c.fetchBlockDevices(cr) {
			return cr
		}
	}
	if !c.fetchExt4Partitions(cr) {
		return cr
	}

	// Check if NFS configs are set before attempting to fetch NFS partitions
	groupConfigs := c.getGroupConfigsFunc()
	if len(groupConfigs) == 0 {
		log.Logger.Infow("skipping NFS partitions check as no NFS configs are set")
		cr.NFSPartitions = disk.Partitions{}
	} else if !c.fetchNFSPartitions(cr) {
		return cr
	}

	devToUsage := make(map[string]disk.Usage)
	for _, p := range cr.ExtPartitions {
		usage := p.Usage
		if usage == nil {
			log.Logger.Warnw("no usage found for mount point", "mount_point", p.MountPoint)
			continue
		}

		devToUsage[p.Device] = *usage

		if _, ok := c.mountPointsToTrackUsage[p.MountPoint]; !ok {
			continue
		}

		metricTotalBytes.With(prometheus.Labels{"mount_point": p.MountPoint}).Set(float64(usage.TotalBytes))
		metricFreeBytes.With(prometheus.Labels{"mount_point": p.MountPoint}).Set(float64(usage.FreeBytes))
		metricUsedBytes.With(prometheus.Labels{"mount_point": p.MountPoint}).Set(float64(usage.UsedBytes))
	}

	for _, p := range cr.NFSPartitions {
		usage := p.Usage
		if usage == nil {
			log.Logger.Warnw("no usage found for mount point", "mount_point", p.MountPoint)
			continue
		}

		devToUsage[p.Device] = *usage

		if _, ok := c.mountPointsToTrackUsage[p.MountPoint]; !ok {
			continue
		}

		metricTotalBytes.With(prometheus.Labels{"mount_point": p.MountPoint}).Set(float64(usage.TotalBytes))
		metricFreeBytes.With(prometheus.Labels{"mount_point": p.MountPoint}).Set(float64(usage.FreeBytes))
		metricUsedBytes.With(prometheus.Labels{"mount_point": p.MountPoint}).Set(float64(usage.UsedBytes))
	}

	for target := range c.mountPointsToTrackUsage {
		if nfsUsage, matched := nfsMountTargetUsage(target, cr.NFSPartitions); matched {
			if nfsUsage != nil {
				if cr.MountTargetUsages == nil {
					cr.MountTargetUsages = make(map[string]disk.FindMntOutput)
				}
				cr.MountTargetUsages[target] = *nfsUsage
			}
			continue
		}
		timeoutCtx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
		_, err := c.statWithTimeoutFunc(timeoutCtx, target)
		cancel()
		if err != nil {
			if os.IsNotExist(err) {
				log.Logger.Debugw("mount target does not exist", "target", target)
				continue
			}

			if errors.Is(err, context.DeadlineExceeded) {
				log.Logger.Warnw("stat operation timed out for mount target, may indicate unresponsive filesystem", "target", target, "error", err)
			} else {
				log.Logger.Errorw("failed to check mount target", "target", target, "error", err)
			}
			continue
		}

		// in case the command is flaky with unknown characters
		// e.g.,
		// "unexpected end of JSON input"
		prevFailed := false
		findMntSucceeded := false
		for attempt := range 5 {
			cctx, ccancel := context.WithTimeout(c.ctx, time.Minute)
			mntOut, err := c.findMntFunc(cctx, target)
			ccancel()
			if err != nil {
				// findmnt is occasionally flaky and returns empty output, which
				// parses as "unexpected end of JSON input". This is transient, so
				// warn and retry; only a fully-exhausted retry budget (handled
				// after the loop) is a real error.
				log.Logger.Warnw("failed to find mnt, will retry", "target", target, "attempt", attempt+1, "error", err)

				select {
				case <-c.ctx.Done():
					cr.health = apiv1.HealthStateTypeUnhealthy
					cr.err = c.ctx.Err()
					return cr
				case <-time.After(c.retryInterval):
				}

				prevFailed = true
				continue
			}

			if cr.MountTargetUsages == nil {
				cr.MountTargetUsages = make(map[string]disk.FindMntOutput)
			}
			cr.MountTargetUsages[target] = *mntOut
			if prevFailed {
				log.Logger.Infow("successfully ran findmnt after retries", "target", target)
			}
			findMntSucceeded = true
			break
		}
		if !findMntSucceeded {
			log.Logger.Errorw("failed to find mnt after retries", "target", target)
		}
	}

	if len(cr.BlockDevices) > 0 {
		if len(cr.ExtPartitions) > 0 {
			cr.DeviceUsages = cr.BlockDevices.GetDeviceUsages(cr.ExtPartitions)
		}

		if len(cr.NFSPartitions) > 0 {
			for _, p := range cr.NFSPartitions {
				usage := p.Usage
				if usage == nil {
					log.Logger.Warnw("no usage found for mount point", "mount_point", p.MountPoint)
					continue
				}

				cr.DeviceUsages = append(cr.DeviceUsages, disk.DeviceUsage{
					DeviceName: p.Device,
					MountPoint: p.MountPoint,
					TotalBytes: usage.TotalBytes,
					FreeBytes:  usage.FreeBytes,
					UsedBytes:  usage.UsedBytes,
				})
			}
		}
	}

	var degradedPartitionsDueToThresholdExceeded []string
	for _, p := range cr.ExtPartitions {
		if p.Usage == nil || p.Usage.TotalBytes == 0 {
			continue
		}

		// for now, we ONLY check the root partition
		if p.MountPoint != "/" {
			log.Logger.Debugw("skipping non-root ext4 partition", "mount_point", p.MountPoint, "free_bytes", p.Usage.FreeBytes, "threshold", c.freeSpaceThresholdBytesDegraded)
			continue
		}

		if p.Usage.FreeBytes < c.freeSpaceThresholdBytesDegraded {
			reason := fmt.Sprintf("ext4 partition %s: free space %s is below %s threshold (%s total)",
				p.MountPoint,
				humanize.IBytes(p.Usage.FreeBytes),
				humanize.IBytes(c.freeSpaceThresholdBytesDegraded),
				humanize.IBytes(p.Usage.TotalBytes))
			log.Logger.Warnw(reason, "device", p.Device)
			degradedPartitionsDueToThresholdExceeded = append(degradedPartitionsDueToThresholdExceeded, reason)
		}

		// Check percentage-based threshold (mirrors Kubernetes nodefs.available for DiskPressure)
		// This is logged as a warning but does not affect health state separately
		// ref. https://kubernetes.io/docs/concepts/scheduling-eviction/node-pressure-eviction/
		freePercent := (float64(p.Usage.FreeBytes) / float64(p.Usage.TotalBytes)) * 100.0
		if freePercent < c.freeSpaceThresholdPercent {
			log.Logger.Warnw("ext4 partition free space below kubernetes DiskPressure threshold (nodefs.available)",
				"mount_point", p.MountPoint,
				"device", p.Device,
				"free_percent", fmt.Sprintf("%.1f%%", freePercent),
				"threshold_percent", fmt.Sprintf("%.0f%%", c.freeSpaceThresholdPercent),
				"free_bytes", humanize.IBytes(p.Usage.FreeBytes),
				"total_bytes", humanize.IBytes(p.Usage.TotalBytes),
			)
		}
	}
	for _, p := range cr.NFSPartitions {
		if p.Usage == nil || p.Usage.TotalBytes == 0 {
			continue
		}

		if p.Usage.FreeBytes < c.freeSpaceThresholdBytesDegraded {
			reason := fmt.Sprintf("nfs partition %s: free space %s is below %s threshold (%s total)",
				p.MountPoint,
				humanize.IBytes(p.Usage.FreeBytes),
				humanize.IBytes(c.freeSpaceThresholdBytesDegraded),
				humanize.IBytes(p.Usage.TotalBytes))
			log.Logger.Debugw(reason, "device", p.Device)

			// NOTE: for now, we just skip
			// degradedPartitionsDueToThresholdExceeded = append(degradedPartitionsDueToThresholdExceeded, reason)
		}
	}

	if len(degradedPartitionsDueToThresholdExceeded) > 0 {
		// Only set to degraded if not already unhealthy
		if cr.health != apiv1.HealthStateTypeUnhealthy {
			cr.health = apiv1.HealthStateTypeDegraded
		}
		if cr.reason == "ok" {
			cr.reason = ""
		}
		if cr.reason != "" {
			cr.reason += "; "
		}
		cr.reason += strings.Join(degradedPartitionsDueToThresholdExceeded, "; ")
	}

	c.reconcileNFSStatFailures(cr.NFSPartitions)
	var statTimeoutMounts []string
	statErrors := make(map[string]string)
	for _, p := range cr.NFSPartitions {
		consecutive := c.recordNFSStatTimeout(p.MountPoint, p.StatTimedOut || p.StatError != "")
		if (p.StatTimedOut || p.StatError != "") && consecutive >= nfsStatTimeoutConsecutiveThreshold {
			statTimeoutMounts = append(statTimeoutMounts, p.MountPoint)
			statErrors[p.MountPoint] = p.StatError
		}
	}
	if len(statTimeoutMounts) > 0 {
		if cr.reason == "ok" {
			cr.reason = ""
		}
		if cr.reason != "" {
			cr.reason += "; "
		}

		var timeoutReasons []string
		for _, mountPoint := range statTimeoutMounts {
			if err := statErrors[mountPoint]; err != "" {
				timeoutReasons = append(timeoutReasons, fmt.Sprintf("%s stat failed continuously for %d checks: %s", mountPoint, nfsStatTimeoutConsecutiveThreshold, err))
				continue
			}
			timeoutReasons = append(timeoutReasons,
				fmt.Sprintf("%s stat timed out (possible connection issue) has failed continuously for %d checks", mountPoint, nfsStatTimeoutConsecutiveThreshold),
			)
		}
		cr.reason += strings.Join(timeoutReasons, "; ")

		if cr.health == apiv1.HealthStateTypeHealthy {
			cr.health = apiv1.HealthStateTypeDegraded
		}
	}

	log.Logger.Debugw(cr.reason, "extPartitions", len(cr.ExtPartitions), "nfsPartitions", len(cr.NFSPartitions), "blockDevices", len(cr.BlockDevices))

	return cr
}

func (c *component) fetchBlockDevices(cr *checkResult) bool {
	// in case the command is flaky with unknown characters
	// e.g.,
	// "unexpected end of JSON input"
	prevFailed := false
	for range 5 {
		blks, err := c.getBlockDevicesFunc(c.ctx) // "getBlockDevicesFunc" itself already sets its own timeout
		if err != nil {
			select {
			case <-c.ctx.Done():
				cr.health = apiv1.HealthStateTypeUnhealthy
				cr.err = c.ctx.Err()

				if cr.reason == "ok" {
					cr.reason = ""
				}
				if cr.reason != "" {
					cr.reason += "; "
				}
				cr.reason += "failed to get block devices -- took too long"

				log.Logger.Warnw("failed to get block devices -- took too long", "error", err)
				return false

			case <-time.After(c.retryInterval):
				log.Logger.Warnw("failed to get block devices -- retrying", "error", err)
			}

			prevFailed = true
			continue
		}

		cr.BlockDevices = blks.Flatten()
		if prevFailed {
			log.Logger.Infow("successfully got block devices after retries", "num_block_devices", len(cr.BlockDevices))
		}
		break
	}
	if len(cr.BlockDevices) == 0 {
		log.Logger.Warnw("no block device found -- something must be wrong with lsblk command")

		if cr.health == "" {
			cr.health = apiv1.HealthStateTypeHealthy
		}

		if cr.reason == "ok" {
			cr.reason = ""
		}
		if cr.reason != "" {
			cr.reason += "; "
		}
		cr.reason += "no block device found"

		return false
	}
	return true
}

func (c *component) fetchExt4Partitions(cr *checkResult) bool {
	// in case the command is flaky with unknown characters
	// e.g.,
	// "unexpected end of JSON input"
	prevFailed := false
	for range 5 {
		parts, err := c.getExt4PartitionsFunc(c.ctx) // "getExt4PartitionsFunc" itself already sets its own timeout
		if err != nil {
			select {
			case <-c.ctx.Done():
				cr.health = apiv1.HealthStateTypeUnhealthy
				cr.err = c.ctx.Err()

				if cr.reason == "ok" {
					cr.reason = ""
				}
				if cr.reason != "" {
					cr.reason += "; "
				}
				cr.reason += "failed to get ext4 partitions -- took too long"

				log.Logger.Warnw("failed to get ext4 partitions -- took too long", "error", err)
				return false

			case <-time.After(c.retryInterval):
				log.Logger.Warnw("failed to get ext4 partitions -- retrying", "error", err)
			}

			prevFailed = true
			continue
		}

		cr.ExtPartitions = parts
		if prevFailed {
			log.Logger.Infow("successfully got ext4 partitions after retries", "num_partitions", len(parts))
		}
		break
	}
	return true
}

func (c *component) fetchNFSPartitions(cr *checkResult) bool {
	parts, err := c.getNFSPartitionsFunc(c.ctx)
	cr.NFSPartitions = parts
	if err == nil {
		return true
	}
	// One collection per health check: retries must not masquerade as consecutive
	// checks, and inventory errors must never fall through as an empty success.
	cr.err = err
	if cr.health != apiv1.HealthStateTypeUnhealthy {
		cr.health = apiv1.HealthStateTypeDegraded
	}
	reason := "failed to get nfs partitions: " + err.Error()
	if c.ctx.Err() != nil {
		cr.health, cr.err = apiv1.HealthStateTypeUnhealthy, c.ctx.Err()
		reason = "failed to get nfs partitions -- took too long"
	}
	if cr.reason == "ok" {
		cr.reason = ""
	}
	if cr.reason != "" {
		cr.reason += "; "
	}
	cr.reason += reason
	return false
}

func (c *component) recordNFSStatTimeout(mountPoint string, timedOut bool) int {
	if mountPoint == "" {
		return 0
	}

	c.nfsStatTimeoutMu.Lock()
	defer c.nfsStatTimeoutMu.Unlock()

	if c.nfsStatTimeoutCounts == nil {
		c.nfsStatTimeoutCounts = make(map[string]int)
	}

	if !timedOut {
		delete(c.nfsStatTimeoutCounts, mountPoint)
		return 0
	}

	c.nfsStatTimeoutCounts[mountPoint]++
	return c.nfsStatTimeoutCounts[mountPoint]
}

var _ components.CheckResult = &checkResult{}

type checkResult struct {
	ExtPartitions disk.Partitions `json:"ext_partitions"`
	NFSPartitions disk.Partitions `json:"nfs_partitions"`

	BlockDevices disk.FlattenedBlockDevices `json:"block_devices"`

	// DeviceUsages is derived from BlockDevices and ExtPartitions/NFSPartitions.
	DeviceUsages disk.DeviceUsages `json:"device_usages"`

	MountTargetUsages map[string]disk.FindMntOutput `json:"mount_target_usages"`

	// timestamp of the last check
	ts time.Time
	// error from the last check
	err error

	// tracks the healthy evaluation result of the last check
	health apiv1.HealthStateType
	// tracks the suggested actions for the last check
	suggestedActions *apiv1.SuggestedActions
	// tracks the reason of the last check
	reason string
}

func (cr *checkResult) ComponentName() string {
	return Name
}

func (cr *checkResult) String() string {
	if cr == nil || len(cr.ExtPartitions) == 0 {
		return ""
	}

	buf := bytes.NewBuffer(nil)
	cr.ExtPartitions.RenderTable(buf)
	output := buf.String()

	if len(cr.NFSPartitions) > 0 {
		output += "\n\n"

		buf.Reset()
		cr.NFSPartitions.RenderTable(buf)
		output += buf.String()
	}

	if len(cr.BlockDevices) > 0 {
		output += "\n\n"

		buf.Reset()
		cr.BlockDevices.RenderTable(buf)
		output += buf.String()
	}

	if len(cr.DeviceUsages) > 0 {
		output += "\n\n"

		buf.Reset()
		cr.DeviceUsages.RenderTable(buf)
		output += buf.String()
	}

	if len(cr.MountTargetUsages) > 0 {
		output += "\n\n"

		buf.Reset()
		table := tablewriter.NewWriter(buf)
		table.SetAlignment(tablewriter.ALIGN_CENTER)
		table.SetHeader([]string{"Mount Point", "Sources", "Total", "Free", "Used", "Used %"})
		for target, usage := range cr.MountTargetUsages {
			for _, fs := range usage.Filesystems {
				table.Append([]string{
					target,
					strings.Join(fs.Sources, "\n"),
					fs.SizeHumanized,
					fs.AvailableHumanized,
					fs.UsedHumanized,
					fs.UsedPercentHumanized,
				})
			}
		}
		table.Render()
		output += buf.String()
	}

	return output
}

func (cr *checkResult) Summary() string {
	if cr == nil {
		return ""
	}
	return cr.reason
}

func (cr *checkResult) HealthStateType() apiv1.HealthStateType {
	if cr == nil {
		return ""
	}
	return cr.health
}

func (cr *checkResult) getError() string {
	if cr == nil || cr.err == nil {
		return ""
	}
	return cr.err.Error()
}

func (cr *checkResult) getSuggestedActions() *apiv1.SuggestedActions {
	if cr == nil {
		return nil
	}
	return cr.suggestedActions
}

func (cr *checkResult) HealthStates() apiv1.HealthStates {
	if cr == nil {
		return apiv1.HealthStates{
			{
				Time:      metav1.NewTime(time.Now().UTC()),
				Component: Name,
				Name:      Name,
				Health:    apiv1.HealthStateTypeHealthy,
				Reason:    "no data yet",
			},
		}
	}

	state := apiv1.HealthState{
		Time:             metav1.NewTime(cr.ts),
		Component:        Name,
		Name:             Name,
		Reason:           cr.reason,
		Error:            cr.getError(),
		Health:           cr.health,
		SuggestedActions: cr.getSuggestedActions(),
	}

	if len(cr.ExtPartitions) > 0 && len(cr.BlockDevices) > 0 {
		b, _ := json.Marshal(cr)
		state.ExtraInfo = map[string]string{"data": string(b)}
	}
	return apiv1.HealthStates{state}
}
