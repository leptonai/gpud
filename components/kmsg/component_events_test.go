package kmsg_test

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	kmsgsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/kmsg"
	kmsgsource "github.com/dsx-ai-factory/health-validation/collect/source/kmsg"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/components/accelerator/nvidia/infiniband"
	"github.com/leptonai/gpud/components/accelerator/nvidia/nccl"
	"github.com/leptonai/gpud/components/accelerator/nvidia/nvlink"
	"github.com/leptonai/gpud/components/accelerator/nvidia/peermem"
	"github.com/leptonai/gpud/components/cpu"
	"github.com/leptonai/gpud/components/disk"
	componentkmsg "github.com/leptonai/gpud/components/kmsg"
	"github.com/leptonai/gpud/components/nfs"
	componentos "github.com/leptonai/gpud/components/os"
	"github.com/leptonai/gpud/pkg/eventstore"
	"github.com/leptonai/gpud/pkg/host"
	"github.com/leptonai/gpud/pkg/pstore"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestSensorRecordsReachExistingComponentMatchers(t *testing.T) {
	for _, tc := range []struct {
		component            string
		newComponent         components.InitFunc
		line, event, message string
	}{
		{cpu.Name, cpu.New, "INFO: task worker:1177 blocked for more than 120 seconds.", "cpu_blocked_too_long", "CPU task blocked for more than 120 seconds (worker:1177)"},
		{disk.Name, disk.New, "EXT4-fs (md0): Remounting filesystem read-only", "filesystem_read_only", "filesystem remounted as read-only due to errors"},
		{nfs.Name, nfs.New, "nfs: server 192.0.2.1 not responding, timed out", "nfs_server_not_responding", "NFS server not responding: 192.0.2.1"},
		{componentos.Name, componentos.New, "VFS: file-max limit 1000000 reached", "vfs_file_max_limit_reached", "VFS file-max limit reached"},
		{nccl.Name, nccl.New, "worker[123]: segfault at 7f797fe00000 in libnccl.so.2", "nvidia_nccl_segfault_in_libnccl", "NCCL communication error (segfault in libnccl.so)"},
		{nvlink.Name, nvlink.New, "NVRM: knvlinkUpdatePostRxDetectLinkMask_GH100: Failed to update Rx Detect Link mask!", "nvlink_post_rx_detect_failure", "NVIDIA driver failed to update an NVLink post-RX-detection link mask (boot ID: boot)"},
		{peermem.Name, peermem.New, "nvidia-peermem nv_get_p2p_free_callback:127 ERROR detected invalid context, skipping further processing", "nvidia_peermem_invalid_context", "peermem error detected (possible GPU communication issue)"},
		{infiniband.Name, infiniband.New, "mlx5_core 0000:5c:00.0: Detected insufficient power on the PCIe slot (27W).", "pci_power_insufficient", "Insufficient power on MLX5 PCIe slot"},
	} {
		t.Run(tc.component, func(t *testing.T) {
			if tc.component == nfs.Name && runtime.GOOS != "linux" {
				t.Skip("NFS subscribes only on Linux")
			}
			dbRW, dbRO, cleanup := sqlite.OpenTestDB(t)
			defer cleanup()
			store, err := eventstore.New(dbRW, dbRO, eventstore.DefaultRetention)
			require.NoError(t, err)
			bucket, err := store.Bucket(tc.component)
			require.NoError(t, err)
			defer bucket.Close()
			at := time.Now().UTC().Truncate(time.Second).Add(-25 * time.Hour)
			records := []kmsgsource.Message{
				{BootID: "boot", Sequence: 1, Timestamp: at, Priority: 3, Body: tc.line},
				{BootID: "boot", Sequence: 2, Timestamp: at, Priority: 6, Body: "unrelated kernel message"},
			}
			mockey.PatchConvey("sensor replay across a daemon restart", t, func() {
				mockey.Mock(os.Geteuid).Return(0).Build()
				mockey.Mock(host.BootID).Return("boot").Build()
				if tc.component == componentos.Name {
					mockey.Mock(os.Stat).When(func(path string) bool { return path == pstore.DefaultPstoreDir }).Return(nil, os.ErrNotExist).Build()
				}
				mockey.Mock((*componentkmsg.Stream).Subscribe).To(func(_ *componentkmsg.Stream, ctx context.Context, consume func(context.Context, *observation.ObservationBatch), done func()) (func(), error) {
					sensor, err := kmsgsensor.New(func(context.Context) ([]kmsgsource.Message, error) { return records, errors.New("partial kernel read") }, map[string]string{"gpud.kernel_record": `(?s).*`})
					require.NoError(t, err)
					batch, err := componentkmsg.Measure(ctx, sensor)
					require.NoError(t, err)
					consume(ctx, batch)
					consume(ctx, batch)
					done()
					return func() {}, nil
				}).Build()
				for generation := range 2 {
					if generation > 0 {
						records = append(records, kmsgsource.Message{BootID: "boot", Sequence: 3, Timestamp: at.Add(25 * time.Hour), Priority: 3, Body: tc.line})
					}
					comp, err := tc.newComponent(&components.GPUdInstance{RootCtx: t.Context(), EventStore: store, DBRW: dbRW, DBRO: dbRO, ExperimentalHealthValidation: true})
					require.NoError(t, err)
					latest := records[len(records)-1].Timestamp
					require.Eventually(t, func() bool {
						events, err := bucket.Get(t.Context(), latest.Add(-time.Second))
						return err == nil && len(events) > 0
					}, 5*time.Second, 10*time.Millisecond)
					require.NoError(t, comp.Close())
					events, err := bucket.Get(t.Context(), at.Add(-time.Second))
					require.NoError(t, err)
					require.Len(t, events, generation+1)
					for _, event := range events {
						require.Equal(t, tc.event, event.Name)
						require.Equal(t, tc.message, event.Message)
						require.Equal(t, string(apiv1.EventTypeWarning), event.Type)
					}
				}
			})
		})
	}
}
