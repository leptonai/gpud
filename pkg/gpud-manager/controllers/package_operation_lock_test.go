// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/pkg/gpud-manager/packages"
	"github.com/leptonai/gpud/pkg/kapmtls"
	"github.com/leptonai/gpud/pkg/packagelock"
)

func TestPackageOperationsSkipBusyPackage(t *testing.T) {
	mockey.PatchConvey("a rotation excludes every lifecycle operation without blocking other packages", t, func() {
		c := NewPackageController(nil)
		pkg := &packages.PackageStatus{Name: kapmtls.PackageName, IsInstalled: true}
		other := &packages.PackageStatus{Name: t.Name(), IsInstalled: true}
		c.packageStatus[pkg.Name] = pkg
		c.packageStatus[other.Name] = other
		var calls int
		mockey.Mock(runCommand).To(func(context.Context, string, string, *string) error {
			calls++
			return nil
		}).Build()
		mu := packagelock.For(kapmtls.PackageName)
		mu.Lock()
		defer mu.Unlock()
		for _, operation := range []func(context.Context, *packages.PackageStatus){
			c.statusPackage, c.installPackage, c.updatePackage, c.deletePackage,
		} {
			operation(context.Background(), pkg)
		}
		assert.Zero(t, calls)
		c.statusPackage(context.Background(), other)
		assert.Positive(t, calls)
	})
}

func TestPackageStatusRecoveryIsAtomic(t *testing.T) {
	for _, failedCommand := range []string{"", "stop", "start"} {
		t.Run("failure-"+failedCommand, func(t *testing.T) {
			mockey.PatchConvey("status and recovery share one operation lock, including errors", t, func() {
				c := NewPackageController(nil)
				pkg := &packages.PackageStatus{Name: t.Name(), IsInstalled: true}
				c.packageStatus[pkg.Name] = pkg
				mu := packagelock.For(pkg.Name)
				var calls []string
				mockey.Mock(runCommand).To(func(ctx context.Context, script, arg string, result *string) error {
					calls = append(calls, arg)
					if mu.TryLock() {
						mu.Unlock()
						t.Error("operation mutex released before recovery completed")
					}
					// Commands must not run with the controller state mutex held.
					_, err := c.Status(ctx)
					assert.NoError(t, err)
					if arg == "shouldSkip" {
						return exitStatus(1)
					}
					if arg == "status" || arg == failedCommand {
						return errors.New("command failed")
					}
					return nil
				}).Build()
				c.statusPackage(context.Background(), pkg)
				want := []string{"shouldSkip", "status", "stop", "start"}
				if failedCommand == "stop" {
					want = want[:3]
				}
				assert.Equal(t, want, calls)
				require.True(t, mu.TryLock(), "operation lock leaked on completion")
				mu.Unlock()
			})
		})
	}
}

func TestPackageInstallRetainsAsyncLock(t *testing.T) {
	for _, failInstall := range []bool{false, true} {
		name := "success"
		if failInstall {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) {
			mockey.PatchConvey("async installation owns the lock until install and start finish", t, func() {
				c := NewPackageController(nil)
				pkg := &packages.PackageStatus{Name: t.Name(), TotalTime: time.Second}
				c.packageStatus[pkg.Name] = pkg
				entered := make(chan struct{})
				release := make(chan struct{})
				var installs, starts atomic.Int64
				mockey.Mock(runCommand).To(func(ctx context.Context, script, arg string, result *string) error {
					switch arg {
					case "install":
						installs.Add(1)
						close(entered)
						<-release
						if failInstall {
							return errors.New("install failed")
						}
						return nil
					case "start":
						starts.Add(1)
						mu := packagelock.For(pkg.Name)
						if mu.TryLock() {
							mu.Unlock()
							t.Error("lock released before post-install start")
						}
						return nil
					default:
						return exitStatus(1)
					}
				}).Build()
				c.installPackage(context.Background(), pkg)
				<-entered
				c.installPackage(context.Background(), pkg)
				c.statusPackage(context.Background(), pkg)
				c.deletePackage(context.Background(), pkg)
				c.updatePackage(context.Background(), pkg)
				assert.EqualValues(t, 1, installs.Load())
				close(release)
				mu := packagelock.For(pkg.Name)
				require.Eventually(t, func() bool {
					if !mu.TryLock() {
						return false
					}
					defer mu.Unlock()
					c.RLock()
					defer c.RUnlock()
					return !pkg.Installing && pkg.Progress == 100
				}, 5*time.Second, time.Millisecond)
				if failInstall {
					assert.Zero(t, starts.Load())
				} else {
					assert.EqualValues(t, 1, starts.Load())
				}
			})
		})
	}
}

func TestPackageFreshInstallProgress(t *testing.T) {
	mockey.PatchConvey("fresh install reports capped progress before starting", t, func() {
		c := NewPackageController(nil)
		pkg := &packages.PackageStatus{Name: t.Name(), TotalTime: time.Second}
		c.packageStatus[pkg.Name] = pkg
		entered := make(chan struct{})
		release := make(chan struct{})
		var calls, starts atomic.Int64
		mockey.Mock(runCommand).To(func(ctx context.Context, script, arg string, result *string) error {
			calls.Add(1)
			switch arg {
			case "isInstalled", "shouldSkip":
				return exitStatus(1)
			case "install":
				close(entered)
				<-release
				return nil
			case "start":
				starts.Add(1)
				return nil
			default:
				return errors.New("unexpected command: " + arg)
			}
		}).Build()

		c.updatePackage(context.Background(), pkg)
		assert.Zero(t, calls.Load())
		c.RLock()
		assert.False(t, pkg.IsInstalled)
		assert.False(t, pkg.Installing)
		assert.Zero(t, pkg.Progress)
		c.RUnlock()

		c.installPackage(context.Background(), pkg)
		mu := packagelock.For(pkg.Name)
		released := false
		defer func() {
			if !released {
				close(release)
			}
			assert.Eventually(t, func() bool {
				if !mu.TryLock() {
					return false
				}
				mu.Unlock()
				return true
			}, 5*time.Second, time.Millisecond, "install operation did not finish")
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("install command did not start")
		}
		require.Eventually(t, func() bool {
			c.RLock()
			defer c.RUnlock()
			return pkg.Installing && pkg.Progress == 98
		}, 5*time.Second, 10*time.Millisecond, "install did not report capped progress")

		close(release)
		released = true
		require.Eventually(t, func() bool {
			if !mu.TryLock() {
				return false
			}
			defer mu.Unlock()
			c.RLock()
			defer c.RUnlock()
			return !pkg.Installing && pkg.Progress == 100
		}, 5*time.Second, time.Millisecond, "install did not complete")
		assert.EqualValues(t, 1, starts.Load())
	})
}
