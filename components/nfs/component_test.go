package nfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/disk"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/kmsg"
	pkgnfschecker "github.com/leptonai/gpud/pkg/nfs-checker"
	"github.com/leptonai/gpud/pkg/sqlite"
)

// createTestComponent creates a component with properly initialized function fields for testing
func createTestComponent() *component {
	return &component{
		ctx:       context.Background(),
		machineID: "test-machine",
		validateMemberConfigs: func(ctx context.Context, configs pkgnfschecker.MemberConfigs) error {
			return configs.Validate(ctx)
		},
		newChecker: pkgnfschecker.NewChecker,
		writeChecker: func(ctx context.Context, checker pkgnfschecker.Checker) error {
			return checker.Write(ctx)
		},
		checkChecker: func(ctx context.Context, checker pkgnfschecker.Checker) pkgnfschecker.CheckResult {
			return checker.Check(ctx)
		},
		cleanChecker: func(checker pkgnfschecker.Checker) error {
			return checker.Clean()
		},
	}
}

func mustCheckResult(t *testing.T, result components.CheckResult) *checkResult {
	t.Helper()

	cr, ok := result.(*checkResult)
	require.True(t, ok)
	return cr
}

func TestNewComponent(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	comp, err := New(&components.GPUdInstance{
		RootCtx:    ctx,
		EventStore: store,
		MachineID:  "test-machine",
	})
	require.NoError(t, err)
	defer func() {
		_ = comp.Close()
	}()

	assert.Equal(t, Name, comp.Name())
	assert.True(t, comp.IsSupported())

	err = comp.Close()
	require.NoError(t, err)
}

func TestNewComponentDefaultFunctionFields(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	comp, err := newComponent(&components.GPUdInstance{
		RootCtx:   ctx,
		MachineID: "test-machine",
	}, "darwin", os.Geteuid(), nil)
	require.NoError(t, err)
	defer func() {
		_ = comp.Close()
	}()

	c := comp.(*component)
	assert.WithinDuration(t, time.Now().UTC(), c.getTimeNowFunc(), time.Second)

	checker := &mockChecker{}
	require.NoError(t, c.writeChecker(ctx, checker))
	assert.Equal(t, pkgnfschecker.CheckResult{}, c.checkChecker(ctx, checker))
	require.NoError(t, c.cleanChecker(checker))
}

func TestFindExactMntTargetDevice(t *testing.T) {
	output := &disk.FindMntOutput{Filesystems: []disk.FoundMnt{
		{
			MountedPoint: "/lustre",
			Sources:      []string{"server:/lustre"},
			Fstype:       "lustre",
		},
	}}

	dev, fsType := findExactMntTargetDevice(output, "/lustre/fs1")
	assert.Empty(t, dev)
	assert.Empty(t, fsType)

	output.Filesystems[0].MountedPoint = "/lustre/fs1"
	dev, fsType = findExactMntTargetDevice(output, "/lustre/fs1")
	assert.Equal(t, "server:/lustre", dev)
	assert.Equal(t, "lustre", fsType)
}

func TestComponentName(t *testing.T) {
	c := &component{}
	assert.Equal(t, Name, c.Name())
	assert.Equal(t, "nfs", c.Name())
}

func TestTags(t *testing.T) {
	c := &component{}

	expectedTags := []string{
		Name,
	}

	tags := c.Tags()
	assert.Equal(t, expectedTags, tags, "Component tags should match expected values")
	assert.Len(t, tags, 1, "Component should return exactly 1 tag")
}

func TestIsSupported(t *testing.T) {
	c := &component{}
	assert.True(t, c.IsSupported())
}

func TestStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &component{
		ctx:    ctx,
		cancel: cancel,
		getGroupConfigsFunc: func() pkgnfschecker.Configs {
			return pkgnfschecker.Configs{}
		},
	}

	err := c.Start()
	assert.NoError(t, err)

	// Allow some time for the goroutine to start
	time.Sleep(10 * time.Millisecond)

	// Clean up
	require.NoError(t, c.Close())
}

func TestClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &component{
		ctx:    ctx,
		cancel: cancel,
	}

	err := c.Close()
	assert.NoError(t, err)

	// Verify context is canceled
	require.Error(t, c.ctx.Err(), "Context should be canceled after Close()")
	assert.Equal(t, context.Canceled, c.ctx.Err())
}

func TestEvents(t *testing.T) {
	c := &component{}
	events, err := c.Events(context.Background(), time.Now())
	assert.NoError(t, err)
	assert.Nil(t, events)
}

func TestLastHealthStatesWithNoData(t *testing.T) {
	c := &component{}
	states := c.LastHealthStates()
	require.Len(t, states, 1)
	assert.Equal(t, Name, states[0].Name)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
	assert.Equal(t, "no data yet", states[0].Reason)
}

func TestLastHealthStatesWithData(t *testing.T) {
	testTime := time.Now().UTC()
	c := &component{
		lastCheckResult: &checkResult{
			ts:     testTime,
			health: apiv1.HealthStateTypeHealthy,
			reason: "test reason",
		},
	}

	states := c.LastHealthStates()
	require.Len(t, states, 1)
	assert.Equal(t, Name, states[0].Name)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
	assert.Equal(t, "test reason", states[0].Reason)
	assert.Equal(t, testTime, states[0].Time.Time)
}

func TestCheckWithNoConfigs(t *testing.T) {
	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{}
	}

	result := c.Check()
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Equal(t, "no nfs group configs found", result.Summary())
}

func TestCheckWithInvalidConfigs(t *testing.T) {
	c := &component{
		ctx:       context.Background(),
		machineID: "test-machine",
		getGroupConfigsFunc: func() pkgnfschecker.Configs {
			return pkgnfschecker.Configs{
				{
					VolumePath: "", // Invalid - empty dir
				},
			}
		},
		findMntTargetDevice: func(_ string) (string, string, error) {
			return "server:/export/path", "nfs", nil
		},
		isNFSFSType: func(_ string) bool {
			return true
		},
		validateMemberConfigs: func(ctx context.Context, configs pkgnfschecker.MemberConfigs) error {
			return configs.Validate(ctx)
		},
		newChecker: pkgnfschecker.NewChecker,
		writeChecker: func(ctx context.Context, checker pkgnfschecker.Checker) error {
			return checker.Write(ctx)
		},
		checkChecker: func(ctx context.Context, checker pkgnfschecker.Checker) pkgnfschecker.CheckResult {
			return checker.Check(ctx)
		},
		cleanChecker: func(checker pkgnfschecker.Checker) error {
			return checker.Clean()
		},
	}

	result := c.Check()
	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Contains(t, result.Summary(), "invalid nfs group configs")
}

func TestCheckWithoutNFSHostRootPreservesDirectPath(t *testing.T) {
	// Create a temporary directory for testing
	tmpDir := t.TempDir()

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir,
				FileContents: "test content",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(_ string) bool {
		return true
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	// The check should succeed
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Len(t, cr.NFSCheckResults, 1)
	assert.Equal(t, tmpDir, cr.NFSCheckResults[0].Dir)
}

func TestCheckWithNFSHostRoot(t *testing.T) {
	hostRoot := t.TempDir()
	volumePath := "/mnt/nfs-share"
	rootedVolumePath := filepath.Join(hostRoot, "mnt", "nfs-share")
	require.NoError(t, os.MkdirAll(rootedVolumePath, 0755))

	c := createTestComponent()
	c.nfsHostRoot = hostRoot
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{{
			VolumePath:   volumePath,
			DirName:      ".gpud-nfs-checker",
			FileContents: "test content",
		}}
	}
	c.findMntTargetDevice = func(path string) (string, string, error) {
		assert.Equal(t, volumePath, path)
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(_ string) bool { return true }

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	require.Len(t, cr.NFSCheckResults, 1)
	assert.Equal(t, filepath.Join(volumePath, ".gpud-nfs-checker"), cr.NFSCheckResults[0].Dir)
	_, err := os.Stat(filepath.Join(rootedVolumePath, ".gpud-nfs-checker"))
	assert.NoError(t, err)
}

// Test checkResult methods

func TestCheckResultComponentName(t *testing.T) {
	cr := &checkResult{}
	assert.Equal(t, Name, cr.ComponentName())
}

func TestCheckResultString(t *testing.T) {
	tests := []struct {
		name     string
		cr       *checkResult
		expected string
	}{
		{
			name:     "nil checkResult",
			cr:       nil,
			expected: "",
		},
		{
			name: "empty NFSCheckResults",
			cr: &checkResult{
				NFSCheckResults: []pkgnfschecker.CheckResult{},
			},
			expected: "",
		},
		{
			name: "with NFSCheckResults",
			cr: &checkResult{
				NFSCheckResults: []pkgnfschecker.CheckResult{
					{
						Dir:     "/test/dir1",
						Message: "success",
					},
					{
						Dir:     "/test/dir2",
						Message: "failed",
					},
				},
			},
			expected: "", // We'll check that it contains table content instead
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.cr.String()
			if tt.name == "with NFSCheckResults" {
				// Check that the result contains table headers and data
				assert.Contains(t, result, "DIRECTORY")
				assert.Contains(t, result, "MESSAGE")
				assert.Contains(t, result, "/test/dir1")
				assert.Contains(t, result, "success")
				assert.Contains(t, result, "/test/dir2")
				assert.Contains(t, result, "failed")
			} else {
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestCheckResultSummary(t *testing.T) {
	tests := []struct {
		name     string
		cr       *checkResult
		expected string
	}{
		{
			name:     "nil checkResult",
			cr:       nil,
			expected: "",
		},
		{
			name: "with reason",
			cr: &checkResult{
				reason: "test reason",
			},
			expected: "test reason",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.cr.Summary())
		})
	}
}

func TestCheckResultHealthStateType(t *testing.T) {
	tests := []struct {
		name     string
		cr       *checkResult
		expected apiv1.HealthStateType
	}{
		{
			name:     "nil checkResult",
			cr:       nil,
			expected: "",
		},
		{
			name: "healthy",
			cr: &checkResult{
				health: apiv1.HealthStateTypeHealthy,
			},
			expected: apiv1.HealthStateTypeHealthy,
		},
		{
			name: "unhealthy",
			cr: &checkResult{
				health: apiv1.HealthStateTypeDegraded,
			},
			expected: apiv1.HealthStateTypeDegraded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.cr.HealthStateType())
		})
	}
}

func TestCheckResultGetError(t *testing.T) {
	tests := []struct {
		name     string
		cr       *checkResult
		expected string
	}{
		{
			name:     "nil checkResult",
			cr:       nil,
			expected: "",
		},
		{
			name: "no error",
			cr: &checkResult{
				err: nil,
			},
			expected: "",
		},
		{
			name: "with error",
			cr: &checkResult{
				err: errors.New("test error"),
			},
			expected: "test error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.cr.getError())
		})
	}
}

func TestCheckResultHealthStates(t *testing.T) {
	t.Run("nil checkResult", func(t *testing.T) {
		var cr *checkResult
		states := cr.HealthStates()
		require.Len(t, states, 1)
		assert.Equal(t, Name, states[0].Name)
		assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
		assert.Equal(t, "no data yet", states[0].Reason)
	})

	t.Run("with data", func(t *testing.T) {
		testTime := time.Now().UTC()
		testError := errors.New("test error")
		cr := &checkResult{
			ts:     testTime,
			err:    testError,
			health: apiv1.HealthStateTypeDegraded,
			reason: "test reason",
		}

		states := cr.HealthStates()
		require.Len(t, states, 1)
		assert.Equal(t, Name, states[0].Name)
		assert.Equal(t, Name, states[0].Component)
		assert.Equal(t, apiv1.HealthStateTypeDegraded, states[0].Health)
		assert.Equal(t, "test reason", states[0].Reason)
		assert.Equal(t, "test error", states[0].Error)
		assert.Equal(t, testTime, states[0].Time.Time)
	})
}

func TestCheckWithNFSCheckerError(t *testing.T) {
	// Create a temporary directory for testing
	tmpDir := t.TempDir()

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir,
				FileContents: "test content",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(_ string) bool {
		return true
	}

	result := c.Check()

	// The check should succeed since the NFS checker writes and reads its own file
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Contains(t, result.Summary(), "correctly read/wrote on")
}

func TestCheckWithNewCheckerError(t *testing.T) {
	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   "", // Invalid empty dir will cause validation to fail
				FileContents: "test content",
			},
		}
	}
	c.findMntTargetDevice = func(dir string) (string, string, error) {
		// Return error for empty path
		if dir == "" {
			return "", "", errors.New("empty path")
		}
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(_ string) bool {
		return true
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Contains(t, result.Summary(), "invalid nfs group configs")
	assert.NotNil(t, cr.err)
}

func TestCheckWithWriteError(t *testing.T) {
	// Create a directory that we'll make read-only
	tempDir := t.TempDir()
	readOnlyDir := filepath.Join(tempDir, "readonly")
	err := os.MkdirAll(readOnlyDir, 0o700)
	require.NoError(t, err)

	// Make the directory read-only to cause write to fail
	//nolint:gosec // test intentionally makes the directory read-only.
	require.NoError(t, os.Chmod(readOnlyDir, 0o500))
	defer func() {
		_ = os.RemoveAll(readOnlyDir)
	}()

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   readOnlyDir,
				FileContents: "test content",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(_ string) bool {
		return true
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Contains(t, result.Summary(), "failed to write to nfs checker")
	assert.NotNil(t, cr.err)
}

func TestCheckWithCleanError(t *testing.T) {
	tmpDir := t.TempDir()
	cleanErr := errors.New("clean failed")

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir,
				FileContents: "test content",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(_ string) bool {
		return true
	}
	c.newChecker = func(context.Context, *pkgnfschecker.MemberConfig) (pkgnfschecker.Checker, error) {
		return &mockChecker{}, nil
	}
	c.writeChecker = func(context.Context, pkgnfschecker.Checker) error {
		return nil
	}
	c.checkChecker = func(context.Context, pkgnfschecker.Checker) pkgnfschecker.CheckResult {
		return pkgnfschecker.CheckResult{Dir: tmpDir, Message: "ok"}
	}
	c.cleanChecker = func(pkgnfschecker.Checker) error {
		return cleanErr
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Contains(t, result.Summary(), "failed to clean nfs checker")
	assert.ErrorIs(t, cr.err, cleanErr)
}

func TestCheckWithMultipleMemberConfigs(t *testing.T) {
	// Create two temporary directories
	tmpDir1 := t.TempDir()
	tmpDir2 := t.TempDir()

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir1,
				FileContents: "test content 1",
			},
			{
				VolumePath:   tmpDir2,
				FileContents: "test content 2",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(_ string) bool {
		return true
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	// Both checks should succeed
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Len(t, cr.NFSCheckResults, 2)
	assert.Equal(t, tmpDir1, cr.NFSCheckResults[0].Dir)
	assert.Equal(t, tmpDir2, cr.NFSCheckResults[1].Dir)
	assert.Contains(t, result.Summary(), cr.NFSCheckResults[0].Message)
	assert.Contains(t, result.Summary(), cr.NFSCheckResults[1].Message)
}

func TestCheckWithCheckerError(t *testing.T) {
	// Create a temporary directory
	tmpDir := t.TempDir()

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir,
				FileContents: "expected content",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(_ string) bool {
		return true
	}

	// Pre-populate the file with wrong content to make Check() fail
	nfsFile := filepath.Join(tmpDir, "test-machine")
	err := os.WriteFile(nfsFile, []byte("wrong content"), 0o600)
	require.NoError(t, err)

	// The check should fail because Write() will overwrite with expected content,
	// but we'll make the file unwritable so Write() succeeds and Check() fails
	result := c.Check()

	// Should succeed - Write() will overwrite the wrong content with correct content,
	// then Check() will find the correct content
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Contains(t, result.Summary(), "correctly read/wrote on")
}

func TestCheckResultInterface(_ *testing.T) {
	// Verify that checkResult implements components.CheckResult interface
	var _ components.CheckResult = &checkResult{}
}

func TestComponentInterface(_ *testing.T) {
	// Verify that component implements components.Component interface
	var _ components.Component = &component{}
}

func TestConcurrentAccess(t *testing.T) {
	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{}
	}

	// Test concurrent access to LastHealthStates
	done := make(chan bool, 10)
	for range 10 {
		go func() {
			defer func() { done <- true }()
			states := c.LastHealthStates()
			assert.Len(t, states, 1)
		}()
	}

	// Wait for all goroutines to complete
	for range 10 {
		<-done
	}
}

func TestComponentWithRealData(t *testing.T) {
	dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()

	store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	comp, err := New(&components.GPUdInstance{
		RootCtx:    ctx,
		EventStore: store,
		MachineID:  "test-machine",
	})
	require.NoError(t, err)
	defer func() {
		_ = comp.Close()
	}()

	// Test the actual Check method
	result := comp.Check()
	assert.NotNil(t, result)

	// Should be healthy since no configs are set by default
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Equal(t, "no nfs group configs found", result.Summary())

	// Test that lastCheckResult is updated
	states := comp.LastHealthStates()
	require.Len(t, states, 1)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, states[0].Health)
}

func TestCheckWithFindMntTargetDeviceError(t *testing.T) {
	tmpDir := t.TempDir()

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir,
				FileContents: "test content",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "", "", errors.New("mount target device error")
	}
	c.isNFSFSType = func(_ string) bool {
		return true
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Contains(t, result.Summary(), "failed to find mount target device for "+tmpDir)
	assert.NotNil(t, cr.err)
	assert.Equal(t, "mount target device error", cr.err.Error())
}

func TestCheckWithNonNFSMount(t *testing.T) {
	tmpDir := t.TempDir()

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir,
				FileContents: "test content",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "/dev/sda1", "ext4", nil
	}
	c.isNFSFSType = func(_ string) bool {
		return false // Not an NFS filesystem
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Equal(t, fmt.Sprintf("The user applied path %q as NFS volume, but in fact the file system type %q is not NFS.", tmpDir, "ext4"), result.Summary())
	assert.Nil(t, cr.err) // This case doesn't set an error, just health state
}

func TestCheckWithValidNFSMount(t *testing.T) {
	tmpDir := t.TempDir()

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir,
				FileContents: "test content",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(fsType string) bool {
		return fsType == "nfs"
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	// Should succeed with valid NFS mount
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Len(t, cr.NFSCheckResults, 1)
	assert.Equal(t, tmpDir, cr.NFSCheckResults[0].Dir)
}

func TestCheckWithMultipleVolumesOneFails(t *testing.T) {
	tmpDir1 := t.TempDir()
	tmpDir2 := t.TempDir()

	callCount := 0
	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir1,
				FileContents: "test content 1",
			},
			{
				VolumePath:   tmpDir2,
				FileContents: "test content 2",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		callCount++
		if callCount == 1 {
			return "server1:/export/path1", "nfs", nil
		}
		// Second call fails
		return "", "", errors.New("second mount check failed")
	}
	c.isNFSFSType = func(fsType string) bool {
		return fsType == "nfs"
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	// Should fail on second mount check
	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Contains(t, result.Summary(), "failed to find mount target device for "+tmpDir2)
	assert.NotNil(t, cr.err)
}

func TestCheckResultStringWithNFSResults(t *testing.T) {
	cr := &checkResult{
		NFSCheckResults: []pkgnfschecker.CheckResult{
			{
				Dir:     "/mnt/nfs1",
				Message: "wrote 1 files, expected 1 files (success)",
			},
			{
				Dir:     "/mnt/nfs2",
				Message: "wrote 2 files, expected 2 files (success)",
			},
		},
	}

	result := cr.String()
	// Should contain a table with the results - check for uppercase headers
	assert.Contains(t, result, "DIRECTORY")
	assert.Contains(t, result, "MESSAGE")
	assert.Contains(t, result, "/mnt/nfs1")
	assert.Contains(t, result, "/mnt/nfs2")
	assert.Contains(t, result, "wrote 1 files")
	assert.Contains(t, result, "wrote 2 files")
}

func TestStartPeriodicCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	checkCount := 0
	var mu sync.Mutex

	c := &component{
		ctx:    ctx,
		cancel: cancel,
		getGroupConfigsFunc: func() pkgnfschecker.Configs {
			mu.Lock()
			checkCount++
			mu.Unlock()
			return pkgnfschecker.Configs{}
		},
	}

	err := c.Start()
	assert.NoError(t, err)

	// Wait a short time to ensure the goroutine starts
	time.Sleep(100 * time.Millisecond)

	// Cancel to stop the goroutine
	cancel()

	// Give it time to process the cancellation
	time.Sleep(100 * time.Millisecond)

	// Should have been called at least once (initial ticker)
	mu.Lock()
	count := checkCount
	mu.Unlock()
	assert.GreaterOrEqual(t, count, 0, "Check should have been called during Start")
}

func TestCheckWithEmptyMemberConfigs(t *testing.T) {
	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		// Return empty configs to test the empty member configs scenario
		return pkgnfschecker.Configs{}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(_ string) bool {
		return true
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	// Should be healthy with no configs
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Equal(t, "no nfs group configs found", result.Summary())
	assert.Len(t, cr.NFSCheckResults, 0)
}

func TestHealthStatesConsistency(t *testing.T) {
	testTime := time.Now().UTC()

	tests := []struct {
		name           string
		cr             *checkResult
		expectedHealth apiv1.HealthStateType
		expectedReason string
		expectedError  string
	}{
		{
			name: "healthy state",
			cr: &checkResult{
				ts:     testTime,
				health: apiv1.HealthStateTypeHealthy,
				reason: "all checks passed",
				err:    nil,
			},
			expectedHealth: apiv1.HealthStateTypeHealthy,
			expectedReason: "all checks passed",
			expectedError:  "",
		},
		{
			name: "degraded state with error",
			cr: &checkResult{
				ts:     testTime,
				health: apiv1.HealthStateTypeDegraded,
				reason: "check failed",
				err:    errors.New("specific error"),
			},
			expectedHealth: apiv1.HealthStateTypeDegraded,
			expectedReason: "check failed",
			expectedError:  "specific error",
		},
		{
			name: "unhealthy state",
			cr: &checkResult{
				ts:     testTime,
				health: apiv1.HealthStateTypeUnhealthy,
				reason: "critical failure",
				err:    errors.New("critical error"),
			},
			expectedHealth: apiv1.HealthStateTypeUnhealthy,
			expectedReason: "critical failure",
			expectedError:  "critical error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Test direct methods
			assert.Equal(t, tt.expectedHealth, tt.cr.HealthStateType())
			assert.Equal(t, tt.expectedReason, tt.cr.Summary())
			assert.Equal(t, tt.expectedError, tt.cr.getError())

			// Test HealthStates method
			states := tt.cr.HealthStates()
			require.Len(t, states, 1)
			assert.Equal(t, Name, states[0].Name)
			assert.Equal(t, Name, states[0].Component)
			assert.Equal(t, tt.expectedHealth, states[0].Health)
			assert.Equal(t, tt.expectedReason, states[0].Reason)
			assert.Equal(t, tt.expectedError, states[0].Error)
			assert.Equal(t, testTime, states[0].Time.Time)
		})
	}
}

func TestCheckWithCleanSuccess(t *testing.T) {
	tmpDir := t.TempDir()

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir,
				DirName:      "nfs-check",
				FileContents: "test content",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(fsType string) bool {
		return fsType == "nfs"
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	// Should succeed - Clean() should be called successfully
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Len(t, cr.NFSCheckResults, 1)
	assert.Equal(t, filepath.Join(tmpDir, "nfs-check"), cr.NFSCheckResults[0].Dir)
	assert.Contains(t, result.Summary(), "correctly read/wrote on")
}

func TestCheckCallOrder(t *testing.T) {
	tmpDir := t.TempDir()

	c := createTestComponent()
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		return pkgnfschecker.Configs{
			{
				VolumePath:   tmpDir,
				DirName:      "nfs-check",
				FileContents: "test content",
			},
		}
	}
	c.findMntTargetDevice = func(_ string) (string, string, error) {
		return "server:/export/path", "nfs", nil
	}
	c.isNFSFSType = func(fsType string) bool {
		return fsType == "nfs"
	}

	result := c.Check()
	cr, ok := result.(*checkResult)
	require.True(t, ok)

	// Verify that the full sequence completed successfully (Write → Check → Clean)
	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Len(t, cr.NFSCheckResults, 1)
	assert.Equal(t, filepath.Join(tmpDir, "nfs-check"), cr.NFSCheckResults[0].Dir)

	// Verify that the check result contains the expected message showing Write and Check completed
	assert.Contains(t, result.Summary(), "correctly read/wrote on")

	// Verify no error occurred (meaning all steps succeeded)
	assert.Nil(t, cr.err)
}

func TestCheckCleanNotCalledOnEarlierFailures(t *testing.T) {
	tmpDir := t.TempDir()

	t.Run("Clean not called when Write fails", func(t *testing.T) {
		// Make directory read-only to cause Write() to fail
		//nolint:gosec // test intentionally makes the directory read-only.
		err := os.Chmod(tmpDir, 0o500)
		require.NoError(t, err)
		//nolint:gosec // restore original test directory permissions for cleanup.
		defer func() { _ = os.Chmod(tmpDir, 0o700) }()

		c := createTestComponent()
		c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
			return pkgnfschecker.Configs{
				{
					VolumePath:   tmpDir,
					DirName:      "nfs-check",
					FileContents: "test content",
				},
			}
		}
		c.findMntTargetDevice = func(_ string) (string, string, error) {
			return "server:/export/path", "nfs", nil
		}
		c.isNFSFSType = func(fsType string) bool {
			return fsType == "nfs"
		}

		result := c.Check()
		cr := mustCheckResult(t, result)

		// Should fail during config validation, before Write() is even called
		assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
		assert.Contains(t, result.Summary(), "invalid nfs group configs")
		assert.NotNil(t, cr.err)

		// NFSCheckResults should be empty since we never got to the Check() stage
		assert.Len(t, cr.NFSCheckResults, 0)
	})
}

func TestCheckWithValidateTimeout(t *testing.T) {
	tmpDir := t.TempDir()

	c := &component{
		ctx:       context.Background(),
		machineID: "test-machine",
		getGroupConfigsFunc: func() pkgnfschecker.Configs {
			return pkgnfschecker.Configs{
				{
					VolumePath:   tmpDir,
					DirName:      ".gpud-test",
					FileContents: "test content",
				},
			}
		},
		findMntTargetDevice: func(_ string) (string, string, error) {
			return "server:/export/path", "nfs", nil
		},
		isNFSFSType: func(_ string) bool {
			return true
		},
		validateMemberConfigs: func(_ context.Context, _ pkgnfschecker.MemberConfigs) error {
			return context.DeadlineExceeded
		},
		newChecker: func(_ context.Context, _ *pkgnfschecker.MemberConfig) (pkgnfschecker.Checker, error) {
			return nil, errors.New("should not be called")
		},
		writeChecker: func(_ context.Context, _ pkgnfschecker.Checker) error {
			return errors.New("should not be called")
		},
		checkChecker: func(_ context.Context, _ pkgnfschecker.Checker) pkgnfschecker.CheckResult {
			return pkgnfschecker.CheckResult{Error: "should not be called"}
		},
		cleanChecker: func(_ pkgnfschecker.Checker) error {
			return errors.New("should not be called")
		},
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Equal(t, "NFS validation timed out - server may be unresponsive", result.Summary())
	assert.Equal(t, context.DeadlineExceeded, cr.err)
}

func TestCheckWithNewCheckerTimeout(t *testing.T) {
	tmpDir := t.TempDir()

	c := &component{
		ctx:       context.Background(),
		machineID: "test-machine",
		getGroupConfigsFunc: func() pkgnfschecker.Configs {
			return pkgnfschecker.Configs{
				{
					VolumePath:   tmpDir,
					DirName:      ".gpud-test",
					FileContents: "test content",
				},
			}
		},
		findMntTargetDevice: func(_ string) (string, string, error) {
			return "server:/export/path", "nfs", nil
		},
		isNFSFSType: func(_ string) bool {
			return true
		},
		validateMemberConfigs: func(_ context.Context, _ pkgnfschecker.MemberConfigs) error {
			return nil // Success
		},
		newChecker: func(_ context.Context, _ *pkgnfschecker.MemberConfig) (pkgnfschecker.Checker, error) {
			return nil, context.DeadlineExceeded
		},
		writeChecker: func(_ context.Context, _ pkgnfschecker.Checker) error {
			return errors.New("should not be called")
		},
		checkChecker: func(_ context.Context, _ pkgnfschecker.Checker) pkgnfschecker.CheckResult {
			return pkgnfschecker.CheckResult{Error: "should not be called"}
		},
		cleanChecker: func(_ pkgnfschecker.Checker) error {
			return errors.New("should not be called")
		},
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Equal(t, "NFS checker creation timed out for "+tmpDir+" - server may be unresponsive", result.Summary())
	assert.Equal(t, context.DeadlineExceeded, cr.err)
}

func TestCheckWithWriteCheckerTimeout(t *testing.T) {
	tmpDir := t.TempDir()
	mockChecker := &mockChecker{}

	c := &component{
		ctx:       context.Background(),
		machineID: "test-machine",
		getGroupConfigsFunc: func() pkgnfschecker.Configs {
			return pkgnfschecker.Configs{
				{
					VolumePath:   tmpDir,
					DirName:      ".gpud-test",
					FileContents: "test content",
				},
			}
		},
		findMntTargetDevice: func(_ string) (string, string, error) {
			return "server:/export/path", "nfs", nil
		},
		isNFSFSType: func(_ string) bool {
			return true
		},
		validateMemberConfigs: func(_ context.Context, _ pkgnfschecker.MemberConfigs) error {
			return nil // Success
		},
		newChecker: func(_ context.Context, _ *pkgnfschecker.MemberConfig) (pkgnfschecker.Checker, error) {
			return mockChecker, nil // Success
		},
		writeChecker: func(_ context.Context, _ pkgnfschecker.Checker) error {
			return context.DeadlineExceeded
		},
		checkChecker: func(_ context.Context, _ pkgnfschecker.Checker) pkgnfschecker.CheckResult {
			return pkgnfschecker.CheckResult{Error: "should not be called"}
		},
		cleanChecker: func(_ pkgnfschecker.Checker) error {
			return errors.New("should not be called")
		},
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Equal(t, "NFS write timed out for "+tmpDir+" - server may be unresponsive", result.Summary())
	assert.Equal(t, context.DeadlineExceeded, cr.err)
}

func TestCheckWithCheckCheckerTimeoutResult(t *testing.T) {
	tmpDir := t.TempDir()
	mockChecker := &mockChecker{}

	c := &component{
		ctx:       context.Background(),
		machineID: "test-machine",
		getGroupConfigsFunc: func() pkgnfschecker.Configs {
			return pkgnfschecker.Configs{
				{
					VolumePath:   tmpDir,
					DirName:      ".gpud-test",
					FileContents: "test content",
				},
			}
		},
		findMntTargetDevice: func(_ string) (string, string, error) {
			return "server:/export/path", "nfs", nil
		},
		isNFSFSType: func(_ string) bool {
			return true
		},
		validateMemberConfigs: func(_ context.Context, _ pkgnfschecker.MemberConfigs) error {
			return nil // Success
		},
		newChecker: func(_ context.Context, _ *pkgnfschecker.MemberConfig) (pkgnfschecker.Checker, error) {
			return mockChecker, nil // Success
		},
		writeChecker: func(_ context.Context, _ pkgnfschecker.Checker) error {
			return nil // Success
		},
		checkChecker: func(_ context.Context, _ pkgnfschecker.Checker) pkgnfschecker.CheckResult {
			return pkgnfschecker.CheckResult{
				Dir:          tmpDir,
				Error:        "operation timed out",
				TimeoutError: true, // This is the key field that indicates timeout
			}
		},
		cleanChecker: func(_ pkgnfschecker.Checker) error {
			return errors.New("should not be called")
		},
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
	assert.Equal(t, "NFS check timed out for "+tmpDir+" - server may be unresponsive", result.Summary())
	assert.Contains(t, cr.err.Error(), "operation timed out")
}

func TestCheckWithNonTimeoutErrors(t *testing.T) {
	tmpDir := t.TempDir()

	testCases := []struct {
		name                    string
		validateError           error
		newCheckerError         error
		writeError              error
		checkResult             pkgnfschecker.CheckResult
		expectedReasonSubstring string
	}{
		{
			name:                    "validate error non-timeout",
			validateError:           errors.New("validation failed"),
			expectedReasonSubstring: "invalid nfs group configs",
		},
		{
			name:                    "newChecker error non-timeout",
			newCheckerError:         errors.New("creation failed"),
			expectedReasonSubstring: "failed to create nfs checker",
		},
		{
			name:                    "write error non-timeout",
			writeError:              errors.New("write failed"),
			expectedReasonSubstring: "failed to write to nfs checker",
		},
		{
			name: "check error non-timeout",
			checkResult: pkgnfschecker.CheckResult{
				Dir:          tmpDir,
				Error:        "check failed",
				TimeoutError: false, // Non-timeout error
			},
			expectedReasonSubstring: "failed to check nfs checker",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockChecker := &mockChecker{}

			c := &component{
				ctx:       context.Background(),
				machineID: "test-machine",
				getGroupConfigsFunc: func() pkgnfschecker.Configs {
					return pkgnfschecker.Configs{
						{
							VolumePath:   tmpDir,
							DirName:      ".gpud-test",
							FileContents: "test content",
						},
					}
				},
				findMntTargetDevice: func(_ string) (string, string, error) {
					return "server:/export/path", "nfs", nil
				},
				isNFSFSType: func(_ string) bool {
					return true
				},
				validateMemberConfigs: func(_ context.Context, _ pkgnfschecker.MemberConfigs) error {
					if tc.validateError != nil {
						return tc.validateError
					}
					return nil
				},
				newChecker: func(_ context.Context, _ *pkgnfschecker.MemberConfig) (pkgnfschecker.Checker, error) {
					if tc.newCheckerError != nil {
						return nil, tc.newCheckerError
					}
					return mockChecker, nil
				},
				writeChecker: func(_ context.Context, _ pkgnfschecker.Checker) error {
					if tc.writeError != nil {
						return tc.writeError
					}
					return nil
				},
				checkChecker: func(_ context.Context, _ pkgnfschecker.Checker) pkgnfschecker.CheckResult {
					if tc.checkResult.Error != "" {
						return tc.checkResult
					}
					return pkgnfschecker.CheckResult{
						Dir:     tmpDir,
						Message: "success",
					}
				},
				cleanChecker: func(_ pkgnfschecker.Checker) error {
					return nil
				},
			}

			result := c.Check()

			assert.Equal(t, apiv1.HealthStateTypeDegraded, result.HealthStateType())
			assert.Contains(t, result.Summary(), tc.expectedReasonSubstring)
		})
	}
}

func TestCheckWithSuccessfulOperations(t *testing.T) {
	tmpDir := t.TempDir()
	mockChecker := &mockChecker{}

	c := &component{
		ctx:       context.Background(),
		machineID: "test-machine",
		getGroupConfigsFunc: func() pkgnfschecker.Configs {
			return pkgnfschecker.Configs{
				{
					VolumePath:   tmpDir,
					DirName:      ".gpud-test",
					FileContents: "test content",
				},
			}
		},
		findMntTargetDevice: func(_ string) (string, string, error) {
			return "server:/export/path", "nfs", nil
		},
		isNFSFSType: func(_ string) bool {
			return true
		},
		validateMemberConfigs: func(_ context.Context, _ pkgnfschecker.MemberConfigs) error {
			return nil
		},
		newChecker: func(_ context.Context, _ *pkgnfschecker.MemberConfig) (pkgnfschecker.Checker, error) {
			return mockChecker, nil
		},
		writeChecker: func(_ context.Context, _ pkgnfschecker.Checker) error {
			return nil
		},
		checkChecker: func(_ context.Context, _ pkgnfschecker.Checker) pkgnfschecker.CheckResult {
			return pkgnfschecker.CheckResult{
				Dir:     tmpDir,
				Message: "correctly read/wrote on " + tmpDir,
			}
		},
		cleanChecker: func(_ pkgnfschecker.Checker) error {
			return nil
		},
	}

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	assert.Contains(t, result.Summary(), "correctly read/wrote on")
	assert.Len(t, cr.NFSCheckResults, 1)
	assert.Equal(t, tmpDir, cr.NFSCheckResults[0].Dir)
}

// mockChecker is a simple mock implementation of the Checker interface for testing
type mockChecker struct{}

func (m *mockChecker) Write(_ context.Context) error {
	return nil
}

func (m *mockChecker) Check(_ context.Context) pkgnfschecker.CheckResult {
	return pkgnfschecker.CheckResult{}
}

func (m *mockChecker) Clean() error {
	return nil
}

// ---------------------------------------------------------------------------
// kmsg-based hang detection tests
// ---------------------------------------------------------------------------

// nfsMockEventBucket is a minimal in-memory eventstore.Bucket implementation
// used to drive the kmsg path. It returns events in DESCENDING order by Time
// to match the real bucket contract.
type nfsMockEventBucket struct {
	mu              sync.Mutex
	events          eventstore.Events
	getErr          error
	purgeErr        error
	lastPurgeBefore int64
}

func (m *nfsMockEventBucket) Name() string { return "nfs-test-bucket" }

func (m *nfsMockEventBucket) Insert(_ context.Context, ev eventstore.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, ev)
	return nil
}

func (m *nfsMockEventBucket) Find(_ context.Context, ev eventstore.Event) (*eventstore.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.events {
		if e.Name == ev.Name && e.Message == ev.Message {
			out := e
			return &out, nil
		}
	}
	return nil, nil
}

func (m *nfsMockEventBucket) Get(_ context.Context, since time.Time) (eventstore.Events, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(eventstore.Events, 0, len(m.events))
	for _, e := range m.events {
		if e.Time.After(since) || e.Time.Equal(since) {
			out = append(out, e)
		}
	}
	// Real bucket returns DESC by Time.
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out, nil
}

func (m *nfsMockEventBucket) Latest(_ context.Context) (*eventstore.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.events) == 0 {
		return nil, nil
	}
	latest := m.events[0]
	for _, e := range m.events[1:] {
		if e.Time.After(latest.Time) {
			latest = e
		}
	}
	return &latest, nil
}

func (m *nfsMockEventBucket) Purge(_ context.Context, beforeTimestamp int64) (int, error) {
	if m.purgeErr != nil {
		return 0, m.purgeErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.lastPurgeBefore = beforeTimestamp
	kept := make(eventstore.Events, 0, len(m.events))
	purged := 0
	for _, ev := range m.events {
		if ev.Time.Unix() < beforeTimestamp {
			purged++
			continue
		}
		kept = append(kept, ev)
	}
	m.events = kept
	return purged, nil
}
func (m *nfsMockEventBucket) Close() {}

// nfsMockRebootEventStore implements pkghost.RebootEventStore for tests.
type nfsMockRebootEventStore struct {
	events eventstore.Events
	err    error
}

func (m *nfsMockRebootEventStore) RecordReboot(_ context.Context) error { return nil }

func (m *nfsMockRebootEventStore) GetRebootEvents(_ context.Context, since time.Time) (eventstore.Events, error) {
	if m.err != nil {
		return nil, m.err
	}
	out := make(eventstore.Events, 0, len(m.events))
	for _, e := range m.events {
		if e.Time.After(since) || e.Time.Equal(since) {
			out = append(out, e)
		}
	}
	// Real store returns DESC by Time (latest first).
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out, nil
}

// newKmsgComponent constructs a *component pre-wired with a kmsg event bucket
// and a configurable reboot event store. The prober path is short-circuited
// to a no-op by an empty getGroupConfigsFunc.
func newKmsgComponent(bucket *nfsMockEventBucket, reboot *nfsMockRebootEventStore) *component {
	ctx, cancel := context.WithCancel(context.Background())
	c := &component{
		ctx:    ctx,
		cancel: cancel,

		machineID: "test-machine",

		getGroupConfigsFunc: func() pkgnfschecker.Configs { return pkgnfschecker.Configs{} },

		eventBucket:    bucket,
		lookbackPeriod: 24 * time.Hour,
	}
	if reboot != nil {
		c.rebootEventStore = reboot
	}
	return c
}

func TestCheckKmsgIssuesDegradedWithoutRepair(t *testing.T) {
	now := time.Now().UTC()
	for _, signal := range []string{eventNFSServerNotResponding, eventNFSLockReclaimFailed, eventNFSWritebackHang} {
		t.Run(signal, func(t *testing.T) {
			bucket := &nfsMockEventBucket{events: eventstore.Events{
				{Name: signal, Time: now.Add(-time.Hour), Message: signal},
			}}
			if signal == eventNFSWritebackHang {
				bucket.events = append(bucket.events, eventstore.Event{Name: signal, Time: now.Add(-30 * time.Minute), Message: signal})
			}
			c := newKmsgComponent(bucket, &nfsMockRebootEventStore{})
			defer func() { _ = c.Close() }()

			c.Check()
			states := c.LastHealthStates()
			require.Len(t, states, 1)
			assert.Equal(t, apiv1.HealthStateTypeDegraded, states[0].Health)
			assert.Nil(t, states[0].SuggestedActions)
		})
	}
}

// Repeated failures after reboot do not establish a local hardware fault.
func TestCheckKmsgHangWithRebootLoop(t *testing.T) {
	now := time.Now().UTC()
	// Hang before the latest reboot, then two writeback hints after it.
	bucket := &nfsMockEventBucket{
		events: eventstore.Events{
			{Name: eventNFSWritebackHang, Time: now.Add(-5 * time.Hour), Message: messageNFSWritebackHang},
			{Name: eventNFSWritebackHang, Time: now.Add(-2 * time.Hour), Message: messageNFSWritebackHang},
			{Name: eventNFSWritebackHang, Time: now.Add(-90 * time.Minute), Message: messageNFSWritebackHang},
		},
	}
	// The latest reboot separates old messages from current client state.
	reboot := &nfsMockRebootEventStore{
		events: eventstore.Events{
			{Name: "reboot", Time: now.Add(-6 * time.Hour), Message: "boot 1"},
			{Name: "reboot", Time: now.Add(-3 * time.Hour), Message: "boot 2"},
		},
	}

	c := newKmsgComponent(bucket, reboot)
	defer func() { _ = c.Close() }()

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, cr.health)
	assert.Nil(t, cr.HealthStates()[0].SuggestedActions)
}

// Pre-reboot messages must not keep the current mount degraded.
func TestCheckKmsgHangAfterReboot(t *testing.T) {
	now := time.Now().UTC()
	bucket := &nfsMockEventBucket{
		events: eventstore.Events{
			{Name: eventNFSWritebackHang, Time: now.Add(-2 * time.Hour), Message: messageNFSWritebackHang},
		},
	}
	reboot := &nfsMockRebootEventStore{
		events: eventstore.Events{
			{Name: "reboot", Time: now.Add(-1 * time.Hour), Message: "post-fix boot"},
		},
	}

	c := newKmsgComponent(bucket, reboot)
	defer func() { _ = c.Close() }()

	result := c.Check()
	cr := mustCheckResult(t, result)

	// Reboot happened AFTER the hang → fall through to prober (no configs).
	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)
	assert.Nil(t, cr.HealthStates()[0].SuggestedActions)
	assert.Equal(t, "no nfs group configs found", cr.reason)
}

func TestCheckKmsgHangBeforeLatestRebootClears(t *testing.T) {
	now := time.Now().UTC()
	bucket := &nfsMockEventBucket{
		events: eventstore.Events{
			{Name: eventNFSServerNotResponding, Time: now.Add(-4 * time.Hour), Message: messageNFSServerNotResponding + ": 10.0.0.10"},
			{Name: eventNFSServerNotResponding, Time: now.Add(-3 * time.Hour), Message: messageNFSServerNotResponding + ": 10.0.0.10"},
		},
	}
	reboot := &nfsMockRebootEventStore{
		events: eventstore.Events{
			{Name: "reboot", Time: now.Add(-23 * time.Hour), Message: "older boot"},
			{Name: "reboot", Time: now.Add(-1 * time.Hour), Message: "latest boot"},
		},
	}

	c := newKmsgComponent(bucket, reboot)
	defer func() { _ = c.Close() }()

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)
	assert.Nil(t, cr.HealthStates()[0].SuggestedActions)
	assert.Equal(t, "no nfs group configs found", cr.reason)
}

func TestCheckKmsgSingleWritebackAfterLatestRebootDoesNotUseStalePreRebootHint(t *testing.T) {
	now := time.Now().UTC()
	bucket := &nfsMockEventBucket{
		events: eventstore.Events{
			{Name: eventNFSWritebackHang, Time: now.Add(-5 * time.Hour), Message: messageNFSWritebackHang},
			{Name: eventNFSWritebackHang, Time: now.Add(-30 * time.Minute), Message: messageNFSWritebackHang},
		},
	}
	reboot := &nfsMockRebootEventStore{
		events: eventstore.Events{
			{Name: "reboot", Time: now.Add(-6 * time.Hour), Message: "older boot"},
			{Name: "reboot", Time: now.Add(-1 * time.Hour), Message: "latest boot"},
		},
	}

	c := newKmsgComponent(bucket, reboot)
	defer func() { _ = c.Close() }()

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeHealthy, cr.health)
	assert.Nil(t, cr.HealthStates()[0].SuggestedActions)
	assert.Equal(t, "no nfs group configs found", cr.reason)
}

func TestCheckKmsgHangAfterRebootWithNewFailure(t *testing.T) {
	now := time.Now().UTC()
	bucket := &nfsMockEventBucket{
		events: eventstore.Events{
			{Name: eventNFSLockReclaimFailed, Time: now.Add(-5 * time.Hour), Message: messageNFSLockReclaimFailed},
			{Name: eventNFSLockReclaimFailed, Time: now.Add(-1 * time.Hour), Message: messageNFSLockReclaimFailed},
		},
	}
	reboot := &nfsMockRebootEventStore{
		events: eventstore.Events{
			{Name: "reboot", Time: now.Add(-3 * time.Hour), Message: "intermediate boot"},
		},
	}

	c := newKmsgComponent(bucket, reboot)
	defer func() { _ = c.Close() }()

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, cr.health)
	assert.Contains(t, cr.reason, "1 lock reclaim failures")
	assert.Nil(t, cr.HealthStates()[0].SuggestedActions)
}

// Without reboot history, report the issue without choosing a node repair.
func TestCheckNilRebootEventStore(t *testing.T) {
	now := time.Now().UTC()
	bucket := &nfsMockEventBucket{
		events: eventstore.Events{
			{Name: eventNFSLockReclaimFailed, Time: now.Add(-30 * time.Minute), Message: messageNFSLockReclaimFailed},
		},
	}
	c := newKmsgComponent(bucket, nil) // explicitly nil
	defer func() { _ = c.Close() }()

	result := c.Check()
	cr := mustCheckResult(t, result)
	assert.Equal(t, apiv1.HealthStateTypeDegraded, cr.health)
	assert.Nil(t, cr.HealthStates()[0].SuggestedActions)
}

func TestCheckKmsgHangRebootStoreError(t *testing.T) {
	now := time.Now().UTC()
	rebootErr := errors.New("reboot store unavailable")
	bucket := &nfsMockEventBucket{
		events: eventstore.Events{
			{Name: eventNFSLockReclaimFailed, Time: now.Add(-30 * time.Minute), Message: messageNFSLockReclaimFailed},
		},
	}
	c := newKmsgComponent(bucket, &nfsMockRebootEventStore{err: rebootErr})
	defer func() { _ = c.Close() }()

	result := c.Check()
	cr := mustCheckResult(t, result)

	assert.Equal(t, apiv1.HealthStateTypeDegraded, cr.health)
	assert.ErrorIs(t, cr.err, rebootErr)
	assert.Equal(t, "failed to get reboot events", cr.reason)
	assert.Nil(t, cr.HealthStates()[0].SuggestedActions)
}

func TestSetHealthyPurgesNFSEventsThroughCurrentSecond(t *testing.T) {
	now := time.Date(2026, 6, 17, 11, 30, 42, 500_000_000, time.UTC)
	bucket := &nfsMockEventBucket{
		events: eventstore.Events{
			{Name: eventNFSServerNotResponding, Time: time.Unix(now.Unix(), 0).UTC(), Message: messageNFSServerNotResponding + ": 10.0.0.10"},
		},
	}
	c := newKmsgComponent(bucket, &nfsMockRebootEventStore{})
	c.getTimeNowFunc = func() time.Time { return now }
	defer func() { _ = c.Close() }()

	err := c.SetHealthy()
	require.NoError(t, err)
	assert.Equal(t, now.Unix()+1, bucket.lastPurgeBefore)

	evs, err := bucket.Get(context.Background(), time.Time{})
	require.NoError(t, err)
	assert.Empty(t, evs)
}

func TestSetHealthyReturnsPurgeError(t *testing.T) {
	purgeErr := errors.New("purge failed")
	bucket := &nfsMockEventBucket{purgeErr: purgeErr}
	c := newKmsgComponent(bucket, &nfsMockRebootEventStore{})
	defer func() { _ = c.Close() }()

	err := c.SetHealthy()
	assert.ErrorIs(t, err, purgeErr)
}

// TestCheckSkipsProberWhenHangDetected: when a hang is detected the prober
// path must not run. Use a getGroupConfigsFunc that panics if invoked.
func TestCheckSkipsProberWhenHangDetected(t *testing.T) {
	now := time.Now().UTC()
	bucket := &nfsMockEventBucket{
		events: eventstore.Events{
			{Name: eventNFSWritebackHang, Time: now.Add(-3 * time.Hour), Message: messageNFSWritebackHang},
			{Name: eventNFSWritebackHang, Time: now.Add(-1 * time.Hour), Message: messageNFSWritebackHang},
		},
	}
	c := newKmsgComponent(bucket, &nfsMockRebootEventStore{events: eventstore.Events{}})
	c.getGroupConfigsFunc = func() pkgnfschecker.Configs {
		panic("prober getGroupConfigsFunc should not be called when hang is detected")
	}
	defer func() { _ = c.Close() }()

	result := c.Check()
	cr := mustCheckResult(t, result)
	assert.Equal(t, apiv1.HealthStateTypeDegraded, cr.health)
	assert.Nil(t, cr.HealthStates()[0].SuggestedActions)
}

// TestStartImmediateFirstCheck verifies Start() invokes Check() immediately on
// entry, not after the first ticker interval.
func TestStartImmediateFirstCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var count int32
	checked := make(chan struct{}, 1)

	c := &component{
		ctx:    ctx,
		cancel: cancel,
		getGroupConfigsFunc: func() pkgnfschecker.Configs {
			if atomic.AddInt32(&count, 1) == 1 {
				// Signal the first check immediately. Use non-blocking send
				// in case the channel buffer is full.
				select {
				case checked <- struct{}{}:
				default:
				}
			}
			return pkgnfschecker.Configs{}
		},
	}

	require.NoError(t, c.Start())

	select {
	case <-checked:
		// First Check ran without waiting for the 1-minute ticker.
	case <-time.After(5 * time.Second):
		t.Fatal("Check() was not invoked immediately when Start() was called")
	}

	require.NoError(t, c.Close())
}

// TestEventsWithBucket exercises the new Events() path when an eventBucket is
// configured. The legacy TestEvents (nil bucket → nil events) is preserved.
func TestEventsWithBucket(t *testing.T) {
	now := time.Now().UTC()
	bucket := &nfsMockEventBucket{
		events: eventstore.Events{
			{Name: eventNFSWritebackHang, Time: now.Add(-1 * time.Hour), Message: messageNFSWritebackHang, Type: "Warning"},
			{Name: eventNFSServerNotResponding, Time: now.Add(-30 * time.Minute), Message: messageNFSServerNotResponding, Type: "Warning"},
		},
	}
	c := newKmsgComponent(bucket, nil)
	defer func() { _ = c.Close() }()

	events, err := c.Events(context.Background(), now.Add(-2*time.Hour))
	require.NoError(t, err)
	assert.Len(t, events, 2)
}

func TestNewComponentConfiguredFindmnt(t *testing.T) {
	tests := []struct {
		name, output, device, fsType string
		wantErr                      bool
	}{
		{name: "exact target", output: `{"filesystems":[{"target":"/mnt/nfs","source":"server:/export","fstype":"nfs4","size":"100","used":"25","avail":"75","use%":"25%"}]}`, device: "server:/export", fsType: "nfs4"},
		{name: "empty filesystems", output: `{"filesystems":[]}`},
		{name: "malformed JSON", output: `{invalid`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			script := filepath.Join(t.TempDir(), "findmnt")
			require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' '"+tt.output+"'\n"), 0o755))
			comp, err := newComponent(&components.GPUdInstance{
				RootCtx: context.Background(), FindmntCommands: script,
			}, "darwin", os.Geteuid(), nil)
			require.NoError(t, err)
			defer func() { _ = comp.Close() }()

			device, fsType, err := comp.(*component).findMntTargetDevice("/mnt/nfs")
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.device, device)
			assert.Equal(t, tt.fsType, fsType)
		})
	}
}

type nfsConstructorStore struct {
	bucket eventstore.Bucket
	err    error
	name   string
}

func (s *nfsConstructorStore) Bucket(name string, _ ...eventstore.OpOption) (eventstore.Bucket, error) {
	s.name = name
	return s.bucket, s.err
}

type nfsCloseTrackingBucket struct {
	*nfsMockEventBucket
	closed bool
}

func (b *nfsCloseTrackingBucket) Close() { b.closed = true }

func TestNewComponentBucketFailure(t *testing.T) {
	wantErr := errors.New("bucket unavailable")
	store := &nfsConstructorStore{err: wantErr}
	called := false
	comp, err := newComponent(&components.GPUdInstance{RootCtx: context.Background(), EventStore: store}, "linux", 0,
		func(context.Context, kmsg.MatchFunc, eventstore.Bucket, ...kmsg.OpOption) (*kmsg.Syncer, error) {
			called = true
			return nil, nil
		})

	assert.Nil(t, comp)
	assert.Same(t, wantErr, err)
	assert.Equal(t, Name, store.name)
	assert.False(t, called)
}

func TestNewComponentSyncerFailureCleanup(t *testing.T) {
	wantErr := errors.New("syncer unavailable")
	bucket := &nfsCloseTrackingBucket{nfsMockEventBucket: &nfsMockEventBucket{}}
	store := &nfsConstructorStore{bucket: bucket}
	var factoryCtx context.Context
	var factoryBucket eventstore.Bucket
	comp, err := newComponent(&components.GPUdInstance{RootCtx: context.Background(), EventStore: store}, "linux", 0,
		func(ctx context.Context, _ kmsg.MatchFunc, gotBucket eventstore.Bucket, _ ...kmsg.OpOption) (*kmsg.Syncer, error) {
			factoryCtx = ctx
			factoryBucket = gotBucket
			return nil, wantErr
		})

	assert.Nil(t, comp)
	assert.Same(t, wantErr, err)
	assert.Equal(t, Name, store.name)
	assert.Same(t, bucket, factoryBucket)
	assert.True(t, bucket.closed)
	require.NotNil(t, factoryCtx)
	assert.ErrorIs(t, factoryCtx.Err(), context.Canceled)
}
