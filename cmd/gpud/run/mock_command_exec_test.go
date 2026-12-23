//go:build linux

package run

import (
	"context"
	"errors"
	"flag"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"

	componentssxid "github.com/leptonai/gpud/components/accelerator/nvidia/sxid"
	componentsxid "github.com/leptonai/gpud/components/accelerator/nvidia/xid"
	"github.com/leptonai/gpud/pkg/config"
	gpudmanager "github.com/leptonai/gpud/pkg/gpud-manager"
	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/login"
	gpudserver "github.com/leptonai/gpud/pkg/server"
	pkgsystemd "github.com/leptonai/gpud/pkg/systemd"
)

type cliFlagValues struct {
	stringFlags   map[string]string
	boolFlags     map[string]bool
	intFlags      map[string]int
	durationFlags map[string]time.Duration
}

func newTestCLIContext(t *testing.T, values cliFlagValues) *cli.Context {
	t.Helper()

	set := flag.NewFlagSet("gpud-test", flag.ContinueOnError)

	set.String("log-level", "", "")
	set.String("log-file", "", "")
	set.String("data-dir", "", "")
	set.Bool("db-in-memory", false, "")
	set.Bool("experimental-health-validation", false, "")
	set.Int("gpu-count", 0, "")
	set.String("endpoint", "", "")
	set.String("token", "", "")
	set.String("machine-id", "", "")
	set.Bool("machine-id-overwrite", false, "")
	set.String("region", "", "")
	set.Bool("refresh-session-token", false, "")
	set.Bool("require-nvidia-driver", false, "")
	set.String("listen-address", "127.0.0.1:0", "")
	set.Bool("pprof", false, "")
	set.Duration("metrics-retention-period", 0, "")
	set.Duration("retention-period", 0, "")
	set.Duration("events-retention-period", 0, "")
	set.Bool("enable-auto-update", false, "")
	set.Int("auto-update-exit-code", 0, "")
	set.String("version-file", "", "")
	set.String("plugin-specs-file", "", "")
	set.Bool("plugin-specs-file-managed", false, "")
	set.Bool("skip-session-update-config", false, "")
	set.String("infiniband-class-root-dir", "", "")
	set.String("infiniband-exclude-devices", "", "")
	set.String("components", "", "")
	set.String("infiniband-expected-port-states", "", "")
	set.String("nvlink-expected-link-states", "", "")
	set.String("nfs-checker-configs", "", "")
	set.Int("xid-reboot-threshold", 0, "")
	set.String("xid-thresholds", "", "")
	set.String("sxid-thresholds", "", "")
	set.Duration("xid-lookback-period", 0, "")
	set.Duration("sxid-lookback-period", 0, "")
	set.Int("threshold-celsius-slowdown-margin", 0, "")
	set.String("gpu-uuids-with-row-remapping-pending", "", "")
	set.String("gpu-uuids-with-row-remapping-failed", "", "")
	set.String("gpu-uuids-with-hw-slowdown", "", "")
	set.String("gpu-uuids-with-hw-slowdown-thermal", "", "")
	set.String("gpu-uuids-with-hw-slowdown-power-brake", "", "")
	set.String("gpu-uuids-with-gpu-lost", "", "")
	set.String("gpu-uuids-with-gpu-requires-reset", "", "")
	set.String("gpu-uuids-with-fabric-state-health-summary-unhealthy", "", "")
	set.String("gpu-product-name", "", "")
	set.Bool("nvml-device-get-devices-error", false, "")

	for key, val := range values.stringFlags {
		require.NoError(t, set.Set(key, val))
	}
	for key, val := range values.boolFlags {
		require.NoError(t, set.Set(key, strconv.FormatBool(val)))
	}
	for key, val := range values.intFlags {
		require.NoError(t, set.Set(key, strconv.Itoa(val)))
	}
	for key, val := range values.durationFlags {
		require.NoError(t, set.Set(key, val.String()))
	}

	app := cli.NewApp()
	return cli.NewContext(app, set, nil)
}

func TestCommand_RejectsInvalidLogLevel(t *testing.T) {
	t.Setenv("GPUD_TOKEN", "")
	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{"log-level": "invalid-level"},
	})

	err := Command(ctx)
	require.ErrorContains(t, err, "invalid-level")
}

func TestCommand_SuccessPath(t *testing.T) {
	tmpDir := t.TempDir()

	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{
			"log-level":                              "info",
			"log-file":                               filepath.Join(tmpDir, "gpud.log"),
			"data-dir":                               tmpDir,
			"endpoint":                               "https://control-plane.example.com",
			"token":                                  "registration-token",
			"machine-id":                             "machine-123",
			"listen-address":                         "127.0.0.1:0",
			"region":                                 "eu-north-1",
			"version-file":                           filepath.Join(tmpDir, "target_version"),
			"plugin-specs-file":                      filepath.Join(tmpDir, "plugins.json"),
			"infiniband-class-root-dir":              "/sys/class/infiniband",
			"infiniband-exclude-devices":             "mlx5_0, mlx5_1",
			"components":                             "nvidia,xid",
			"infiniband-expected-port-states":        `{"at_least_ports":2,"at_least_rate":100}`,
			"nvlink-expected-link-states":            `{"at_least_gpus_with_all_links_feature_enabled":1}`,
			"nfs-checker-configs":                    `[{"volume_path":"/tmp","dir_name":".gpud-nfs","file_contents":"ok"}]`,
			"gpu-uuids-with-row-remapping-pending":   "GPU-AAA,GPU-BBB",
			"gpu-uuids-with-row-remapping-failed":    "GPU-CCC",
			"gpu-uuids-with-hw-slowdown":             "GPU-DDD",
			"gpu-uuids-with-hw-slowdown-thermal":     "GPU-EEE",
			"gpu-uuids-with-hw-slowdown-power-brake": "GPU-FFF",
			"gpu-uuids-with-gpu-lost":                "GPU-GGG",
			"gpu-uuids-with-gpu-requires-reset":      "GPU-HHH",
			"gpu-uuids-with-fabric-state-health-summary-unhealthy": "GPU-III",
			"gpu-product-name": "H100-SXM",
		},
		boolFlags: map[string]bool{
			"machine-id-overwrite":           true,
			"plugin-specs-file-managed":      true,
			"refresh-session-token":          true,
			"experimental-health-validation": true,
			"pprof":                          true,
			"enable-auto-update":             true,
			"skip-session-update-config":     true,
			"nvml-device-get-devices-error":  true,
		},
		intFlags: map[string]int{
			"gpu-count":                         4,
			"auto-update-exit-code":             42,
			"xid-reboot-threshold":              5,
			"threshold-celsius-slowdown-margin": 10,
		},
		durationFlags: map[string]time.Duration{
			"metrics-retention-period": 5 * time.Minute,
			"events-retention-period":  14 * 24 * time.Hour,
		},
	})

	mockey.PatchConvey("Command success path", t, func() {
		var receivedCfg *config.Config

		var receivedLoginCfg login.LoginConfig
		mockey.Mock(login.Login).To(func(ctx context.Context, cfg login.LoginConfig) error {
			receivedLoginCfg = cfg
			return nil
		}).Build()
		mockey.Mock(recordLoginSuccessState).To(func(ctx context.Context, dataDir string) error {
			return nil
		}).Build()
		mockey.Mock(gpudmanager.New).To(func(dataDir string) (*gpudmanager.Manager, error) {
			return &gpudmanager.Manager{}, nil
		}).Build()
		mockey.Mock((*gpudmanager.Manager).Start).To(func(_ *gpudmanager.Manager, _ context.Context) error {
			return nil
		}).Build()
		mockey.Mock(gpudserver.NewWithListener).To(func(_ context.Context, _ log.AuditLogger, cfg *config.Config, _ *gpudmanager.Manager, listener net.Listener) (*gpudserver.Server, error) {
			require.NotNil(t, listener)
			other, err := net.Listen("tcp", listener.Addr().String())
			if other != nil {
				_ = other.Close()
			}
			require.Error(t, err, "socket must remain reserved until server handoff")
			receivedCfg = cfg
			return &gpudserver.Server{}, nil
		}).Build()
		mockey.Mock(gpudserver.HandleSignals).To(func(_ context.Context, _ context.CancelFunc, _ chan os.Signal, _ chan gpudserver.ServerStopper, _ func(context.Context) error) chan struct{} {
			done := make(chan struct{})
			close(done)
			return done
		}).Build()
		mockey.Mock(pkgsystemd.SystemctlExists).To(func() bool {
			return true
		}).Build()
		mockey.Mock(pkgsystemd.NotifyReady).To(func(_ context.Context) error {
			return nil
		}).Build()

		err := Command(ctx)
		require.NoError(t, err)
		require.NotNil(t, receivedCfg)
		assert.True(t, receivedCfg.PluginSpecsFileManaged)
		assert.True(t, receivedCfg.ExperimentalHealthValidation)
		assert.True(t, receivedLoginCfg.MachineIDOverwrite)
		assert.True(t, receivedLoginCfg.RefreshSessionToken)
		assert.Equal(t, "eu-north-1", receivedLoginCfg.Region)
		assert.Equal(t, 5*time.Minute, receivedCfg.MetricsRetentionPeriod.Duration)
		assert.Equal(t, 14*24*time.Hour, receivedCfg.EventsRetentionPeriod.Duration)
	})
}

func TestCommand_LoginErrorStopsBeforeServerStartup(t *testing.T) {
	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{
			"log-level": "info",
			"data-dir":  t.TempDir(),
			"token":     "registration-token",
		},
	})

	mockey.PatchConvey("login failure stops startup", t, func() {
		managerStarted := false
		mockey.Mock(login.Login).To(func(context.Context, login.LoginConfig) error {
			return errors.New("provider nscale IMDS did not return an instance ID")
		}).Build()
		mockey.Mock(gpudmanager.New).To(func(string) (*gpudmanager.Manager, error) {
			managerStarted = true
			return &gpudmanager.Manager{}, nil
		}).Build()

		err := Command(ctx)
		require.ErrorContains(t, err, "did not return an instance ID")
		assert.False(t, managerStarted)
	})
}

func TestCommand_NoToken_SystemctlMissing(t *testing.T) {
	tmpDir := t.TempDir()

	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{
			"log-level":                       "debug",
			"data-dir":                        tmpDir,
			"infiniband-expected-port-states": `{"at_least_ports":1,"at_least_rate":50}`,
			"nvlink-expected-link-states":     `{"at_least_gpus_with_all_links_feature_enabled":0}`,
			"nfs-checker-configs":             `[]`,
		},
		boolFlags: map[string]bool{
			"db-in-memory": true,
		},
		intFlags: map[string]int{
			"xid-reboot-threshold":              0,
			"threshold-celsius-slowdown-margin": 0,
		},
	})

	mockey.PatchConvey("Command skip login and systemctl", t, func() {
		mockey.Mock(gpudmanager.New).To(func(dataDir string) (*gpudmanager.Manager, error) {
			return &gpudmanager.Manager{}, nil
		}).Build()
		mockey.Mock((*gpudmanager.Manager).Start).To(func(_ *gpudmanager.Manager, _ context.Context) error {
			return nil
		}).Build()
		mockey.Mock(gpudserver.NewWithListener).To(func(_ context.Context, _ log.AuditLogger, _ *config.Config, _ *gpudmanager.Manager, _ net.Listener) (*gpudserver.Server, error) {
			return &gpudserver.Server{}, nil
		}).Build()
		mockey.Mock(gpudserver.HandleSignals).To(func(_ context.Context, _ context.CancelFunc, _ chan os.Signal, _ chan gpudserver.ServerStopper, _ func(context.Context) error) chan struct{} {
			done := make(chan struct{})
			close(done)
			return done
		}).Build()
		mockey.Mock(pkgsystemd.SystemctlExists).To(func() bool {
			return false
		}).Build()

		err := Command(ctx)
		require.NoError(t, err)
	})
}

func TestCommand_SetLookbackPeriods(t *testing.T) {
	tmpDir := t.TempDir()

	originalXidLookback := componentsxid.GetLookbackPeriod()
	originalSxidLookback := componentssxid.GetLookbackPeriod()
	t.Cleanup(func() {
		componentsxid.SetLookbackPeriod(originalXidLookback)
		componentssxid.SetLookbackPeriod(originalSxidLookback)
	})

	newXidLookback := 6 * time.Hour
	newSxidLookback := 8 * time.Hour

	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{
			"log-level": "info",
			"data-dir":  tmpDir,
		},
		durationFlags: map[string]time.Duration{
			"xid-lookback-period":  newXidLookback,
			"sxid-lookback-period": newSxidLookback,
		},
	})

	mockey.PatchConvey("Command sets xid and sxid lookback periods", t, func() {
		mockey.Mock(gpudmanager.New).To(func(dataDir string) (*gpudmanager.Manager, error) {
			return &gpudmanager.Manager{}, nil
		}).Build()
		mockey.Mock((*gpudmanager.Manager).Start).To(func(_ *gpudmanager.Manager, _ context.Context) error {
			return nil
		}).Build()
		mockey.Mock(gpudserver.NewWithListener).To(func(_ context.Context, _ log.AuditLogger, _ *config.Config, _ *gpudmanager.Manager, _ net.Listener) (*gpudserver.Server, error) {
			return &gpudserver.Server{}, nil
		}).Build()
		mockey.Mock(gpudserver.HandleSignals).To(func(_ context.Context, _ context.CancelFunc, _ chan os.Signal, _ chan gpudserver.ServerStopper, _ func(context.Context) error) chan struct{} {
			done := make(chan struct{})
			close(done)
			return done
		}).Build()
		mockey.Mock(pkgsystemd.SystemctlExists).To(func() bool {
			return false
		}).Build()

		err := Command(ctx)
		require.NoError(t, err)
		assert.Equal(t, newXidLookback, componentsxid.GetLookbackPeriod())
		assert.Equal(t, newSxidLookback, componentssxid.GetLookbackPeriod())
	})
}

func TestCommand_SetThresholds(t *testing.T) {
	tmpDir := t.TempDir()

	originalXidRebootThreshold := componentsxid.GetDefaultRebootThreshold()
	originalXidThresholds := componentsxid.GetDefaultThresholds()
	originalSxidThresholds := componentssxid.GetDefaultThresholds()
	t.Cleanup(func() {
		componentsxid.SetDefaultRebootThreshold(originalXidRebootThreshold)
		componentsxid.SetDefaultThresholds(originalXidThresholds)
		componentssxid.SetDefaultThresholds(originalSxidThresholds)
	})

	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{
			"log-level":       "info",
			"data-dir":        tmpDir,
			"xid-thresholds":  `{"overrides":{"94":{"rebootThreshold":2000},"95":{"rebootThreshold":3}}}`,
			"sxid-thresholds": `{"overrides":{"11004":{"rebootThreshold":7}}}`,
		},
		intFlags: map[string]int{
			"xid-reboot-threshold": 6,
		},
	})

	mockey.PatchConvey("Command sets xid and sxid thresholds", t, func() {
		mockey.Mock(gpudmanager.New).To(func(dataDir string) (*gpudmanager.Manager, error) {
			return &gpudmanager.Manager{}, nil
		}).Build()
		mockey.Mock((*gpudmanager.Manager).Start).To(func(_ *gpudmanager.Manager, _ context.Context) error {
			return nil
		}).Build()
		mockey.Mock(gpudserver.NewWithListener).To(func(_ context.Context, _ log.AuditLogger, _ *config.Config, _ *gpudmanager.Manager, _ net.Listener) (*gpudserver.Server, error) {
			return &gpudserver.Server{}, nil
		}).Build()
		mockey.Mock(gpudserver.HandleSignals).To(func(_ context.Context, _ context.CancelFunc, _ chan os.Signal, _ chan gpudserver.ServerStopper, _ func(context.Context) error) chan struct{} {
			done := make(chan struct{})
			close(done)
			return done
		}).Build()
		mockey.Mock(pkgsystemd.SystemctlExists).To(func() bool {
			return false
		}).Build()

		err := Command(ctx)
		require.NoError(t, err)

		xidThresholdConfig := componentsxid.GetDefaultThresholds()
		assert.Equal(t, 6, componentsxid.GetDefaultRebootThreshold())
		assert.Equal(t, 2000, xidThresholdConfig.Overrides[94].RebootThreshold)
		assert.Equal(t, 3, xidThresholdConfig.Overrides[95].RebootThreshold)

		sxidThresholds := componentssxid.GetDefaultThresholds()
		assert.Equal(t, 7, sxidThresholds.Overrides[11004].RebootThreshold)
	})
}

func TestCommand_UsesEventsRetentionForXidAndSxidLookback(t *testing.T) {
	tmpDir := t.TempDir()

	originalXidLookback := componentsxid.GetLookbackPeriod()
	originalSxidLookback := componentssxid.GetLookbackPeriod()
	t.Cleanup(func() {
		componentsxid.SetLookbackPeriod(originalXidLookback)
		componentssxid.SetLookbackPeriod(originalSxidLookback)
	})

	eventsRetention := 12 * time.Hour

	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{
			"log-level": "info",
			"data-dir":  tmpDir,
		},
		durationFlags: map[string]time.Duration{
			"events-retention-period": eventsRetention,
		},
	})

	mockey.PatchConvey("Command uses events retention period as default xid/sxid lookback", t, func() {
		mockey.Mock(gpudmanager.New).To(func(dataDir string) (*gpudmanager.Manager, error) {
			return &gpudmanager.Manager{}, nil
		}).Build()
		mockey.Mock((*gpudmanager.Manager).Start).To(func(_ *gpudmanager.Manager, _ context.Context) error {
			return nil
		}).Build()
		mockey.Mock(gpudserver.NewWithListener).To(func(_ context.Context, _ log.AuditLogger, _ *config.Config, _ *gpudmanager.Manager, _ net.Listener) (*gpudserver.Server, error) {
			return &gpudserver.Server{}, nil
		}).Build()
		mockey.Mock(gpudserver.HandleSignals).To(func(_ context.Context, _ context.CancelFunc, _ chan os.Signal, _ chan gpudserver.ServerStopper, _ func(context.Context) error) chan struct{} {
			done := make(chan struct{})
			close(done)
			return done
		}).Build()
		mockey.Mock(pkgsystemd.SystemctlExists).To(func() bool {
			return false
		}).Build()

		err := Command(ctx)
		require.NoError(t, err)
		assert.Equal(t, eventsRetention, componentsxid.GetLookbackPeriod())
		assert.Equal(t, eventsRetention, componentssxid.GetLookbackPeriod())
	})
}

func TestCommand_DeprecatedRetentionPeriodFlagStillWorks(t *testing.T) {
	tmpDir := t.TempDir()

	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{
			"log-level": "info",
			"data-dir":  tmpDir,
		},
		durationFlags: map[string]time.Duration{
			"retention-period": 7 * time.Minute,
		},
	})

	mockey.PatchConvey("Command accepts deprecated retention-period flag", t, func() {
		var receivedCfg *config.Config

		mockey.Mock(gpudmanager.New).To(func(dataDir string) (*gpudmanager.Manager, error) {
			return &gpudmanager.Manager{}, nil
		}).Build()
		mockey.Mock((*gpudmanager.Manager).Start).To(func(_ *gpudmanager.Manager, _ context.Context) error {
			return nil
		}).Build()
		mockey.Mock(gpudserver.NewWithListener).To(func(_ context.Context, _ log.AuditLogger, cfg *config.Config, _ *gpudmanager.Manager, _ net.Listener) (*gpudserver.Server, error) {
			receivedCfg = cfg
			return &gpudserver.Server{}, nil
		}).Build()
		mockey.Mock(gpudserver.HandleSignals).To(func(_ context.Context, _ context.CancelFunc, _ chan os.Signal, _ chan gpudserver.ServerStopper, _ func(context.Context) error) chan struct{} {
			done := make(chan struct{})
			close(done)
			return done
		}).Build()
		mockey.Mock(pkgsystemd.SystemctlExists).To(func() bool {
			return false
		}).Build()

		err := Command(ctx)
		require.NoError(t, err)
		require.NotNil(t, receivedCfg)
		assert.Equal(t, 7*time.Minute, receivedCfg.MetricsRetentionPeriod.Duration)
	})
}

func TestCommand_InvalidInfinibandJSON(t *testing.T) {
	tmpDir := t.TempDir()

	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{
			"data-dir":                        tmpDir,
			"infiniband-expected-port-states": "{not-valid-json}",
		},
	})

	err := Command(ctx)
	require.Error(t, err)
}

func TestCommand_InvalidConfigurationJSON(t *testing.T) {
	tests := []struct {
		name string
		flag string
	}{
		{name: "nvlink expected link states", flag: "nvlink-expected-link-states"},
		{name: "nfs checker configs", flag: "nfs-checker-configs"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := newTestCLIContext(t, cliFlagValues{
				stringFlags: map[string]string{
					"data-dir": t.TempDir(),
					tt.flag:    "{",
				},
			})

			err := Command(ctx)
			require.ErrorContains(t, err, "unexpected end of JSON input")
		})
	}
}

func TestCommand_InvalidEventThresholds(t *testing.T) {
	t.Setenv("GPUD_TOKEN", "")

	tests := []struct {
		name    string
		flag    string
		value   string
		wantErr string
	}{
		{
			name:    "null xid thresholds",
			flag:    "xid-thresholds",
			value:   `null`,
			wantErr: "invalid xid thresholds: expected JSON object",
		},
		{
			name:    "nonnumeric xid reboot threshold",
			flag:    "xid-thresholds",
			value:   `{"overrides":{"94":{"rebootThreshold":"bad"}}}`,
			wantErr: "invalid xid thresholds",
		},
		{
			name:    "negative xid",
			flag:    "xid-thresholds",
			value:   `{"overrides":{"-1":{"rebootThreshold":1}}}`,
			wantErr: "invalid xid thresholds for -1: event ID must be non-negative",
		},
		{
			name:    "negative sxid",
			flag:    "sxid-thresholds",
			value:   `{"overrides":{"-1":{"rebootThreshold":1}}}`,
			wantErr: "invalid sxid thresholds for -1: event ID must be non-negative",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := newTestCLIContext(t, cliFlagValues{
				stringFlags: map[string]string{
					"data-dir":  t.TempDir(),
					"log-level": "info",
					tt.flag:     tt.value,
				},
			})

			err := Command(ctx)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCommand_DataDirectoryCreationError(t *testing.T) {
	t.Setenv("GPUD_TOKEN", "")
	existingFile := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(existingFile, []byte("file"), 0600))
	ctx := newTestCLIContext(t, cliFlagValues{
		stringFlags: map[string]string{
			"log-level": "info",
			"data-dir":  filepath.Join(existingFile, "child"),
		},
	})

	err := Command(ctx)
	require.ErrorIs(t, err, syscall.ENOTDIR)
}
