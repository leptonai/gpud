// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package gpudmanager

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgconfig "github.com/leptonai/gpud/pkg/config"
	"github.com/leptonai/gpud/pkg/gpud-manager/controllers"
	"github.com/leptonai/gpud/pkg/gpud-manager/informer"
	"github.com/leptonai/gpud/pkg/gpud-manager/packages"
)

func TestNew(t *testing.T) {
	manager, err := New("/tmp/test-data-dir")
	require.NoError(t, err)
	assert.NotNil(t, manager)
	assert.Equal(t, "/tmp/test-data-dir", manager.dataDir)
}

func TestNew_EmptyDataDir(t *testing.T) {
	manager, err := New("")
	require.NoError(t, err)
	assert.NotNil(t, manager)
	assert.Equal(t, "", manager.dataDir)
}

func TestManager_Start_ResolveDataDirError(t *testing.T) {
	mockey.PatchConvey("resolve data dir error", t, func() {
		mockey.Mock(pkgconfig.ResolveDataDir).To(func(dataDir string) (string, error) {
			return "", errors.New("failed to resolve data dir")
		}).Build()

		manager, err := New("/tmp/test")
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err = manager.Start(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to resolve data dir")
	})
}

func TestManager_Start_ControllerRunError(t *testing.T) {
	mockey.PatchConvey("controller run error", t, func() {
		tmpDir := t.TempDir()
		mockey.Mock(pkgconfig.ResolveDataDir).To(func(dataDir string) (string, error) {
			return tmpDir, nil
		}).Build()

		ch := make(chan packages.PackageInfo)
		mockey.Mock(informer.NewFileInformer).To(func(dataDir string) chan packages.PackageInfo {
			return ch
		}).Build()

		controller := controllers.NewPackageController(ch)
		previousGlobal := GlobalController
		t.Cleanup(func() { GlobalController = previousGlobal })
		globalSentinel := controllers.NewPackageController(ch)
		GlobalController = globalSentinel
		mockey.Mock(controllers.NewPackageController).To(func(watcher chan packages.PackageInfo) *controllers.PackageController {
			return controller
		}).Build()

		runErr := errors.New("controller run failed")
		var gotController *controllers.PackageController
		var gotCtx context.Context
		mockey.Mock((*controllers.PackageController).Run).To(func(c *controllers.PackageController, ctx context.Context) error {
			gotController = c
			gotCtx = ctx
			return runErr
		}).Build()

		manager, err := New("/tmp/test")
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		err = manager.Start(ctx)
		require.ErrorIs(t, err, runErr)
		assert.Same(t, controller, gotController)
		assert.Same(t, ctx, gotCtx)
		assert.Equal(t, tmpDir, manager.dataDir)
		assert.Nil(t, manager.packageController)
		assert.Same(t, globalSentinel, GlobalController)
	})
}

func TestManager_Start_Success(t *testing.T) {
	mockey.PatchConvey("start success", t, func() {
		tmpDir := t.TempDir()

		mockey.Mock(pkgconfig.ResolveDataDir).To(func(dataDir string) (string, error) {
			return tmpDir, nil
		}).Build()

		ch := make(chan packages.PackageInfo)
		mockey.Mock(informer.NewFileInformer).To(func(dataDir string) chan packages.PackageInfo {
			return ch
		}).Build()

		mockController := controllers.NewPackageController(ch)
		mockey.Mock(controllers.NewPackageController).To(func(watcher chan packages.PackageInfo) *controllers.PackageController {
			return mockController
		}).Build()

		manager, err := New("/tmp/test")
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err = manager.Start(ctx)
		require.NoError(t, err)
		assert.Equal(t, tmpDir, manager.dataDir)
		assert.Equal(t, mockController, manager.packageController)
		assert.Equal(t, mockController, GlobalController)
	})
}

func TestManager_Start_WithEmptyDataDir(t *testing.T) {
	mockey.PatchConvey("start with empty data dir", t, func() {
		tmpDir := t.TempDir()

		mockey.Mock(pkgconfig.ResolveDataDir).To(func(dataDir string) (string, error) {
			// When empty dataDir is passed, DefaultDataDir is used
			if dataDir == pkgconfig.DefaultDataDir {
				return tmpDir, nil
			}
			return dataDir, nil
		}).Build()

		ch := make(chan packages.PackageInfo)
		mockey.Mock(informer.NewFileInformer).To(func(dataDir string) chan packages.PackageInfo {
			return ch
		}).Build()

		mockController := controllers.NewPackageController(ch)
		mockey.Mock(controllers.NewPackageController).To(func(watcher chan packages.PackageInfo) *controllers.PackageController {
			return mockController
		}).Build()

		manager, err := New("")
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err = manager.Start(ctx)
		require.NoError(t, err)
		assert.Equal(t, tmpDir, manager.dataDir)
	})
}

func TestManager_Status(t *testing.T) {
	mockey.PatchConvey("status", t, func() {
		tmpDir := t.TempDir()

		mockey.Mock(pkgconfig.ResolveDataDir).To(func(dataDir string) (string, error) {
			return tmpDir, nil
		}).Build()

		ch := make(chan packages.PackageInfo)
		mockey.Mock(informer.NewFileInformer).To(func(dataDir string) chan packages.PackageInfo {
			return ch
		}).Build()

		mockController := controllers.NewPackageController(ch)
		mockey.Mock(controllers.NewPackageController).To(func(watcher chan packages.PackageInfo) *controllers.PackageController {
			return mockController
		}).Build()

		manager, err := New("/tmp/test")
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err = manager.Start(ctx)
		require.NoError(t, err)

		status, err := manager.Status(ctx)
		require.NoError(t, err)
		// Since we're using a fresh controller with no packages, status should be empty (or nil)
		assert.Empty(t, status)
	})
}
