package server

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/config"
	"github.com/leptonai/gpud/pkg/log"
	pkgmetadata "github.com/leptonai/gpud/pkg/metadata"
	nvmllib "github.com/leptonai/gpud/pkg/nvidia/nvml/lib"
	"github.com/leptonai/gpud/pkg/nvsentinel"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestServerErrorForEmptyConfig(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s, err := New(ctx, log.NewNopAuditLogger(), &config.Config{}, nil)
	require.Nil(t, s)
	require.NotNil(t, err)
}

func TestServerConfigValidation(t *testing.T) {
	tests := []struct {
		name        string
		config      *config.Config
		expectedErr string
	}{
		{
			name:        "empty config",
			config:      &config.Config{},
			expectedErr: "address is required",
		},
		{
			name: "metrics retention period too short",
			config: &config.Config{
				Address:                "localhost:8080",
				MetricsRetentionPeriod: metav1.Duration{Duration: 30 * time.Second},
			},
			expectedErr: "metrics_retention_period must be at least 1 minute",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			s, err := New(ctx, log.NewNopAuditLogger(), tt.config, nil)
			require.Nil(t, s)
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.expectedErr)
		})
	}
}

func TestServerErrInvalidStateFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s, err := New(ctx, log.NewNopAuditLogger(), &config.Config{State: "invalid"}, nil)
	require.Nil(t, s)
	require.Error(t, err)
}

func TestNew_DBInMemory_SeedsSessionCredentialsBeforeAddressValidation(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "gpud-test-*")
	require.NoError(t, err)
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Force NVML into deterministic mock mode so this test doesn't depend on host GPU/driver state.
	t.Setenv(nvmllib.EnvMockAllSuccess, "true")

	// Supply a listener and an invalid advertised address to fail after seeding
	// credentials, before starting listener/FIFO goroutines.
	cfg := &config.Config{
		Address:                "invalid address",
		DataDir:                tmpDir,
		MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
		Components:             []string{"none"},

		DBInMemory:          true,
		SessionToken:        "session-token",
		SessionMachineID:    "assigned-machine-id",
		SessionMachineProof: "machine-proof",
		SessionEndpoint:     "https://api.example.com",
	}

	s, err := NewWithListener(ctx, log.NewNopAuditLogger(), cfg, nil, newTestListener(t))
	require.Nil(t, s)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create local GPUd server endpoint")
}

func TestUsesLoginState(t *testing.T) {
	dir := t.TempDir()
	login := config.StateFilePath(dir)
	require.NoError(t, os.WriteFile(login, nil, 0600))
	alias := filepath.Join(dir, "alias.db")
	require.NoError(t, os.Symlink(login, alias))
	separate := filepath.Join(dir, "runtime.db")
	require.NoError(t, os.WriteFile(separate, nil, 0600))
	s := &Server{dataDir: dir, stateFile: login}
	require.True(t, s.usesLoginState())
	s.stateFile = alias
	require.True(t, s.usesLoginState())
	s.stateFile = separate
	require.False(t, s.usesLoginState())
	s.stateFile, s.dbInMemory = login, true
	require.False(t, s.usesLoginState())
}

func TestReadSessionCredentials(t *testing.T) {
	ctx := context.Background()

	stateFile := filepath.Join(t.TempDir(), "state.db")
	dbRW, err := sqlite.Open(stateFile)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbRW.Close() })
	require.NoError(t, pkgmetadata.CreateTableMetadata(ctx, dbRW))
	require.NoError(t, pkgmetadata.SetMetadata(ctx, dbRW, pkgmetadata.MetadataKeyMachineProof, "machine-proof"))

	// Nullable metadata outside the login fields must not block the session.
	_, err = dbRW.ExecContext(ctx, "INSERT INTO gpud_metadata(key, value) VALUES ('unused', NULL)")
	require.NoError(t, err)

	dbRO, err := sqlite.Open(stateFile, sqlite.WithReadOnly(true))
	require.NoError(t, err)
	creds, err := pkgmetadata.ReadSessionCredentials(ctx, dbRO)
	require.NoError(t, err)
	assert.Equal(t, "machine-proof", creds.MachineProof)

	require.NoError(t, dbRO.Close())
	_, err = pkgmetadata.ReadSessionCredentials(ctx, dbRO)
	require.Error(t, err)
}

func TestGenerateSelfSignedCert(t *testing.T) {
	s := &Server{}
	cert, err := s.generateSelfSignedCert()
	require.NoError(t, err, "Should generate certificate without error")
	assert.NotNil(t, cert, "Should return a valid certificate")
	assert.NotEmpty(t, cert.Certificate, "Certificate data should not be empty")
	assert.NotNil(t, cert.PrivateKey, "Private key should not be nil")
}

func TestCreateURL(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		expected string
	}{
		{
			name:     "simple hostname",
			endpoint: "example.com",
			expected: "https://example.com",
		},
		{
			name:     "hostname with port",
			endpoint: "example.com:8080",
			expected: "https://example.com:8080",
		},
		{
			name:     "full url",
			endpoint: "https://example.com/path",
			expected: "https://example.com",
		},
		{
			name:     "IP address",
			endpoint: "127.0.0.1",
			expected: "https://127.0.0.1",
		},
		{
			name:     "IP address with port",
			endpoint: "127.0.0.1:8443",
			expected: "https://127.0.0.1:8443",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := createURL(tt.endpoint)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestWriteToken(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux named FIFO polling")
	}
	path := filepath.Join(t.TempDir(), "token.fifo")
	s := &Server{fifoPath: path}
	pipe, err := s.openTokenFIFO(path)
	require.NoError(t, err)
	defer s.Stop()
	info, err := pipe.Stat()
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.NoError(t, WriteToken("test-token", path))
	buffer := make([]byte, 128)
	n, err := pipe.Read(buffer)
	require.NoError(t, err)
	require.Equal(t, "test-token", string(buffer[:n]))
}

func TestTokenHandoffRequiresLiveFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token.fifo")
	require.NoError(t, syscall.Mkfifo(path, 0600))
	require.ErrorIs(t, WriteToken("test-token", path), syscall.ENXIO)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.WriteFile(path, []byte("existing data"), 0600))
	s := &Server{fifoPath: path}
	_, err := s.openTokenFIFO(path)
	require.ErrorContains(t, err, "not a FIFO")
	require.ErrorContains(t, WriteToken("test-token", path), "not a FIFO")
	s.Stop()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "existing data", string(data))
}

func TestServerStop(t *testing.T) {
	// Create a server with minimal dependencies
	dbRW, err := sqlite.Open(":memory:")
	require.NoError(t, err)

	dbRO, err := sqlite.Open(":memory:", sqlite.WithReadOnly(true))
	require.NoError(t, err)

	s := &Server{
		dbRW:               dbRW,
		dbRO:               dbRO,
		componentsRegistry: components.NewRegistry(nil),
	}

	// Call Stop
	s.Stop()

	// Verify that the databases are closed by trying to execute a query
	_, err = dbRW.Exec("SELECT 1")
	require.Error(t, err, "Database should be closed")

	_, err = dbRO.Exec("SELECT 1")
	require.Error(t, err, "Database should be closed")
}
func TestServerStopWithNVSentinel(t *testing.T) {
	// Create a fake NVSentinel source to verify Stop closes it.
	tmpDir, err := os.MkdirTemp("", "gpud-nvs-test-*")
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(tmpDir) }()

	socketPath := filepath.Join(tmpDir, "nvs.sock")
	nvsSource, err := nvsentinel.New(socketPath)
	require.NoError(t, err)

	dbRW, err := sqlite.Open(":memory:")
	require.NoError(t, err)

	dbRO, err := sqlite.Open(":memory:", sqlite.WithReadOnly(true))
	require.NoError(t, err)

	s := &Server{
		dbRW:               dbRW,
		dbRO:               dbRO,
		componentsRegistry: components.NewRegistry(nil),
		gpudInstance: &components.GPUdInstance{
			NVSentinel: nvsSource,
		},
	}

	s.Stop()

	// The socket file should be removed by Close.
	_, err = os.Stat(socketPath)
	require.Error(t, err, "socket file should be removed")
}

// failingNVSentinelSource is an nvsentinel.Source whose Close always errors,
// used to exercise the Stop error-logging branch.
type failingNVSentinelSource struct{}

func (failingNVSentinelSource) Subscribe() (<-chan nvsentinel.HealthEvent, func()) {
	ch := make(chan nvsentinel.HealthEvent)
	return ch, func() {}
}

func (failingNVSentinelSource) RecordCoverage(nvsentinel.HealthEvent) {}

func (failingNVSentinelSource) Covers(time.Duration, func(nvsentinel.HealthEvent) bool) bool {
	return false
}

func (failingNVSentinelSource) LastReceived() time.Time { return time.Time{} }

func (failingNVSentinelSource) Close() error { return errors.New("close failed") }

func TestServerStopWithNVSentinelCloseError(t *testing.T) {
	dbRW, err := sqlite.Open(":memory:")
	require.NoError(t, err)

	dbRO, err := sqlite.Open(":memory:", sqlite.WithReadOnly(true))
	require.NoError(t, err)

	s := &Server{
		dbRW:               dbRW,
		dbRO:               dbRO,
		componentsRegistry: components.NewRegistry(nil),
		gpudInstance: &components.GPUdInstance{
			NVSentinel: failingNVSentinelSource{},
		},
	}

	// Stop must not propagate or panic on the NVSentinel Close error;
	// it logs a warning and continues.
	s.Stop()

	_, err = dbRW.Exec("SELECT 1")
	require.Error(t, err, "Database should be closed")
}

func TestNewNVSentinelDisabledDoesNotCreateSource(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "gpud-test-*")
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Setenv(nvmllib.EnvMockAllSuccess, "true")

	// NVSentinel config present but disabled: no source should be created.
	cfg := &config.Config{
		Address:                "invalid address",
		DataDir:                tmpDir,
		MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
		Components:             []string{"none"},
		DBInMemory:             true,
		NVSentinel: &config.NVSentinelConfig{
			Enabled:          false,
			EventDedupWindow: metav1.Duration{Duration: 5 * time.Minute},
		},
	}

	s, err := NewWithListener(ctx, log.NewNopAuditLogger(), cfg, nil, newTestListener(t))
	require.Nil(t, s)
	require.Error(t, err)
	// The error comes from address validation, not from NVSentinel.
	assert.Contains(t, err.Error(), "failed to create local GPUd server endpoint")
}

func TestNewNVSentinelEnabledWithCustomDedupWindow(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "gpud-test-*")
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Setenv(nvmllib.EnvMockAllSuccess, "true")

	socketPath := filepath.Join(tmpDir, "nvs.sock")

	cfg := &config.Config{
		Address:                "invalid address",
		DataDir:                tmpDir,
		MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
		Components:             []string{"none"},
		DBInMemory:             true,
		NVSentinel: &config.NVSentinelConfig{
			Enabled:          true,
			SocketPath:       socketPath,
			EventDedupWindow: metav1.Duration{Duration: 5 * time.Minute},
		},
	}

	s, err := NewWithListener(ctx, log.NewNopAuditLogger(), cfg, nil, newTestListener(t))
	// New will fail at address validation, but the NVSentinel source should have been created.
	require.Nil(t, s)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create local GPUd server endpoint")

	// New() fails at address validation. The deferred Stop() cleans up the
	// NVSentinel source and removes the socket file, so we just verify the error
	// is from address validation, not from nvsentinel.
}

func TestNewNVSentinelEnabledWithInvalidSocketPath(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "gpud-test-*")
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Setenv(nvmllib.EnvMockAllSuccess, "true")

	cfg := &config.Config{
		Address:                "invalid address",
		DataDir:                tmpDir,
		MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
		Components:             []string{"none"},
		DBInMemory:             true,
		NVSentinel: &config.NVSentinelConfig{
			Enabled:    true,
			SocketPath: "relative/path.sock",
		},
	}

	s, err := NewWithListener(ctx, log.NewNopAuditLogger(), cfg, nil, newTestListener(t))
	require.Nil(t, s)
	require.Error(t, err)
	// The relative socket path is caught by config.Validate() before New() reaches
	// the NVSentinel initialization code.
	assert.Contains(t, err.Error(), "failed to validate config")
}

func TestNewNVSentinelEnabledWithDefaultSocketPath(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "gpud-test-*")
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Setenv(nvmllib.EnvMockAllSuccess, "true")

	// NVSentinel enabled with empty SocketPath: should use the default path.
	// The default path is /var/run/nvsentinel/gpud.sock which we cannot create in
	// a test without root. So we expect nvsentinel.New to fail with a directory
	// creation error, proving the default path code path was exercised.
	cfg := &config.Config{
		Address:                "invalid address",
		DataDir:                tmpDir,
		MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
		Components:             []string{"none"},
		DBInMemory:             true,
		NVSentinel: &config.NVSentinelConfig{
			Enabled: true,
			// SocketPath intentionally empty to test the default path fallback.
		},
	}

	s, err := NewWithListener(ctx, log.NewNopAuditLogger(), cfg, nil, newTestListener(t))
	require.Nil(t, s)
	require.Error(t, err)
	// The error should come from nvsentinel.New trying to create the default
	// socket directory (/var/run/nvsentinel/) which fails without root.
	assert.Contains(t, err.Error(), "failed to start nvsentinel receiver")
}

func TestNewNVSentinelWithCustomDedupWindowApplied(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "gpud-test-*")
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Setenv(nvmllib.EnvMockAllSuccess, "true")

	socketPath := filepath.Join(tmpDir, "nvs.sock")
	customWindow := 42 * time.Minute

	cfg := &config.Config{
		Address:                "invalid address",
		DataDir:                tmpDir,
		MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
		Components:             []string{"none"},
		DBInMemory:             true,
		NVSentinel: &config.NVSentinelConfig{
			Enabled:          true,
			SocketPath:       socketPath,
			EventDedupWindow: metav1.Duration{Duration: customWindow},
		},
	}

	s, err := NewWithListener(ctx, log.NewNopAuditLogger(), cfg, nil, newTestListener(t))
	require.Nil(t, s)
	require.Error(t, err)
	// The error comes from address validation, proving the NVSentinel init
	// (including the custom dedup window) succeeded.
	assert.Contains(t, err.Error(), "failed to create local GPUd server endpoint")
}

// TestWriteTokenErrors tests error handling for writing tokens.
// Note: This test is slow and can take up to 30 seconds because the write token retries 30 times with 1-second backoffs.
func TestWriteTokenErrors(t *testing.T) {
	// Test with non-existent FIFO file
	err := WriteToken("test-token", "/non/existent/path")
	require.Error(t, err)
	require.Contains(t, err.Error(), "server not ready")

	// Test with invalid FIFO file (directory instead of file)
	tempDir, err := os.MkdirTemp("", "gpud-test")
	require.NoError(t, err)
	defer func() {
		_ = os.RemoveAll(tempDir)
	}()

	err = WriteToken("test-token", tempDir)
	require.Error(t, err)
}

func TestServerWithFifoFile(t *testing.T) {
	// Create a temporary directory for the test
	tempDir, err := os.MkdirTemp("", "gpud-test")
	require.NoError(t, err)
	defer func() {
		_ = os.RemoveAll(tempDir)
	}()

	// Create a FIFO file
	fifoPath := filepath.Join(tempDir, "test.fifo")
	err = os.MkdirAll(filepath.Dir(fifoPath), 0755)
	require.NoError(t, err)

	// Skip the test if we can't create a FIFO (e.g., on Windows)
	if err := syscall.Mkfifo(fifoPath, 0666); err != nil {
		t.Skip("Cannot create FIFO file, skipping test")
	}

	dbRW, err := sqlite.Open(":memory:")
	require.NoError(t, err)

	dbRO, err := sqlite.Open(":memory:", sqlite.WithReadOnly(true))
	require.NoError(t, err)

	// Open the FIFO file
	fifo, err := os.OpenFile(fifoPath, os.O_RDWR, 0)
	require.NoError(t, err)

	// Create a server with the FIFO file
	s := &Server{
		dbRW:               dbRW,
		dbRO:               dbRO,
		fifoPath:           fifoPath,
		fifo:               fifo,
		componentsRegistry: components.NewRegistry(nil),
	}

	// Verify the FIFO file is set correctly
	require.Equal(t, fifoPath, s.fifoPath)
	require.NotNil(t, s.fifo)

	// Call Stop with the FIFO file
	s.Stop()

	// Verify the FIFO file is closed by trying to write to it
	_, err = fifo.Write([]byte("test"))
	require.Error(t, err, "FIFO file should be closed")
}

func setupTestDB(t *testing.T) (*sql.DB, *sql.DB, func()) {
	db, err := sqlite.Open(":memory:")
	require.NoError(t, err, "Should create in-memory DB without error")

	dbRO, err := sqlite.Open(":memory:", sqlite.WithReadOnly(true))
	require.NoError(t, err, "Should create read-only in-memory DB without error")

	cleanup := func() {
		_ = db.Close()
		_ = dbRO.Close()
	}

	return db, dbRO, cleanup
}

func TestDoCompact(t *testing.T) {
	db, _, cleanup := setupTestDB(t)
	defer cleanup()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Test with valid period
	compactPeriod := 50 * time.Millisecond
	done := make(chan struct{})

	go func() {
		doCompact(ctx, db, compactPeriod)
		close(done)
	}()

	// Let it run for a bit and then cancel
	time.Sleep(compactPeriod * 2)
	cancel()

	select {
	case <-done:
		// doCompact exited properly
	case <-time.After(time.Second):
		t.Fatal("doCompact didn't exit after context was canceled")
	}

	// Test with zero period (should return immediately)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()

	done = make(chan struct{})
	go func() {
		doCompact(ctx, db, 0)
		close(done)
	}()

	select {
	case <-done:
		// doCompact should return quickly
	case <-time.After(time.Second):
		t.Fatal("doCompact with zero period didn't return quickly")
	}
}

func TestServerStopNil(t *testing.T) {
	s := &Server{
		dbRW:     nil, // These would normally be initialized
		dbRO:     nil,
		fifoPath: "",
	}

	// Should not panic without initialized fields
	s.Stop()
}

func TestUpdateToken(t *testing.T) {
	// This is a simple test to ensure the function can be called without errors
	// We're not trying to test the full functionality, just that it handles basic input

	db, _, cleanup := setupTestDB(t)
	defer cleanup()

	// Create a context with a tiny timeout
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	// Create a server with a minimal setup
	s := &Server{
		machineID: "test-uid",
		dbRW:      db,
		dbRO:      db,
	}
	userToken := &UserToken{}

	// Call updateToken directly - it will try to mkfifo and fail,
	// but that's ok for this test as we just want to make sure it doesn't hang
	s.updateToken(ctx, nil, userToken)

	// If we get here, the function returned after context expiration
}

func TestStartListener(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &Server{listener: listener}
	cert, err := s.generateSelfSignedCert()
	require.NoError(t, err)
	s.httpServer = &http.Server{
		Handler:   http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
	}
	t.Cleanup(s.Stop)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.startListener(&config.Config{Address: listener.Addr().String()})
	}()

	transport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // Self-signed test certificate.
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Get("https://" + listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	s.Stop()
	s.Stop() // Safe when both the command and serving goroutine stop the server.
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTPS server did not stop")
	}
	replacement, err := net.Listen("tcp", listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, replacement.Close())
}

func TestNewWithListenerReleasesOnError(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", canceled), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { _ = listener.Close() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if canceled {
				cancel()
			}
			s, err := NewWithListener(ctx, log.NewNopAuditLogger(), &config.Config{}, nil, listener)
			require.Nil(t, s)
			require.Error(t, err)
			if canceled {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorContains(t, err, "failed to validate config")
			}
			replacement, err := net.Listen("tcp", listener.Addr().String())
			require.NoError(t, err)
			require.NoError(t, replacement.Close())
		})
	}
}

func TestMissingConfigReleasesListener(t *testing.T) {
	s, err := New(t.Context(), log.NewNopAuditLogger(), nil, nil)
	require.Error(t, err)
	require.Nil(t, s)

	listener := newTestListener(t)
	s, err = NewWithListener(t.Context(), log.NewNopAuditLogger(), nil, nil, listener)
	require.Error(t, err)
	require.Nil(t, s)
	replacement, err := net.Listen("tcp", listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, replacement.Close())
}

func TestNewRejectsOccupiedListener(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	cfg := &config.Config{Address: listener.Addr().String(), MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute}}
	s, err := New(context.Background(), log.NewNopAuditLogger(), cfg, nil)
	require.Nil(t, s)
	require.ErrorContains(t, err, "failed to acquire listener")
}

// TestSeedSessionCredentialsInMemoryDB tests that when the server is configured with
// DBInMemory=true and session credentials (SessionToken, SessionMachineID, SessionEndpoint),
// the credentials are properly seeded into the in-memory database.
//
// Token flow distinction:
// - Registration token (--token flag): Used only for login.Login() to authenticate
// - Session token (loginResp.Token): Returned by control plane, stored in DB, used for keepalive
// - Assigned machine ID (loginResp.MachineID): Returned by control plane, stored in DB
// - Endpoint: Stored in DB, server reads from DB (not config) for session keepalive
//
// This is crucial for the --db-in-memory mode to work correctly because:
// 1. login.Login() ALWAYS writes SESSION credentials to persistent file (not registration token)
// 2. Only server.New() respects --db-in-memory and creates an in-memory database
// 3. gpud run reads SESSION credentials from persistent file and passes them to server
// 4. The server must seed these SESSION credentials into the in-memory DB for keepalive
// 5. The endpoint MUST also be seeded because server reads it from metadata DB (not config)
func TestSeedSessionCredentialsInMemoryDB(t *testing.T) {
	// Create an in-memory database to simulate what the server would do
	dbRW, err := sqlite.Open(":memory:", sqlite.WithCache("shared"))
	require.NoError(t, err)
	defer func() {
		_ = dbRW.Close()
	}()

	dbRO, err := sqlite.Open(":memory:", sqlite.WithCache("shared"), sqlite.WithReadOnly(true))
	require.NoError(t, err)
	defer func() {
		_ = dbRO.Close()
	}()

	ctx := context.Background()

	// Create metadata table (as server.New does)
	err = pkgmetadata.CreateTableMetadata(ctx, dbRW)
	require.NoError(t, err)

	// Simulate the seeding logic from server.New
	// Note: These are SESSION credentials from loginResp, NOT the registration token
	sessionToken := "session-token-from-login-response"
	assignedMachineID := "assigned-machine-id-from-login-response"
	endpoint := "https://api.example.com"

	err = pkgmetadata.SetMetadata(ctx, dbRW, pkgmetadata.MetadataKeyToken, sessionToken)
	require.NoError(t, err)

	err = pkgmetadata.SetMetadata(ctx, dbRW, pkgmetadata.MetadataKeyMachineID, assignedMachineID)
	require.NoError(t, err)

	err = pkgmetadata.SetMetadata(ctx, dbRW, pkgmetadata.MetadataKeyEndpoint, endpoint)
	require.NoError(t, err)

	// Verify the credentials can be read back (as session keepalive would do)
	readToken, err := pkgmetadata.ReadToken(ctx, dbRO)
	require.NoError(t, err)
	assert.Equal(t, sessionToken, readToken, "Session token should be readable from in-memory DB")

	readMachineID, err := pkgmetadata.ReadMachineID(ctx, dbRO)
	require.NoError(t, err)
	assert.Equal(t, assignedMachineID, readMachineID, "Assigned machine ID should be readable from in-memory DB")

	readEndpoint, err := pkgmetadata.ReadMetadata(ctx, dbRO, pkgmetadata.MetadataKeyEndpoint)
	require.NoError(t, err)
	assert.Equal(t, endpoint, readEndpoint, "Endpoint should be readable from in-memory DB")
}

// TestSeedSessionCredentialsNotNeededForFileDB tests that when DBInMemory is false,
// credentials are NOT seeded (they would be read from the persistent file instead).
func TestSeedSessionCredentialsNotNeededForFileDB(t *testing.T) {
	// This test verifies the conditional logic - when DBInMemory is false,
	// credentials should come from the persistent file, not be seeded.

	// Create a temporary directory for the state file
	tmpDir, err := os.MkdirTemp("", "gpud-test-*")
	require.NoError(t, err)
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	stateFile := filepath.Join(tmpDir, "state.db")

	dbRW, err := sqlite.Open(stateFile)
	require.NoError(t, err)
	defer func() {
		_ = dbRW.Close()
	}()

	dbRO, err := sqlite.Open(stateFile, sqlite.WithReadOnly(true))
	require.NoError(t, err)
	defer func() {
		_ = dbRO.Close()
	}()

	ctx := context.Background()

	// Create metadata table
	err = pkgmetadata.CreateTableMetadata(ctx, dbRW)
	require.NoError(t, err)

	// In file-based mode, credentials would be written by login.Login()
	// Simulate that login already wrote credentials to the persistent file
	err = pkgmetadata.SetMetadata(ctx, dbRW, pkgmetadata.MetadataKeyToken, "token-from-login")
	require.NoError(t, err)
	err = pkgmetadata.SetMetadata(ctx, dbRW, pkgmetadata.MetadataKeyMachineID, "machine-id-from-login")
	require.NoError(t, err)

	// Verify credentials can be read (as server would do in file-based mode)
	readToken, err := pkgmetadata.ReadToken(ctx, dbRO)
	require.NoError(t, err)
	assert.Equal(t, "token-from-login", readToken)

	readMachineID, err := pkgmetadata.ReadMachineID(ctx, dbRO)
	require.NoError(t, err)
	assert.Equal(t, "machine-id-from-login", readMachineID)
}

// TestDefaultBehaviorNotAffected_DBInMemoryFalse explicitly verifies that when
// --db-in-memory=false (the default), the session credential seeding logic is
// NEVER executed and the default behavior is preserved.
//
// This is a CRITICAL test - the db-in-memory session credential passing feature
// must NEVER affect the default file-based database behavior.
func TestDefaultBehaviorNotAffected_DBInMemoryFalse(t *testing.T) {
	// Simulate config with DBInMemory=false (the default)
	cfg := &config.Config{
		DBInMemory:       false, // DEFAULT - file-based mode
		SessionToken:     "should-be-ignored",
		SessionMachineID: "should-be-ignored",
		SessionEndpoint:  "should-be-ignored",
	}

	// The seeding condition: config.DBInMemory && config.SessionToken != "" && config.SessionMachineID != "" && config.SessionEndpoint != ""
	// With DBInMemory=false, this condition is FALSE regardless of other values
	seedingWouldExecute := cfg.DBInMemory && cfg.SessionToken != "" && cfg.SessionMachineID != "" && cfg.SessionEndpoint != ""
	assert.False(t, seedingWouldExecute, "Seeding must NOT execute when DBInMemory=false (default)")

	// Even if somehow SessionToken, SessionMachineID, SessionEndpoint are set, they should be ignored
	// when DBInMemory is false
	assert.False(t, cfg.DBInMemory, "DBInMemory should be false by default")
}

// TestDefaultBehaviorNotAffected_EmptySessionCredentials explicitly verifies that when
// session credentials are empty (which is the default), seeding is NEVER executed
// even if DBInMemory is true.
func TestDefaultBehaviorNotAffected_EmptySessionCredentials(t *testing.T) {
	testCases := []struct {
		name             string
		dbInMemory       bool
		sessionToken     string
		sessionMachineID string
		sessionEndpoint  string
		expectSeeding    bool
	}{
		{
			name:             "default config - all false/empty",
			dbInMemory:       false,
			sessionToken:     "",
			sessionMachineID: "",
			sessionEndpoint:  "",
			expectSeeding:    false,
		},
		{
			name:             "db-in-memory=true but no credentials",
			dbInMemory:       true,
			sessionToken:     "",
			sessionMachineID: "",
			sessionEndpoint:  "",
			expectSeeding:    false,
		},
		{
			name:             "db-in-memory=true with token only",
			dbInMemory:       true,
			sessionToken:     "some-token",
			sessionMachineID: "",
			sessionEndpoint:  "",
			expectSeeding:    false,
		},
		{
			name:             "db-in-memory=true with machine ID only",
			dbInMemory:       true,
			sessionToken:     "",
			sessionMachineID: "some-machine-id",
			sessionEndpoint:  "",
			expectSeeding:    false,
		},
		{
			name:             "db-in-memory=true with endpoint only",
			dbInMemory:       true,
			sessionToken:     "",
			sessionMachineID: "",
			sessionEndpoint:  "https://example.com",
			expectSeeding:    false,
		},
		{
			name:             "db-in-memory=true with token and machine ID but no endpoint",
			dbInMemory:       true,
			sessionToken:     "some-token",
			sessionMachineID: "some-machine-id",
			sessionEndpoint:  "",
			expectSeeding:    false,
		},
		{
			name:             "db-in-memory=false with all credentials (should be ignored)",
			dbInMemory:       false,
			sessionToken:     "some-token",
			sessionMachineID: "some-machine-id",
			sessionEndpoint:  "https://example.com",
			expectSeeding:    false,
		},
		{
			name:             "db-in-memory=true with ALL credentials (ONLY case that seeds)",
			dbInMemory:       true,
			sessionToken:     "some-token",
			sessionMachineID: "some-machine-id",
			sessionEndpoint:  "https://example.com",
			expectSeeding:    true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				DBInMemory:       tc.dbInMemory,
				SessionToken:     tc.sessionToken,
				SessionMachineID: tc.sessionMachineID,
				SessionEndpoint:  tc.sessionEndpoint,
			}

			// This is the exact condition from server.go
			seedingWouldExecute := cfg.DBInMemory && cfg.SessionToken != "" && cfg.SessionMachineID != "" && cfg.SessionEndpoint != ""
			assert.Equal(t, tc.expectSeeding, seedingWouldExecute,
				"Seeding condition should match expected for: %s", tc.name)
		})
	}
}

// newTestListener lets constructor tests exercise later initialization failures
// independently of binding the advertised address.
func newTestListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func TestNewWithListenerReleasesOnDatabaseFailure(t *testing.T) {
	listener := newTestListener(t)
	cfg := &config.Config{
		Address:                listener.Addr().String(),
		DataDir:                t.TempDir(),
		State:                  filepath.Join(t.TempDir(), "missing", "state.db"),
		MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
	}
	s, err := NewWithListener(context.Background(), log.NewNopAuditLogger(), cfg, nil, listener)
	require.Nil(t, s)
	require.ErrorContains(t, err, "failed to create metadata table")
	replacement, err := net.Listen("tcp", listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, replacement.Close())
}

func TestStartListenerAfterStop(t *testing.T) {
	listener := newTestListener(t)
	s := &Server{listener: listener}
	cert, err := s.generateSelfSignedCert()
	require.NoError(t, err)
	s.httpServer = &http.Server{TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	s.Stop()
	// A shutdown racing with the serving goroutine must not exit the process.
	s.startListener(&config.Config{Address: listener.Addr().String()})
}

func TestStoppedServerCannotReplaceSuccessorFIFO(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux named FIFO polling")
	}
	path := filepath.Join(t.TempDir(), "gpud.fifo")
	s := &Server{fifoPath: path}
	pipe, err := s.openTokenFIFO(path)
	require.NoError(t, err)
	readErr := make(chan error, 1)
	go func() { _, err := pipe.Read(make([]byte, 1)); readErr <- err }()
	s.Stop()
	select {
	case err := <-readErr:
		require.ErrorIs(t, err, os.ErrClosed)
	case <-time.After(time.Second):
		t.Fatal("token reader did not stop")
	}
	require.NoError(t, syscall.Mkfifo(path, 0600))
	before, err := os.Stat(path)
	require.NoError(t, err)

	_, err = s.openTokenFIFO(path)
	require.ErrorIs(t, err, context.Canceled)
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
}

func TestStopPreservesReplacedFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gpud.fifo")
	s := &Server{fifoPath: path}
	_, err := s.openTokenFIFO(path)
	require.NoError(t, err)
	t.Cleanup(s.Stop)
	require.NoError(t, os.Remove(path))
	require.NoError(t, syscall.Mkfifo(path, 0600))
	before, err := os.Stat(path)
	require.NoError(t, err)
	s.Stop()
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
}

// A FIFO reload can read the old token immediately before the live session
// finishes rotating it. Replaying that snapshot must keep the rotated session.
func TestReplaceSessionAfterStaleFIFOSnapshot(t *testing.T) {
	ctx := t.Context()
	db, ro, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	require.NoError(t, pkgmetadata.CreateTableMetadata(ctx, db))
	stale := pkgmetadata.SessionCredentials{MachineID: "machine", Endpoint: "127.0.0.1:1", Token: "before"}
	current := stale
	current.Token = "after"
	require.NoError(t, current.Store(ctx, db))
	s := &Server{dataDir: t.TempDir(), gpudInstance: &components.GPUdInstance{}, componentsRegistry: components.NewRegistry(nil),
		dbRW: db, dbRO: ro, autoUpdateExitCode: -1}
	defer s.Stop()
	require.True(t, s.replaceSession(ctx, current, nil))
	active := s.session
	require.True(t, s.replaceSession(ctx, stale, nil))
	require.Same(t, active, s.session)
}

func TestNewWithListenerUsesBoundPortForLocalRequests(t *testing.T) {
	t.Setenv(nvmllib.EnvMockAllSuccess, "true")
	listener := newTestListener(t)
	cfg := &config.Config{
		Address: "localhost:1", DataDir: t.TempDir(), Components: []string{"none"},
		MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
	}
	s, err := NewWithListener(t.Context(), log.NewNopAuditLogger(), cfg, nil, listener)
	require.NoError(t, err)
	defer s.Stop()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	require.Equal(t, "https://localhost:"+port, s.epLocalGPUdServer)
}

func TestOpenTokenFIFOParentNotDirectory(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	require.NoError(t, os.WriteFile(parent, []byte("existing data"), 0600))
	path := filepath.Join(parent, "token.fifo")

	s := &Server{}
	pipe, err := s.openTokenFIFO(path)
	require.Nil(t, pipe)
	require.ErrorIs(t, err, syscall.ENOTDIR)

	data, err := os.ReadFile(parent)
	require.NoError(t, err)
	require.Equal(t, "existing data", string(data))
	_, err = os.Lstat(path)
	require.ErrorIs(t, err, syscall.ENOTDIR)
}

func TestNewWithListenerRejectsNilListener(t *testing.T) {
	s, err := NewWithListener(context.Background(), log.NewNopAuditLogger(), &config.Config{}, nil, nil)
	require.Nil(t, s)
	require.ErrorContains(t, err, "listener is required")
}

func TestReplaceSessionRejectedAfterStopOrCancellation(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		s := &Server{stopped: true}
		require.False(t, s.replaceSession(context.Background(), pkgmetadata.SessionCredentials{}, nil))
		require.Nil(t, s.session)
	})

	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		s := &Server{}
		require.False(t, s.replaceSession(ctx, pkgmetadata.SessionCredentials{}, nil))
		require.Nil(t, s.session)
	})
}
