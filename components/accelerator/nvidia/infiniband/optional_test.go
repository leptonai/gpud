// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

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

const testIBDevice = "mlx5_123"

type portMetricsFixture struct {
	t          *testing.T
	root       string
	c          *component
	reader     pkgmetrics.Scraper
	close      func() error
	observedAt time.Time
}

func newPortMetricsFixture(t *testing.T, sensor bool) *portMetricsFixture {
	t.Helper()
	f := &portMetricsFixture{t: t, root: t.TempDir(), observedAt: time.Unix(1700000000, 0).UTC()}
	f.write("fw_ver", "1")
	for _, number := range []string{"1", "2"} {
		prefix := "ports/" + number + "/"
		f.write(prefix+"link_layer", "InfiniBand")
		f.write(prefix+"state", "4: ACTIVE")
		f.write(prefix+"phys_state", "5: LinkUp")
		f.write(prefix+"rate", "400 Gb/sec (4X NDR)")
		f.write(prefix+"counters/link_downed", number)
	}
	f.write("ports/1/hw_counters/local_ack_timeout_err", "0")
	f.write("ports/1/hw_counters/req_transport_retries_exceeded", "80")
	comp, err := New(&components.GPUdInstance{
		RootCtx:                      t.Context(),
		NVMLInstance:                 &mockNVMLInstance{exists: true, productName: "H100"},
		ExperimentalHealthValidation: sensor,
		NVIDIAToolOverwrites:         configcommon.ToolOverwrites{InfinibandClassRootDir: f.root},
	})
	require.NoError(t, err)
	f.c = comp.(*component)
	f.close = sync.OnceValue(comp.Close)
	t.Cleanup(func() {
		require.NoError(t, f.close())
		for _, number := range []string{"1", "2"} {
			metricIbLinkedDowned.DeleteLabelValues(testIBDevice + "_" + number)
		}
	})
	f.reader, err = scraper.NewPrometheusScraper(pkgmetrics.DefaultGatherer())
	require.NoError(t, err)
	f.c.getThresholdsFunc = func() types.ExpectedPortStates { return types.ExpectedPortStates{AtLeastPorts: 2, AtLeastRate: 400} }
	f.c.getTimeNowFunc = func() time.Time { return f.observedAt }
	f.c.checkInterval = time.Hour
	require.NoError(t, f.c.Start())
	require.Eventually(t, func() bool {
		return f.c.LastHealthStates()[0].Reason == reasonNoIbPortIssue
	}, 5*time.Second, time.Millisecond)
	return f
}

func (f *portMetricsFixture) write(path, value string) {
	f.t.Helper()
	path = filepath.Join(f.root, testIBDevice, path)
	require.NoError(f.t, os.MkdirAll(filepath.Dir(path), 0755))
	require.NoError(f.t, os.WriteFile(path, []byte(value), 0600))
}

func (f *portMetricsFixture) remove(path string) {
	f.t.Helper()
	require.NoError(f.t, os.Remove(filepath.Join(f.root, testIBDevice, path)))
}

func (f *portMetricsFixture) check(want apiv1.HealthStateType) {
	f.t.Helper()
	f.observedAt = f.observedAt.Add(defaultCheckInterval)
	result := f.c.Check()
	require.Equal(f.t, want, result.HealthStateType(), result.Summary())
}

func (f *portMetricsFixture) values(name string) map[string]float64 {
	f.t.Helper()
	before := time.Now().UnixMilli()
	samples, err := f.reader.Scrape(f.t.Context())
	require.NoError(f.t, err)
	after := time.Now().UnixMilli()
	ports := make(map[string]float64)
	for _, sample := range samples {
		if sample.Name == SubSystem+name && sample.Labels["device"] == testIBDevice {
			require.Equal(f.t, Name, sample.Component)
			require.GreaterOrEqual(f.t, sample.UnixMilliseconds, before)
			require.LessOrEqual(f.t, sample.UnixMilliseconds, after)
			ports[sample.Labels["port"]] = sample.Value
		}
	}
	return ports
}

func TestInfiniBandPortMetrics(t *testing.T) {
	for _, reader := range []struct {
		name   string
		sensor bool
	}{{"sysfs", false}, {"health-validation", true}} {
		t.Run(reader.name+"/recoverable and exhausted retries", func(t *testing.T) {
			f := newPortMetricsFixture(t, reader.sensor)
			require.Equal(t, map[string]float64{"1": 0}, f.values("_local_ack_timeouts_total"))
			require.Equal(t, map[string]float64{"1": 80}, f.values("_req_transport_retries_exceeded_total"))
			f.write("ports/1/hw_counters/local_ack_timeout_err", "1")
			f.check(apiv1.HealthStateTypeHealthy)
			f.write("ports/1/hw_counters/local_ack_timeout_err", "7")
			f.write("ports/2/hw_counters/local_ack_timeout_err", "1")
			f.check(apiv1.HealthStateTypeHealthy)
			require.Equal(t, map[string]float64{"1": 7, "2": 1}, f.values("_local_ack_timeouts_total"))

			f.write("ports/1/hw_counters/req_transport_retries_exceeded", "81")
			f.check(apiv1.HealthStateTypeDegraded)
			state := f.c.LastHealthStates()[0]
			require.Contains(t, state.Reason, testIBDevice+" port 1 (+1 at "+f.observedAt.Format(time.RFC3339)+")")
			require.Nil(t, state.SuggestedActions)
			require.Equal(t, map[string]float64{"1": 4, "2": 4}, f.values("_port_state"))
			require.Equal(t, map[string]float64{"1": 81}, f.values("_req_transport_retries_exceeded_total"))

			// Prometheus supplies scrape timestamps even if checks publish new values in the same millisecond.
			f.write("ports/1/hw_counters/req_transport_retries_exceeded", "82")
			f.c.Check()
			families, err := pkgmetrics.DefaultGatherer().Gather()
			require.NoError(t, err)
			for _, family := range families {
				switch family.GetName() {
				case SubSystem + "_port_state", SubSystem + "_local_ack_timeouts_total", SubSystem + "_req_transport_retries_exceeded_total":
					for _, metric := range family.Metric {
						require.Nil(t, metric.TimestampMs)
					}
				}
			}
			require.Equal(t, map[string]float64{"1": 82}, f.values("_req_transport_retries_exceeded_total"))
		})

		t.Run(reader.name+"/absent counters and Ethernet ports", func(t *testing.T) {
			f := newPortMetricsFixture(t, reader.sensor)
			var sample dto.Metric
			require.NoError(t, metricIbLinkedDowned.WithLabelValues(testIBDevice+"_1").Write(&sample))
			require.Equal(t, float64(1), sample.GetGauge().GetValue())
			f.remove("ports/1/counters/link_downed")
			f.remove("ports/1/hw_counters/local_ack_timeout_err")
			f.remove("ports/1/hw_counters/req_transport_retries_exceeded")
			f.write("ports/2/link_layer", "Ethernet")
			f.write("ports/2/hw_counters/req_transport_retries_exceeded", "5")
			f.write("ports/1/state", "2: INIT")
			f.check(apiv1.HealthStateTypeUnhealthy)
			require.Equal(t, map[string]float64{"1": 2}, f.values("_port_state"))
			require.Empty(t, f.values("_local_ack_timeouts_total"))
			require.Empty(t, f.values("_req_transport_retries_exceeded_total"))
			for _, number := range []string{"1", "2"} {
				require.False(t, metricIbLinkedDowned.DeleteLabelValues(testIBDevice+"_"+number))
			}
		})

		t.Run(reader.name+"/failed read and recovery", func(t *testing.T) {
			f := newPortMetricsFixture(t, reader.sensor)
			f.remove("ports/1/state") // A required field fails the entire snapshot.
			f.check(apiv1.HealthStateTypeUnhealthy)
			require.Empty(t, f.values("_port_state"))
			require.Empty(t, f.values("_req_transport_retries_exceeded_total"))
			f.write("ports/1/state", "4: ACTIVE")
			f.write("ports/1/hw_counters/req_transport_retries_exceeded", "90")
			f.check(apiv1.HealthStateTypeHealthy)
			require.Equal(t, map[string]float64{"1": 90}, f.values("_req_transport_retries_exceeded_total"))
		})

		t.Run(reader.name+"/close", func(t *testing.T) {
			f := newPortMetricsFixture(t, reader.sensor)
			require.NotEmpty(t, f.values("_port_state"))
			require.NoError(t, f.close())
			require.Empty(t, f.values("_port_state"))
			require.Empty(t, f.values("_local_ack_timeouts_total"))
			require.Empty(t, f.values("_req_transport_retries_exceeded_total"))
		})
	}
}

type retryHealthFixture struct {
	t          *testing.T
	c          *component
	now        time.Time
	devices    infinibandclass.Devices
	thresholds types.ExpectedPortStates
	readErr    error
}

func newRetryHealthFixture(t *testing.T) *retryHealthFixture {
	t.Helper()
	f := &retryHealthFixture{
		t: t, now: time.Unix(1700000000, 0).UTC(), devices: createHealthyDevices(2, 400),
		thresholds: types.ExpectedPortStates{AtLeastPorts: 2, AtLeastRate: 400},
	}
	f.c = &component{
		nvmlInstance:        &mockNVMLInstance{exists: true, productName: "H100"},
		getTimeNowFunc:      func() time.Time { return f.now },
		getThresholdsFunc:   func() types.ExpectedPortStates { return f.thresholds },
		getClassDevicesFunc: func(map[string]struct{}) (infinibandclass.Devices, error) { return f.devices, f.readErr },
	}
	f.setCount(0, 100)
	f.setCount(1, 4)
	f.check(0, apiv1.HealthStateTypeHealthy)
	return f
}

func (f *retryHealthFixture) setCount(device int, count uint64) {
	f.devices[device].Ports[0].HWCounters.ReqTransportRetriesExceeded = &count
}

func (f *retryHealthFixture) check(elapsed time.Duration, want apiv1.HealthStateType) apiv1.HealthState {
	f.t.Helper()
	f.now = f.now.Add(elapsed)
	f.c.Check()
	state := f.c.LastHealthStates()[0]
	require.Equal(f.t, want, state.Health, "%s", state.Reason)
	return state
}

func TestTransportRetryHealth(t *testing.T) {
	t.Run("each reporting path has its own expiry", func(t *testing.T) {
		f := newRetryHealthFixture(t)
		f.setCount(0, 600)
		first := f.check(defaultCheckInterval, apiv1.HealthStateTypeDegraded)
		pathA := "mlx5_0 port 1 (+500 at " + f.now.Format(time.RFC3339) + ")"
		require.Contains(t, first.Reason, pathA)
		f.setCount(1, 5)
		both := f.check(defaultCheckInterval, apiv1.HealthStateTypeDegraded)
		pathB := "mlx5_1 port 1 (+1 at " + f.now.Format(time.RFC3339) + ")"
		require.Contains(t, both.Reason, pathA+", "+pathB)
		f.setCount(0, 0) // A reset does not extend the first warning.
		remaining := f.check(retryExceededWarningWindow-defaultCheckInterval, apiv1.HealthStateTypeDegraded)
		require.NotContains(t, remaining.Reason, "mlx5_0")
		require.Contains(t, remaining.Reason, pathB)
		f.check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
	})

	t.Run("read gaps and resets establish fresh baselines", func(t *testing.T) {
		f := newRetryHealthFixture(t)
		f.devices[0].Ports[0].HWCounters.ReqTransportRetriesExceeded = nil
		f.check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
		f.setCount(0, 200)
		f.check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
		f.setCount(0, 0)
		f.check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
		f.readErr = errors.New("sysfs read failure")
		f.check(defaultCheckInterval, apiv1.HealthStateTypeUnhealthy)
		f.readErr = nil
		f.setCount(0, 50)
		f.check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
		f.setCount(0, 51)
		f.check(defaultCheckInterval, apiv1.HealthStateTypeDegraded)
	})

	t.Run("port fault takes precedence and SetHealthy clears the warning", func(t *testing.T) {
		f := newRetryHealthFixture(t)
		f.setCount(0, 101)
		f.devices[1].Ports[0].PhysState = "Polling"
		failed := f.check(defaultCheckInterval, apiv1.HealthStateTypeUnhealthy)
		require.Contains(t, failed.Reason, "only 1 port(s)")
		f.devices[1].Ports[0].PhysState = "LinkUp"
		require.Contains(t, f.check(defaultCheckInterval, apiv1.HealthStateTypeDegraded).Reason, "mlx5_0 port 1 (+1 at ")
		require.NoError(t, f.c.SetHealthy())
		f.check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
		f.setCount(0, 102)
		f.check(defaultCheckInterval, apiv1.HealthStateTypeDegraded)
	})

	for _, reason := range []string{"disabled checks", "empty inventory"} {
		t.Run(reason+" clears the warning", func(t *testing.T) {
			f := newRetryHealthFixture(t)
			f.setCount(0, 101)
			f.check(defaultCheckInterval, apiv1.HealthStateTypeDegraded)
			profile, devices := f.thresholds, f.devices
			if reason == "disabled checks" {
				f.thresholds = types.ExpectedPortStates{Enabled: new(false)}
			} else {
				f.devices = nil
			}
			f.check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
			f.thresholds, f.devices = profile, devices
			f.setCount(0, 105)
			f.check(defaultCheckInterval, apiv1.HealthStateTypeHealthy)
			f.setCount(0, 106)
			f.check(defaultCheckInterval, apiv1.HealthStateTypeDegraded)
		})
	}
}
