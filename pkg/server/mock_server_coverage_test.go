package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	lepconfig "github.com/leptonai/gpud/pkg/config"
	pkgcustomplugins "github.com/leptonai/gpud/pkg/custom-plugins"
	"github.com/leptonai/gpud/pkg/eventstore"
	pkgfirmware "github.com/leptonai/gpud/pkg/firmware"
	"github.com/leptonai/gpud/pkg/log"
	pkgmetadata "github.com/leptonai/gpud/pkg/metadata"
	pkgmetrics "github.com/leptonai/gpud/pkg/metrics"
	pkgmetricsstore "github.com/leptonai/gpud/pkg/metrics/store"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	nvmllib "github.com/leptonai/gpud/pkg/nvidia/nvml/lib"
	pkgsession "github.com/leptonai/gpud/pkg/session"
	"github.com/leptonai/gpud/pkg/sqlite"
)

type nonClosableComponent struct {
	name string
}

func (c *nonClosableComponent) Name() string { return c.name }
func (c *nonClosableComponent) Tags() []string {
	return []string{c.name}
}
func (c *nonClosableComponent) IsSupported() bool { return true }
func (c *nonClosableComponent) Start() error      { return nil }
func (c *nonClosableComponent) Check() components.CheckResult {
	return &mockCheckResult{
		componentName:   c.name,
		healthStateType: apiv1.HealthStateTypeHealthy,
		summary:         "ok",
	}
}
func (c *nonClosableComponent) Events(context.Context, time.Time) (apiv1.Events, error) {
	return nil, nil
}
func (c *nonClosableComponent) LastHealthStates() apiv1.HealthStates { return nil }
func (c *nonClosableComponent) Close() error                         { return nil }

type rebootStoreWithCloseError struct{}

func (r *rebootStoreWithCloseError) RecordReboot(context.Context) error { return nil }
func (r *rebootStoreWithCloseError) GetRebootEvents(context.Context, time.Time) (eventstore.Events, error) {
	return nil, nil
}
func (r *rebootStoreWithCloseError) Close() error { return errors.New("close reboot store failed") }

func TestNew_WithoutPluginSpecs_WithMockey(t *testing.T) {
	for _, tt := range []struct {
		name       string
		content    *string
		managed    bool
		quarantine bool
	}{
		{name: "missing file"},
		{name: "empty file", content: new("")},
		{name: "null profile", content: new("null\n")},
		{name: "empty profile", content: new("[]\n")},
		{name: "managed malformed YAML", managed: true, quarantine: true, content: new("[invalid yaml")},
		{name: "managed missing health plugin", managed: true, quarantine: true, content: new("- plugin_name: missing-health\n  plugin_type: component\n")},
		{name: "managed short interval", managed: true, quarantine: true, content: new("- plugin_name: short-interval\n  plugin_type: component\n  interval: 30s\n  health_state_plugin: {}\n")},
		{name: "managed duplicate names", managed: true, quarantine: true, content: new("- plugin_name: duplicate\n  plugin_type: component\n  health_state_plugin: {}\n- plugin_name: duplicate\n  plugin_type: component\n  health_state_plugin: {}\n")},
		{name: "managed unhealthy init", managed: true, quarantine: true, content: new(`- plugin_name: partial-before-failure
  plugin_type: component
  run_mode: manual
  health_state_plugin: {}
- plugin_name: failing-init
  plugin_type: init
  health_state_plugin:
    steps:
      - name: fail
        run_bash_script:
          content_type: plaintext
          script: exit 1
`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mockey.PatchConvey("GPUd starts without configured plugins", t, func() {
				tmpDir := t.TempDir()
				specsPath := filepath.Join(tmpDir, "gpud.plugins.yaml")
				if tt.content != nil {
					require.NoError(t, os.WriteFile(specsPath, []byte(*tt.content), 0o644))
				}
				t.Setenv(nvmllib.EnvMockAllSuccess, "true")

				// Keep background listeners and session maintenance out of this
				// constructor test; plugin loading uses the real filesystem/parser.
				var startListenerCalled atomic.Bool
				mockey.Mock((*Server).updateToken).To(func(_ *Server, _ context.Context, _ pkgmetrics.Store, _ *UserToken) {}).Build()
				mockey.Mock((*Server).startListener).To(func(_ *Server, _ *lepconfig.Config) {
					startListenerCalled.Store(true)
				}).Build()

				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				cfg := &lepconfig.Config{
					Address:                "127.0.0.1:0",
					DataDir:                tmpDir,
					DBInMemory:             true,
					MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
					EventsRetentionPeriod:  metav1.Duration{Duration: time.Minute},
					Components:             []string{"none"},
					PluginSpecsFile:        specsPath,
					PluginSpecsFileManaged: tt.managed,
				}
				s, err := New(ctx, log.NewNopAuditLogger(), cfg, nil)
				require.NoError(t, err)
				require.NotNil(t, s)
				defer s.Stop()
				require.Empty(t, s.componentsRegistry.All())
				require.Empty(t, s.initRegistry.All())
				if tt.quarantine {
					require.NoFileExists(t, specsPath)
					preserved, err := os.ReadFile(specsPath + ".invalid")
					require.NoError(t, err)
					require.Equal(t, *tt.content, string(preserved))
					// A replacement profile remains writable after quarantine.
					if rejected, err := pkgcustomplugins.LoadSpecs(specsPath + ".invalid"); err == nil {
						updated, err := s.savePluginSpecs(rejected)
						require.ErrorContains(t, err, "previously failed startup")
						require.False(t, updated)
						require.NoFileExists(t, specsPath)
					}
					updated, err := s.savePluginSpecs(pkgcustomplugins.Specs{{PluginName: "corrected", PluginType: pkgcustomplugins.SpecTypeComponent, HealthStatePlugin: &pkgcustomplugins.Plugin{}}})
					require.NoError(t, err)
					require.True(t, updated)
					require.NoError(t, s.loadPluginSpecs(specsPath))
					require.Len(t, s.componentsRegistry.All(), 1)
				}
				require.Eventually(t, startListenerCalled.Load, 2*time.Second, 20*time.Millisecond)
				if tt.content == nil {
					require.NoFileExists(t, specsPath)
				}
			})
		})
	}
}

func TestNew_SuccessPathWithPprofAndPlugins_WithMockey(t *testing.T) {
	mockey.PatchConvey("New covers pprof, plugin specs, init checks, and goroutine startup", t, func() {
		tmpDir, err := os.MkdirTemp("", "gpud-server-new-success-*")
		require.NoError(t, err)
		defer func() { _ = os.RemoveAll(tmpDir) }()

		specsPath := filepath.Join(tmpDir, "plugins.yaml")
		require.NoError(t, os.WriteFile(specsPath, []byte("stub"), 0o644))

		t.Setenv(nvmllib.EnvMockAllSuccess, "true")

		var updateTokenCalled atomic.Bool
		var startListenerCalled atomic.Bool
		var versionFileCalled atomic.Bool

		mockey.Mock((*Server).updateToken).To(func(_ *Server, _ context.Context, _ pkgmetrics.Store, _ *UserToken) {
			updateTokenCalled.Store(true)
		}).Build()
		mockey.Mock((*Server).startListener).To(func(_ *Server, _ *lepconfig.Config) {
			startListenerCalled.Store(true)
		}).Build()
		mockey.Mock(updateFromVersionFile).To(func(_ context.Context, _ int, _ string) {
			versionFileCalled.Store(true)
		}).Build()

		mockey.Mock(pkgcustomplugins.LoadSpecs).To(func(path string) (pkgcustomplugins.Specs, error) {
			if path != specsPath {
				return nil, errors.New("unexpected specs path")
			}
			return pkgcustomplugins.Specs{
				{
					PluginName: "init-plugin",
					PluginType: pkgcustomplugins.SpecTypeInit,
					RunMode:    string(apiv1.RunModeTypeAuto),
				},
				{
					PluginName: "component-plugin",
					PluginType: pkgcustomplugins.SpecTypeComponent,
					RunMode:    string(apiv1.RunModeTypeManual),
				},
			}, nil
		}).Build()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		cfg := &lepconfig.Config{
			Address:                "127.0.0.1:0",
			DataDir:                tmpDir,
			MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
			EventsRetentionPeriod:  metav1.Duration{Duration: time.Minute},
			Components:             []string{"none"},
			DBInMemory:             true,
			SessionToken:           "session-token",
			SessionMachineID:       "session-machine-id",
			SessionEndpoint:        "https://api.example.com",
			PluginSpecsFile:        specsPath,
			Pprof:                  true,
			AutoUpdateExitCode:     0,
			VersionFile:            filepath.Join(tmpDir, "version-file"),
		}

		s, err := New(ctx, log.NewNopAuditLogger(), cfg, nil)
		require.NoError(t, err)
		require.NotNil(t, s)

		assert.Equal(t, "https://"+s.listener.Addr().String(), s.epLocalGPUdServer)
		assert.Equal(t, "127.0.0.1:0", cfg.Address)

		// New returns after the first firmware collection, so the mock GPU's
		// VBIOS is already cached for the first gossip.
		var gpuFirmware []apiv1.MachineFirmware
		for _, fw := range pkgfirmware.Latest() {
			if fw.Component == apiv1.FirmwareComponentGPU {
				gpuFirmware = append(gpuFirmware, fw)
			}
		}
		require.Len(t, gpuFirmware, 1)
		assert.Equal(t, "96.00.00.00.01", gpuFirmware[0].Version)
		assert.Equal(t, []string{"gpu1"}, gpuFirmware[0].InstanceNames)

		require.Eventually(t, func() bool {
			return updateTokenCalled.Load() && startListenerCalled.Load() && versionFileCalled.Load()
		}, 2*time.Second, 20*time.Millisecond)

		s.Stop()
	})
}

func TestNew_SeedMetadataError(t *testing.T) {
	mockey.PatchConvey("in-memory seed failure aborts startup", t, func() {
		mockey.Mock(pkgmetadata.SetMetadataBatch).Return(errors.New("seed failed")).Build()
		cfg := &lepconfig.Config{
			Address: "127.0.0.1:0", DataDir: t.TempDir(), DBInMemory: true,
			MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
			Components:             []string{"none"}, SessionToken: "token",
			SessionMachineID: "machine", SessionEndpoint: "https://api.example.com",
		}
		s, err := New(t.Context(), log.NewNopAuditLogger(), cfg, nil)
		require.Nil(t, s)
		require.ErrorContains(t, err, "failed to seed session credentials: seed failed")
	})
}

func TestNew_MetricsStoreCreationError_WithMockey(t *testing.T) {
	mockey.PatchConvey("New returns error when creating metrics store fails", t, func() {
		tmpDir, err := os.MkdirTemp("", "gpud-server-metrics-store-*")
		require.NoError(t, err)
		defer func() { _ = os.RemoveAll(tmpDir) }()

		t.Setenv(nvmllib.EnvMockAllSuccess, "true")

		mockey.Mock(pkgmetricsstore.NewSQLiteStore).To(func(_ context.Context, _ *sql.DB, _ *sql.DB, _ string) (pkgmetrics.Store, error) {
			return nil, errors.New("metrics store failed")
		}).Build()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		cfg := &lepconfig.Config{
			Address:                "127.0.0.1:0",
			DataDir:                tmpDir,
			MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
			Components:             []string{"none"},
			DBInMemory:             true,
			SessionToken:           "session-token",
			SessionMachineID:       "session-machine-id",
			SessionEndpoint:        "https://api.example.com",
		}

		s, err := New(ctx, log.NewNopAuditLogger(), cfg, nil)
		require.Error(t, err)
		require.Nil(t, s)
		assert.Contains(t, err.Error(), "failed to create metrics store")
	})
}

func TestUpdateToken_PipeReadAndSessionRecreateBranches_WithMockey(t *testing.T) {
	mockey.PatchConvey("updateToken reads token from pipe, restarts session, and handles session create error", t, func() {
		s := &Server{
			stateFile:         lepconfig.StateFilePath(""),
			machineID:         "machine-1",
			epLocalGPUdServer: "https://local",
			fifoPath:          filepath.Join(t.TempDir(), "token.fifo"),
			gpudInstance:      &components.GPUdInstance{},
			session:           &pkgsession.Session{},
		}
		userToken := &UserToken{}

		r, w, err := os.Pipe()
		require.NoError(t, err)
		_, err = w.Write([]byte("old-and-new-notifications"))
		require.NoError(t, err)
		_ = w.Close()

		mockey.Mock(pkgmetadata.ReadSessionCredentials).To(func(_ context.Context, _ *sql.DB) (pkgmetadata.SessionCredentials, error) {
			return pkgmetadata.SessionCredentials{}, errors.New("no db token")
		}).Build()
		mockey.Mock(syscall.Mkfifo).To(func(_ string, _ uint32) error {
			return nil
		}).Build()

		mockey.Mock(os.OpenFile).Return(r, nil).Build()

		mockey.Mock((*Server).readLoginCredentials).Return(pkgmetadata.SessionCredentials{Token: "persisted-token", Endpoint: "example.org", MachineID: "machine"}, nil).Build()

		mockey.Mock((*pkgsession.Session).ReadLoginState).Return(pkgmetadata.SessionCredentials{Token: "persisted-token", Endpoint: "example.org", MachineID: "machine"}, false, nil).Build()

		var sessionStopCalled atomic.Bool
		mockey.Mock((*pkgsession.Session).Stop).To(func(_ *pkgsession.Session) {
			sessionStopCalled.Store(true)
		}).Build()

		var newSessionCalls atomic.Int32
		mockey.Mock(pkgsession.NewSession).To(func(_ context.Context, _, _, _ string, _ ...pkgsession.OpOption) (*pkgsession.Session, error) {
			newSessionCalls.Add(1)
			return nil, errors.New("session create failed")
		}).Build()

		s.updateToken(context.Background(), nil, userToken)

		userToken.mu.RLock()
		defer userToken.mu.RUnlock()
		assert.Empty(t, userToken.userToken)
		assert.False(t, sessionStopCalled.Load(), "failed replacement must preserve the active session")
		assert.Equal(t, int32(1), newSessionCalls.Load())
	})
}

func TestUpdateToken_PipeReadErrorDoesNotReuseInitialToken(t *testing.T) {
	mockey.PatchConvey("updateToken does not recreate a session from a stale token after pipe read error", t, func() {
		s := &Server{
			machineID:         "machine-1",
			epLocalGPUdServer: "https://local",
			fifoPath:          filepath.Join(t.TempDir(), "token.fifo"),
			gpudInstance:      &components.GPUdInstance{},
		}
		userToken := &UserToken{}

		_, w, err := os.Pipe()
		require.NoError(t, err)
		require.NoError(t, w.Close())

		mockey.Mock(pkgmetadata.ReadSessionCredentials).To(func(_ context.Context, _ *sql.DB) (pkgmetadata.SessionCredentials, error) {
			return pkgmetadata.SessionCredentials{Token: "db-token", Endpoint: "example.org", MachineID: "machine"}, nil
		}).Build()
		mockey.Mock(syscall.Mkfifo).To(func(_ string, _ uint32) error {
			return nil
		}).Build()

		mockey.Mock(os.OpenFile).Return(w, nil).Build()

		var tokens []string
		mockey.Mock(pkgsession.NewSession).To(func(_ context.Context, _, _, token string, _ ...pkgsession.OpOption) (*pkgsession.Session, error) {
			tokens = append(tokens, token)
			return nil, errors.New("session create failed")
		}).Build()

		s.updateToken(context.Background(), nil, userToken)

		require.Len(t, tokens, 1)
		assert.Equal(t, "db-token", tokens[0])
	})
}

func TestUpdateToken_PipeReadAndCreateErrors_WithMockey(t *testing.T) {
	t.Run("pipe read error", func(t *testing.T) {
		mockey.PatchConvey("updateToken handles pipe read error path", t, func() {
			s := &Server{
				machineID:         "machine-1",
				epLocalGPUdServer: "https://local",
				fifoPath:          filepath.Join(t.TempDir(), "token.fifo"),
				gpudInstance:      &components.GPUdInstance{},
			}
			userToken := &UserToken{}

			_, w, err := os.Pipe()
			require.NoError(t, err)

			mockey.Mock(pkgmetadata.ReadSessionCredentials).To(func(_ context.Context, _ *sql.DB) (pkgmetadata.SessionCredentials, error) {
				return pkgmetadata.SessionCredentials{}, errors.New("no db token")
			}).Build()
			mockey.Mock(syscall.Mkfifo).To(func(_ string, _ uint32) error {
				return nil
			}).Build()

			mockey.Mock(os.OpenFile).Return(w, nil).Build()

			s.updateToken(context.Background(), nil, userToken)

			userToken.mu.RLock()
			defer userToken.mu.RUnlock()
			assert.Equal(t, "", userToken.userToken)
		})
	})

	t.Run("create error", func(t *testing.T) {
		mockey.PatchConvey("updateToken returns when the FIFO cannot be created", t, func() {
			s := &Server{
				fifoPath:     filepath.Join(t.TempDir(), "token.fifo"),
				gpudInstance: &components.GPUdInstance{},
			}
			userToken := &UserToken{}

			mockey.Mock(pkgmetadata.ReadSessionCredentials).To(func(_ context.Context, _ *sql.DB) (pkgmetadata.SessionCredentials, error) {
				return pkgmetadata.SessionCredentials{}, errors.New("no db token")
			}).Build()
			mockey.Mock(syscall.Mkfifo).To(func(_ string, _ uint32) error {
				return errors.New("mkfifo failed")
			}).Build()

			s.updateToken(context.Background(), nil, userToken)
		})
	})
}

func TestServerStop_Branches_WithMockey(t *testing.T) {
	mockey.PatchConvey("Stop handles session stop, reboot store close error, and fifo close error", t, func() {
		registry := newMockRegistry()
		registry.AddMockComponent(&nonClosableComponent{name: "component"})

		f, err := os.CreateTemp("", "gpud-stop-fifo-*")
		require.NoError(t, err)
		fifoPath := f.Name()
		require.NoError(t, f.Close())
		defer func() { _ = os.Remove(fifoPath) }()

		var sessionStopCalled atomic.Bool
		mockey.Mock((*pkgsession.Session).Stop).To(func(_ *pkgsession.Session) {
			sessionStopCalled.Store(true)
		}).Build()

		s := &Server{
			session:            &pkgsession.Session{},
			componentsRegistry: registry,
			gpudInstance: &components.GPUdInstance{
				RebootEventStore: &rebootStoreWithCloseError{},
			},
			fifo:     f,
			fifoPath: "",
		}

		s.Stop()
		assert.True(t, sessionStopCalled.Load())
	})
}

func TestGenerateSelfSignedCert_ErrorBranches_WithMockey(t *testing.T) {
	t.Run("generate key error", func(t *testing.T) {
		mockey.PatchConvey("generateSelfSignedCert returns key generation error", t, func() {
			mockey.Mock(ecdsa.GenerateKey).To(func(_ elliptic.Curve, _ io.Reader) (*ecdsa.PrivateKey, error) {
				return nil, errors.New("generate key failed")
			}).Build()

			s := &Server{}
			_, err := s.generateSelfSignedCert()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "generate key failed")
		})
	})

	t.Run("create certificate error", func(t *testing.T) {
		mockey.PatchConvey("generateSelfSignedCert returns certificate creation error", t, func() {
			mockey.Mock(x509.CreateCertificate).To(func(_ io.Reader, _ *x509.Certificate, _ *x509.Certificate, _ any, _ any) ([]byte, error) {
				return nil, errors.New("create cert failed")
			}).Build()

			s := &Server{}
			_, err := s.generateSelfSignedCert()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "create cert failed")
		})
	})

	t.Run("marshal private key error", func(t *testing.T) {
		mockey.PatchConvey("generateSelfSignedCert returns private key marshal error", t, func() {
			mockey.Mock(x509.MarshalECPrivateKey).To(func(_ *ecdsa.PrivateKey) ([]byte, error) {
				return nil, errors.New("marshal private key failed")
			}).Build()

			s := &Server{}
			_, err := s.generateSelfSignedCert()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "marshal private key failed")
		})
	})

	t.Run("x509 key pair error", func(t *testing.T) {
		mockey.PatchConvey("generateSelfSignedCert returns x509 key pair error", t, func() {
			mockey.Mock(tls.X509KeyPair).To(func(_, _ []byte) (tls.Certificate, error) {
				return tls.Certificate{}, errors.New("x509 key pair failed")
			}).Build()

			s := &Server{}
			_, err := s.generateSelfSignedCert()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "x509 key pair failed")
		})
	})
}

func TestWriteToken_StatErrorBranch_WithMockey(t *testing.T) {
	mockey.PatchConvey("WriteToken returns stat error for non-not-exist failure", t, func() {
		mockey.Mock(os.Lstat).To(func(_ string) (os.FileInfo, error) {
			return nil, errors.New("stat failed")
		}).Build()

		err := WriteToken("token", "/tmp/non-existent-fifo")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to stat fifo file")
	})
}

func TestTokenHandoffReloadsCommittedCredentials(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux named FIFO polling")
	}
	mockey.PatchConvey("legacy FIFO writes notify the server of a committed login", t, func() {
		dir := t.TempDir()
		db, err := sqlite.Open(lepconfig.StateFilePath(dir))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		require.NoError(t, pkgmetadata.CreateTableMetadata(ctx, db))
		save := func(c pkgmetadata.SessionCredentials) {
			t.Helper()
			require.NoError(t, pkgmetadata.SetMetadataBatch(ctx, db, map[string]string{
				pkgmetadata.MetadataKeyMachineID: c.MachineID, pkgmetadata.MetadataKeyEndpoint: c.Endpoint,
				pkgmetadata.MetadataKeyToken: c.Token, pkgmetadata.MetadataKeyMachineProof: c.MachineProof,
			}))
		}
		first := pkgmetadata.SessionCredentials{MachineID: "first", Endpoint: "first.example", Token: "first-token", MachineProof: "first-proof"}
		latest := pkgmetadata.SessionCredentials{MachineID: "next", Endpoint: "next.example", Token: strings.Repeat("t", 5000), MachineProof: "next-proof"}
		save(first)
		runtimeDB, err := sqlite.Open(":memory:")
		require.NoError(t, err)
		require.NoError(t, pkgmetadata.CreateTableMetadata(ctx, runtimeDB))
		s := &Server{dbRW: runtimeDB, dbRO: runtimeDB, dbInMemory: true, dataDir: dir, fifoPath: lepconfig.FifoFilePath(dir)}
		seen := make(chan pkgmetadata.SessionCredentials, 8)
		startReading := make(chan struct{})
		mockey.Mock((*Server).replaceSession).To(func(_ *Server, ctx context.Context, c pkgmetadata.SessionCredentials, _ pkgmetrics.Store) bool {
			seen <- c
			if c == first {
				select {
				case <-startReading:
				case <-ctx.Done():
				}
			}
			return true
		}).Build()
		done := make(chan struct{})
		go func() { defer close(done); s.updateToken(ctx, nil, &UserToken{}) }()
		defer func() { cancel(); s.Stop(); <-done }()
		expect := func(want pkgmetadata.SessionCredentials) {
			t.Helper()
			select {
			case got := <-seen:
				require.Equal(t, want, got)
			case <-ctx.Done():
				t.Fatal("timed out waiting for session")
			}
		}
		expect(first)
		save(latest)
		// Queue two obsolete notifications before the reader runs, then send a
		// credential larger than its buffer. All wakeups refer to the same login.
		require.NoError(t, WriteToken("older", s.fifoPath))
		require.NoError(t, WriteToken("old", s.fifoPath))
		close(startReading)
		require.NoError(t, WriteToken(latest.Token, s.fifoPath))
		expect(latest)
		final := pkgmetadata.SessionCredentials{MachineID: "final", Endpoint: "final.example", Token: "last-token", MachineProof: "last-proof"}
		save(final)
		require.NoError(t, WriteToken(final.Token, s.fifoPath))
		for {
			select {
			case got := <-seen:
				if got == final {
					return
				}
				require.Equal(t, latest, got)
			case <-ctx.Done():
				t.Fatal("timed out waiting for final session")
			}
		}
	})
}

func TestExternalLoginAfterRuntimeTokenRotation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fresh   bool
		restart bool
	}{
		{name: "duplicate wakeup"},
		{name: "new login reuses token", fresh: true},
		{name: "duplicate wakeup after restart", restart: true},
		{name: "new login reuses token after restart", fresh: true, restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockey.PatchConvey(tc.name, t, func() {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				dir := t.TempDir()
				loginDB, err := sqlite.Open(lepconfig.StateFilePath(dir))
				require.NoError(t, err)
				defer func() { _ = loginDB.Close() }()
				runtimeFile := ":memory:"
				if tc.restart {
					runtimeFile = filepath.Join(dir, "custom.sqlite")
				}
				runtimeDB, err := sqlite.Open(runtimeFile)
				require.NoError(t, err)
				defer func() { _ = runtimeDB.Close() }()
				for _, db := range []*sql.DB{loginDB, runtimeDB} {
					require.NoError(t, pkgmetadata.CreateTableMetadata(ctx, db))
				}
				login := pkgmetadata.SessionCredentials{MachineID: "machine", Endpoint: "example.org", Token: "initial", MachineProof: "proof", LoginID: "first"}
				require.NoError(t, login.Store(ctx, loginDB))
				if tc.restart {
					require.NoError(t, login.Store(ctx, runtimeDB))
					require.NoError(t, login.RotateToken(ctx, runtimeDB, "rotated"))
				}
				reader, writer, err := os.Pipe()
				require.NoError(t, err)
				defer func() { _ = reader.Close(); _ = writer.Close() }()
				mockey.Mock((*Server).openTokenFIFO).Return(reader, nil).Build()
				var installs int
				ready := make(chan struct{})
				mockey.Mock((*Server).replaceSession).To(func(_ *Server, _ context.Context, _ pkgmetadata.SessionCredentials, _ pkgmetrics.Store) bool {
					installs++
					if installs == 1 {
						close(ready)
					}
					return true
				}).Build()
				s := &Server{dbInMemory: !tc.restart, stateFile: runtimeFile, dataDir: dir, dbRO: runtimeDB, dbRW: runtimeDB}
				done := make(chan struct{})
				go func() { defer close(done); s.updateToken(ctx, nil, &UserToken{}) }()
				defer func() { _ = writer.Close(); <-done }()
				select {
				case <-ready:
				case <-ctx.Done():
					t.Fatal("session did not start")
				}
				if !tc.restart {
					require.NoError(t, login.RotateToken(ctx, runtimeDB, "rotated"))
				}
				if tc.fresh {
					require.NoError(t, pkgmetadata.SetMetadata(ctx, loginDB, pkgmetadata.MetadataKeyLoginID, "second"))
				}
				_, err = writer.Write([]byte("notification"))
				require.NoError(t, err)
				require.NoError(t, writer.Close())
				<-done
				token, err := pkgmetadata.ReadToken(ctx, runtimeDB)
				require.NoError(t, err)
				if tc.fresh {
					require.Equal(t, 2, installs)
					require.Equal(t, "initial", token)
				} else {
					require.Equal(t, 1, installs)
					require.Equal(t, "rotated", token)
				}
			})
		})
	}
}

func TestCustomStateLoadsLoginBeforeFIFONotification(t *testing.T) {
	login := pkgmetadata.SessionCredentials{MachineID: "machine", Endpoint: "example.org", Token: "registered", LoginID: "current"}
	rotated := login
	rotated.Token = "rotated"
	missingToken := login
	missingToken.Token = ""
	previous := rotated
	previous.LoginID = "previous"
	legacy := rotated
	legacy.LoginID = ""

	for _, tc := range []struct {
		name         string
		stored, want pkgmetadata.SessionCredentials
	}{
		{"first startup", pkgmetadata.SessionCredentials{}, login},
		{"login while stopped", previous, login},
		{"same login after rotation", rotated, rotated},
		{"same login missing runtime token", missingToken, login},
		{"independently configured state", legacy, legacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockey.PatchConvey(tc.name, t, func() {
				ctx := t.Context()
				dir := t.TempDir()
				openState := func(path string) *sql.DB {
					t.Helper()
					db, err := sqlite.Open(path)
					require.NoError(t, err)
					t.Cleanup(func() { _ = db.Close() })
					require.NoError(t, pkgmetadata.CreateTableMetadata(ctx, db))
					return db
				}
				path := filepath.Join(dir, "custom.sqlite")
				runtimeDB := openState(path)
				if tc.stored != (pkgmetadata.SessionCredentials{}) {
					require.NoError(t, tc.stored.Store(ctx, runtimeDB))
				}
				require.NoError(t, login.Store(ctx, openState(lepconfig.StateFilePath(dir))))
				s := &Server{stateFile: path, dataDir: dir, dbRO: runtimeDB, dbRW: runtimeDB}
				reader, writer, err := os.Pipe()
				require.NoError(t, err)
				defer func() { _ = reader.Close() }()
				require.NoError(t, writer.Close()) // No login notification is pending.
				mockey.Mock((*Server).openTokenFIFO).Return(reader, nil).Build()
				var sessions []pkgmetadata.SessionCredentials
				mockey.Mock((*Server).replaceSession).To(func(_ *Server, _ context.Context, creds pkgmetadata.SessionCredentials, _ pkgmetrics.Store) bool {
					sessions = append(sessions, creds)
					return true
				}).Build()
				s.updateToken(ctx, nil, &UserToken{})
				require.Equal(t, []pkgmetadata.SessionCredentials{tc.want}, sessions)
				got, err := pkgmetadata.ReadSessionCredentials(ctx, runtimeDB)
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			})
		})
	}
}

func newIsolatedConstructorConfig(t *testing.T) (*lepconfig.Config, context.Context) {
	t.Helper()
	t.Setenv(nvmllib.EnvMockAllSuccess, "true")
	mockey.Mock((*Server).updateToken).To(func(_ *Server, _ context.Context, _ pkgmetrics.Store, _ *UserToken) {}).Build()
	mockey.Mock((*Server).startListener).To(func(_ *Server, _ *lepconfig.Config) {}).Build()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dir := t.TempDir()
	return &lepconfig.Config{
		Address: "127.0.0.1:0", DataDir: dir, DBInMemory: true,
		MetricsRetentionPeriod: metav1.Duration{Duration: time.Minute},
		EventsRetentionPeriod:  metav1.Duration{Duration: time.Minute},
		Components:             []string{"none"}, PluginSpecsFile: filepath.Join(dir, "plugins.yaml"),
	}, ctx
}

func TestNewWithListener_CertificateError(t *testing.T) {
	mockey.PatchConvey("certificate failure closes the listener", t, func() {
		cfg, ctx := newIsolatedConstructorConfig(t)
		mockey.Mock(nvidianvml.NewWithExitOnSuccessfulLoad).Return(nvidianvml.NewNoOp(), nil).Build()
		sentinel := errors.New("certificate failed")
		mockey.Mock((*Server).generateSelfSignedCert).Return(tls.Certificate{}, sentinel).Build()
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = listener.Close() }()
		s, err := NewWithListener(ctx, log.NewNopAuditLogger(), cfg, nil, listener)
		require.Nil(t, s)
		require.ErrorIs(t, err, sentinel)
		require.ErrorContains(t, err, "failed to generate tls cert")
		require.ErrorIs(t, listener.Close(), net.ErrClosed)
	})
}

func TestNew_UnmanagedMalformedPluginSpecs(t *testing.T) {
	mockey.PatchConvey("unmanaged malformed plugin specs fail startup without quarantine", t, func() {
		cfg, ctx := newIsolatedConstructorConfig(t)
		content := []byte("[invalid yaml")
		require.NoError(t, os.WriteFile(cfg.PluginSpecsFile, content, 0o644))
		cfg.PluginSpecsFileManaged = false
		s, err := New(ctx, log.NewNopAuditLogger(), cfg, nil)
		require.Error(t, err)
		require.Nil(t, s)
		actual, err := os.ReadFile(cfg.PluginSpecsFile)
		require.NoError(t, err)
		require.Equal(t, content, actual)
		require.NoFileExists(t, cfg.PluginSpecsFile+".invalid")
	})
}
