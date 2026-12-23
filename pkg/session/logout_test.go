package session

import (
	"context"
	"errors"
	"testing"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/pkg/config"
	pkghost "github.com/leptonai/gpud/pkg/host"
	"github.com/leptonai/gpud/pkg/metadata"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestProcessLogout(t *testing.T) {
	mockey.PatchConvey("logout purges metadata before reporting stop failure", t, func() {
		ctx := context.Background()
		sessionCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		dir := t.TempDir()
		stateFile := config.StateFilePath(dir)
		db, err := sqlite.Open(stateFile)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		require.NoError(t, metadata.CreateTableMetadata(ctx, db))
		require.NoError(t, metadata.SetMetadata(ctx, db, metadata.MetadataKeyMachineID, "machine-123"))
		require.NoError(t, db.Close())

		stopErr := errors.New("stop failed")
		stopCalls := 0
		var stopCtx context.Context
		mockey.Mock(pkghost.Stop).To(func(gotCtx context.Context, _ ...pkghost.OpOption) error {
			stopCalls++
			stopCtx = gotCtx
			checkDB, openErr := sqlite.Open(stateFile)
			require.NoError(t, openErr)
			defer func() { _ = checkDB.Close() }()
			value, readErr := metadata.ReadMetadata(ctx, checkDB, metadata.MetadataKeyMachineID)
			require.NoError(t, readErr)
			assert.Empty(t, value)
			return stopErr
		}).Build()

		s := &Session{ctx: sessionCtx, dataDir: dir}
		response := &Response{}
		restartExitCode := 0
		async := s.processRequest(ctx, "logout-request", Request{Method: "logout"}, response, &restartExitCode)

		assert.False(t, async)
		assert.Equal(t, stopErr.Error(), response.Error)
		assert.Equal(t, 1, stopCalls)
		assert.Same(t, sessionCtx, stopCtx)

		db, err = sqlite.Open(stateFile)
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		value, err := metadata.ReadMetadata(ctx, db, metadata.MetadataKeyMachineID)
		require.NoError(t, err)
		assert.Empty(t, value)
	})
}

func TestProcessLogoutMetadataPurgeError(t *testing.T) {
	mockey.PatchConvey("logout does not stop when metadata purge fails", t, func() {
		ctx := context.Background()
		stopCalls := 0
		mockey.Mock(pkghost.Stop).To(func(context.Context, ...pkghost.OpOption) error {
			stopCalls++
			return nil
		}).Build()

		s := &Session{ctx: ctx, dataDir: t.TempDir()}
		response := &Response{}
		s.processLogout(ctx, response)

		assert.Contains(t, response.Error, "no such table: gpud_metadata")
		assert.Zero(t, stopCalls)
	})
}
