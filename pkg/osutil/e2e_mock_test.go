package osutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/leptonai/gpud/e2e/mock"
)

func TestGetMockDirInitializationAndCache(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	const originalPath = "/known/path"
	t.Setenv("PATH", originalPath)

	dir, err := mock.GetMockDir()
	if err != nil {
		t.Fatalf("GetMockDir() error: %v", err)
	}
	if filepath.Dir(dir) != tmpDir {
		t.Fatalf("GetMockDir() = %q, want a directory directly under %q", dir, tmpDir)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat mock directory: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("mock path %q is not a directory", dir)
	}
	wantPath := dir + ":" + originalPath
	if got := os.Getenv("PATH"); got != wantPath {
		t.Errorf("PATH after initialization = %q, want %q", got, wantPath)
	}

	cachedDir, err := mock.GetMockDir()
	if err != nil {
		t.Fatalf("cached GetMockDir() error: %v", err)
	}
	if cachedDir != dir {
		t.Errorf("cached GetMockDir() = %q, want %q", cachedDir, dir)
	}
	if got := os.Getenv("PATH"); got != wantPath {
		t.Errorf("PATH after cached call = %q, want %q", got, wantPath)
	}
}
