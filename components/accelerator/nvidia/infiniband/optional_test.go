package infiniband

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	configcommon "github.com/leptonai/gpud/pkg/config/common"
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

func TestLinkDownMetricIdentifiesEachPort(t *testing.T) {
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
			require.Equal(t, apiv1.HealthStateTypeHealthy, c.Check().HealthStateType())
			for i, label := range []string{dev + "_1", dev + "_2"} {
				var sample dto.Metric
				require.NoError(t, metricIbLinkedDowned.WithLabelValues(label).Write(&sample))
				require.Equal(t, float64(i+1), sample.GetGauge().GetValue())
				t.Cleanup(func() { metricIbLinkedDowned.DeleteLabelValues(label) })
			}
			require.NoError(t, os.Remove(filepath.Join(root, dev, "ports/1/counters/link_downed")))
			require.Equal(t, apiv1.HealthStateTypeHealthy, c.Check().HealthStateType())
			require.False(t, metricIbLinkedDowned.DeleteLabelValues(dev+"_1"), "an unavailable counter must not expose the old sample")
			write("ports/2/link_layer", "Ethernet")
			require.Equal(t, apiv1.HealthStateTypeUnhealthy, c.Check().HealthStateType())
			require.False(t, metricIbLinkedDowned.DeleteLabelValues(dev+"_2"), "a port that left the IB inventory must expire")
		})
	}
}
