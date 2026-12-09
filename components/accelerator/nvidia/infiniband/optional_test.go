package infiniband

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	infinibandclass "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/class"
	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	configcommon "github.com/leptonai/gpud/pkg/config/common"
	pkgmetrics "github.com/leptonai/gpud/pkg/metrics"
	"github.com/leptonai/gpud/pkg/metrics/scraper"
)

func TestInfiniBandCollectorSelection(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			comp, err := New(&components.GPUdInstance{RootCtx: t.Context(), ExperimentalHealthValidation: enabled, NVIDIAToolOverwrites: configcommon.ToolOverwrites{InfinibandClassRootDir: testClassDir}})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, comp.Close()) })
			devices, err := comp.(*component).getClassDevicesFunc(nil)
			require.NoError(t, err)
			ethernet := 0
			ib := 0
			for _, device := range devices {
				for _, port := range device.Ports {
					if port.LinkLayer == "Ethernet" {
						ethernet++
					}
					if port.LinkLayer == "InfiniBand" {
						ib++
					}
				}
			}
			require.Positive(t, ib)
			require.Positive(t, ethernet)
		})
	}
}

func TestConcurrentHealthValidationChecks(t *testing.T) {
	comp, err := New(&components.GPUdInstance{
		RootCtx:                      t.Context(),
		NVMLInstance:                 &mockNVMLInstance{exists: true, productName: "H100"},
		ExperimentalHealthValidation: true,
		NVIDIAToolOverwrites:         configcommon.ToolOverwrites{InfinibandClassRootDir: testClassDir},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, comp.Close()) })
	c := comp.(*component)
	c.getThresholdsFunc = func() types.ExpectedPortStates { return types.ExpectedPortStates{AtLeastPorts: 1, AtLeastRate: 100} }

	start := make(chan struct{})
	var checks sync.WaitGroup
	results := make([]components.CheckResult, 4)
	for i := range results {
		checks.Go(func() {
			<-start
			results[i] = c.Check()
		})
	}
	close(start)
	checks.Wait()
	for _, result := range results {
		require.NoError(t, result.(*checkResult).err)
		require.Equal(t, apiv1.HealthStateTypeHealthy, result.HealthStateType())
	}
}

func TestInfiniBandPortMetrics(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			root := t.TempDir()
			const dev = "mlx5_123"
			write := func(path, value string) {
				t.Helper()
				path = filepath.Join(root, dev, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
				require.NoError(t, os.WriteFile(path, []byte(value), 0600))
			}
			write("fw_ver", "1")
			for _, p := range []string{"1", "2"} {
				prefix := "ports/" + p + "/"
				write(prefix+"link_layer", "InfiniBand")
				write(prefix+"state", "4: ACTIVE")
				write(prefix+"phys_state", "5: LinkUp")
				write(prefix+"rate", "400 Gb/sec (4X NDR)")
				write(prefix+"counters/link_downed", p)
			}
			write("ports/1/hw_counters/local_ack_timeout_err", "0")
			comp, err := New(&components.GPUdInstance{
				RootCtx:                      t.Context(),
				NVMLInstance:                 &mockNVMLInstance{exists: true, productName: "H100"},
				ExperimentalHealthValidation: enabled,
				NVIDIAToolOverwrites:         configcommon.ToolOverwrites{InfinibandClassRootDir: root},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, comp.Close()) })
			c := comp.(*component)
			c.getThresholdsFunc = func() types.ExpectedPortStates { return types.ExpectedPortStates{AtLeastPorts: 2, AtLeastRate: 400} }
			observedAt := time.UnixMilli(1700000000123)
			c.getTimeNowFunc = func() time.Time { return observedAt }
			c.checkInterval = time.Hour
			require.NoError(t, c.Start())
			require.Eventually(t, func() bool {
				return c.LastHealthStates()[0].Reason == reasonNoIbPortIssue
			}, 5*time.Second, time.Millisecond)

			reader, err := scraper.NewPrometheusScraper(pkgmetrics.DefaultGatherer())
			require.NoError(t, err)
			values := func(name string) map[string]float64 {
				t.Helper()
				samples, err := reader.Scrape(t.Context())
				require.NoError(t, err)
				ports := make(map[string]float64)
				for _, sample := range samples {
					if sample.Name == SubSystem+name && sample.Labels["device"] == dev {
						require.Equal(t, Name, sample.Component)
						require.Equal(t, observedAt.UnixMilli(), sample.UnixMilliseconds)
						ports[sample.Labels["port"]] = sample.Value
					}
				}
				return ports
			}
			require.Equal(t, map[string]float64{"1": 4, "2": 4}, values("_port_state"))
			require.Equal(t, map[string]float64{"1": 0}, values("_local_ack_timeouts_total"))
			write("ports/2/hw_counters/local_ack_timeout_err", "80")
			require.Equal(t, apiv1.HealthStateTypeHealthy, c.Check().HealthStateType(), "newly exposed lifetime total")
			for i, label := range []string{dev + "_1", dev + "_2"} {
				var sample dto.Metric
				require.NoError(t, metricIbLinkedDowned.WithLabelValues(label).Write(&sample))
				require.Equal(t, float64(i+1), sample.GetGauge().GetValue())
				t.Cleanup(func() { metricIbLinkedDowned.DeleteLabelValues(label) })
			}
			require.NoError(t, os.Remove(filepath.Join(root, dev, "ports/1/counters/link_downed")))
			write("ports/1/hw_counters/local_ack_timeout_err", "7")
			write("ports/2/hw_counters/local_ack_timeout_err", "81")
			require.Equal(t, apiv1.HealthStateTypeDegraded, c.Check().HealthStateType())
			state := c.LastHealthStates()[0]
			require.Equal(t, apiv1.HealthStateTypeDegraded, state.Health)
			require.Contains(t, state.Reason, dev+" port 1 (+7), "+dev+" port 2 (+1)")
			require.Nil(t, state.SuggestedActions)
			require.Equal(t, map[string]float64{"1": 7, "2": 81}, values("_local_ack_timeouts_total"))
			require.False(t, metricIbLinkedDowned.DeleteLabelValues(dev+"_1"), "an unavailable counter must not expose the old sample")
			write("ports/2/link_layer", "Ethernet")
			write("ports/1/hw_counters/local_ack_timeout_err", "0")
			require.Equal(t, apiv1.HealthStateTypeUnhealthy, c.Check().HealthStateType())
			require.Equal(t, map[string]float64{"1": 4}, values("_port_state"))
			require.Equal(t, map[string]float64{"1": 0}, values("_local_ack_timeouts_total"))
			require.False(t, metricIbLinkedDowned.DeleteLabelValues(dev+"_2"), "a port that left the IB inventory must expire")
			require.NoError(t, os.Remove(filepath.Join(root, dev, "ports/1/hw_counters/local_ack_timeout_err")))
			write("ports/1/state", "2: INIT")
			c.Check()
			require.Equal(t, map[string]float64{"1": 2}, values("_port_state"))
			require.Empty(t, values("_local_ack_timeouts_total"))
			require.NoError(t, os.Remove(filepath.Join(root, dev, "ports/1/state")))
			c.Check()
			require.Empty(t, values("_port_state"))
		})
	}
}

func TestAckTimeoutHealth(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	devices := createHealthyDevices(3, 400)
	firstCount, secondCount := uint64(100), uint64(4)
	devices[0].Ports[0].HWCounters.LocalAckTimeoutErr = &firstCount
	devices[1].Ports[0].HWCounters.LocalAckTimeoutErr = &secondCount
	ethernetCount := uint64(0)
	devices[2].Ports[0].LinkLayer = "Ethernet"
	devices[2].Ports[0].HWCounters.LocalAckTimeoutErr = &ethernetCount
	var readErr error
	c := &component{
		nvmlInstance:   &mockNVMLInstance{exists: true, productName: "H100"},
		getTimeNowFunc: func() time.Time { return now },
		getThresholdsFunc: func() types.ExpectedPortStates {
			return types.ExpectedPortStates{AtLeastPorts: 2, AtLeastRate: 400}
		},
		getClassDevicesFunc: func(map[string]struct{}) (infinibandclass.Devices, error) { return devices, readErr },
	}
	check := func(elapsed time.Duration, want apiv1.HealthStateType) apiv1.HealthState {
		t.Helper()
		now = now.Add(elapsed)
		c.Check()
		state := c.LastHealthStates()[0]
		require.Equal(t, want, state.Health, "%s", state.Reason)
		return state
	}

	check(0, apiv1.HealthStateTypeHealthy) // Existing lifetime counts form the baseline.
	ethernetCount++
	check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
	firstCount += 7
	secondCount++
	first := check(defaultCheckInterval, apiv1.HealthStateTypeDegraded)
	require.Contains(t, first.Reason, "mlx5_0 port 1 (+7), mlx5_1 port 1 (+1)")
	quiet := check(ackTimeoutWarningWindow-defaultCheckInterval, apiv1.HealthStateTypeDegraded)
	require.Equal(t, first.Reason, quiet.Reason)

	secondCount += 2
	latest := check(defaultCheckInterval, apiv1.HealthStateTypeDegraded)
	require.Contains(t, latest.Reason, "mlx5_1 port 1 (+2)")
	firstCount = 0 // A reset must not extend the warning.
	quiet = check(ackTimeoutWarningWindow-time.Second, apiv1.HealthStateTypeDegraded)
	require.Equal(t, latest.Reason, quiet.Reason)
	check(time.Second, apiv1.HealthStateTypeHealthy)

	devices[0].Ports[0].HWCounters.LocalAckTimeoutErr = nil
	check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
	firstCount = 200
	devices[0].Ports[0].HWCounters.LocalAckTimeoutErr = &firstCount
	check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
	readErr = errors.New("sysfs read failed")
	check(defaultCheckInterval, apiv1.HealthStateTypeUnhealthy)
	readErr = nil
	firstCount++
	check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)

	// Detect the timeout through a concurrent port failure, preserving severity.
	firstCount++
	devices[1].Ports[0].PhysState = "Polling"
	failed := check(defaultCheckInterval, apiv1.HealthStateTypeUnhealthy)
	require.Contains(t, failed.Reason, "only 1 port(s)")
	devices[1].Ports[0].PhysState = "LinkUp"
	require.Contains(t, check(defaultCheckInterval, apiv1.HealthStateTypeDegraded).Reason, "mlx5_0 port 1 (+1)")
	require.NoError(t, c.SetHealthy())
	check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
	firstCount++
	check(defaultCheckInterval, apiv1.HealthStateTypeDegraded)
}
