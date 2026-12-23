package common

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
)

func TestDataDirOverride(t *testing.T) {
	contextForDir := func(t *testing.T, dir string) *cli.Context {
		t.Helper()
		flags := flag.NewFlagSet("test", flag.ContinueOnError)
		flags.String("data-dir", "", "")
		require.NoError(t, flags.Set("data-dir", dir))
		return cli.NewContext(nil, flags, nil)
	}

	t.Run("creates directory and derives paths", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "nested", "data")
		ctx := contextForDir(t, dir)

		resolved, err := ResolveDataDir(ctx)
		require.NoError(t, err)
		assert.Equal(t, dir, resolved)
		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.True(t, info.IsDir())

		state, err := StateFileFromContext(ctx)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "gpud.state"), state)
		version, err := VersionFileFromContext(ctx, "", false)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "target_version"), version)
		version, err = VersionFileFromContext(ctx, "custom-version", true)
		require.NoError(t, err)
		assert.Equal(t, "custom-version", version)
	})

	t.Run("file as parent returns errors", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(parent, []byte("block"), 0600))
		ctx := contextForDir(t, filepath.Join(parent, "data"))

		dir, err := ResolveDataDir(ctx)
		assert.Error(t, err)
		assert.Empty(t, dir)
		state, err := StateFileFromContext(ctx)
		assert.Error(t, err)
		assert.Empty(t, state)
		for _, flagSet := range []bool{false, true} {
			version, err := VersionFileFromContext(ctx, "custom-version", flagSet)
			assert.Error(t, err)
			assert.Empty(t, version)
		}
	})
}

func TestResolveDataDir(t *testing.T) {
	t.Run("nil context uses default", func(t *testing.T) {
		dir, err := ResolveDataDir(nil)
		require.NoError(t, err)
		assert.NotEmpty(t, dir)
	})
}

func TestStateFileFromContext(t *testing.T) {
	t.Run("nil context returns valid state file path", func(t *testing.T) {
		path, err := StateFileFromContext(nil)
		require.NoError(t, err)
		assert.NotEmpty(t, path)
		assert.Contains(t, path, "gpud.state")
	})
}

func TestVersionFileFromContext(t *testing.T) {
	t.Run("nil context with flag set returns flag value", func(t *testing.T) {
		customPath := "/custom/version/file"
		path, err := VersionFileFromContext(nil, customPath, true)
		require.NoError(t, err)
		assert.Equal(t, customPath, path)
	})

	t.Run("nil context without flag set returns default", func(t *testing.T) {
		path, err := VersionFileFromContext(nil, "", false)
		require.NoError(t, err)
		assert.NotEmpty(t, path)
		assert.Contains(t, path, "target_version")
	})
}
