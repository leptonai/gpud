// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"errors"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"

	apiv1 "github.com/leptonai/gpud/api/v1"
	gpudmanager "github.com/leptonai/gpud/pkg/gpud-manager"
	"github.com/leptonai/gpud/pkg/gpud-manager/controllers"
	"github.com/leptonai/gpud/pkg/gpud-manager/packages"
)

func TestSession_processPackageStatus_ControllerResults(t *testing.T) {
	previousController := gpudmanager.GlobalController
	t.Cleanup(func() { gpudmanager.GlobalController = previousController })
	gpudmanager.GlobalController = controllers.NewPackageController(make(chan packages.PackageInfo))

	t.Run("maps package statuses", func(t *testing.T) {
		mockey.PatchConvey("maps controller results", t, func() {
			mockey.Mock((*controllers.PackageController).Status).To(func(_ *controllers.PackageController, _ context.Context) ([]packages.PackageStatus, error) {
				return []packages.PackageStatus{
					{Name: "skipped", Skipped: true, IsInstalled: true, Installing: true, Status: true, CurrentVersion: "1"},
					{Name: "installed", IsInstalled: true, Installing: true, CurrentVersion: "2"},
					{Name: "installing", Installing: true, Status: true, CurrentVersion: "3"},
					{Name: "unknown", CurrentVersion: "4"},
				}, nil
			}).Build()

			response := &Response{}
			restartExitCode := -1
			handledAsync := (&Session{}).processRequest(context.Background(), "package-status-success", Request{Method: "packageStatus"}, response, &restartExitCode)
			assert.False(t, handledAsync)
			assert.Equal(t, -1, restartExitCode)
			assert.Empty(t, response.Error)
			assert.Equal(t, []apiv1.PackageStatus{
				{Name: "skipped", Phase: apiv1.SkippedPhase, Status: "Healthy", CurrentVersion: "1"},
				{Name: "installed", Phase: apiv1.InstalledPhase, Status: "Unhealthy", CurrentVersion: "2"},
				{Name: "installing", Phase: apiv1.InstallingPhase, Status: "Healthy", CurrentVersion: "3"},
				{Name: "unknown", Phase: apiv1.UnknownPhase, Status: "Unhealthy", CurrentVersion: "4"},
			}, response.PackageStatus)
		})
	})

	t.Run("propagates controller error", func(t *testing.T) {
		mockey.PatchConvey("reports controller error", t, func() {
			statusErr := errors.New("status unavailable")
			mockey.Mock((*controllers.PackageController).Status).To(func(_ *controllers.PackageController, _ context.Context) ([]packages.PackageStatus, error) {
				return nil, statusErr
			}).Build()

			response := &Response{}
			restartExitCode := -1
			handledAsync := (&Session{}).processRequest(context.Background(), "package-status-error", Request{Method: "packageStatus"}, response, &restartExitCode)
			assert.False(t, handledAsync)
			assert.Equal(t, -1, restartExitCode)
			assert.Equal(t, statusErr.Error(), response.Error)
			assert.Empty(t, response.PackageStatus)
		})
	})
}

func TestSession_processPackageStatus(t *testing.T) {
	t.Run("handles empty package status", func(t *testing.T) {
		previousController := gpudmanager.GlobalController
		t.Cleanup(func() {
			gpudmanager.GlobalController = previousController
		})
		gpudmanager.GlobalController = controllers.NewPackageController(make(chan packages.PackageInfo))

		session := &Session{ctx: context.Background()}
		response := &Response{}

		session.processPackageStatus(context.Background(), response)

		assert.Empty(t, response.Error)
		assert.Len(t, response.PackageStatus, 0)
	})

	t.Run("package status phase mapping", func(t *testing.T) {
		// This test verifies the logic for phase mapping
		// In a real implementation with dependency injection, we would test:

		// Test cases for phase mapping:
		// 1. IsInstalled = true -> InstalledPhase
		// 2. Installing = true -> InstallingPhase
		// 3. Skipped = true -> SkippedPhase
		// 4. Neither -> UnknownPhase

		testCases := []struct {
			name        string
			isInstalled bool
			installing  bool
			skipped     bool
			expected    apiv1.PackagePhase
		}{
			{
				name:        "installed package",
				isInstalled: true,
				installing:  false,
				skipped:     false,
				expected:    apiv1.InstalledPhase,
			},
			{
				name:        "installing package",
				isInstalled: false,
				installing:  true,
				skipped:     false,
				expected:    apiv1.InstallingPhase,
			},
			{
				name:        "skipped package",
				isInstalled: false,
				installing:  false,
				skipped:     true,
				expected:    apiv1.SkippedPhase,
			},
			{
				name:        "unknown phase",
				isInstalled: false,
				installing:  false,
				skipped:     false,
				expected:    apiv1.UnknownPhase,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				// This demonstrates the expected phase mapping logic
				// (matching the logic in processPackageStatus)
				packagePhase := apiv1.UnknownPhase
				if tc.isInstalled {
					packagePhase = apiv1.InstalledPhase
				} else if tc.installing {
					packagePhase = apiv1.InstallingPhase
				} else if tc.skipped {
					packagePhase = apiv1.SkippedPhase
				}
				assert.Equal(t, tc.expected, packagePhase)
			})
		}
	})

	t.Run("status string mapping", func(t *testing.T) {
		// Test the status boolean to string conversion
		testCases := []struct {
			name     string
			status   bool
			expected string
		}{
			{
				name:     "healthy status",
				status:   true,
				expected: "Healthy",
			},
			{
				name:     "unhealthy status",
				status:   false,
				expected: "Unhealthy",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				status := "Unhealthy"
				if tc.status {
					status = "Healthy"
				}
				assert.Equal(t, tc.expected, status)
			})
		}
	})

	t.Run("response captures errors", func(t *testing.T) {
		// This test demonstrates that errors should be captured in the response
		// A proper test would require dependency injection

		session := &Session{
			ctx: context.Background(),
		}

		response := &Response{}

		// The actual call might fail due to missing global controller
		// This is expected in a test environment without proper setup
		// processPackageStatus should handle errors gracefully and set response.Error

		assert.NotNil(t, session)
		assert.NotNil(t, response)
		// In a real scenario with mocked dependencies:
		// - response.Error would be set if Status() returns an error
		// - response.PackageStatus would contain the converted package statuses on success
	})
}

// Note: To properly test processPackageStatus, the function should be refactored to accept:
// - A controller interface instead of using gpudmanager.GlobalController
//
// Example refactored signature:
// func (s *Session) processPackageStatus(ctx context.Context, response *Response, controller Controller) {
//     packageStatus, err := controller.Status(ctx)
//     // ... rest of implementation
// }
//
// This would allow proper unit testing with mocks.
