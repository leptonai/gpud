package class

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/dsx-ai-factory/health-validation/collect/observation"
	ibsignals "github.com/dsx-ai-factory/health-validation/collect/signals/infiniband"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReaderFixtureCompatibility(t *testing.T) {
	const root = "testdata/sys-class-infiniband-h100.0"
	devices, err := New(root).Read(t.Context())
	require.NoError(t, err)
	previous, err := LoadDevices(root)
	require.NoError(t, err)
	assert.Equal(t, previous, devices)
}

func portFiles() fstest.MapFS {
	return fstest.MapFS{
		"mlx5_0/fw_ver":             {Data: []byte("28.41.1000\n")},
		"mlx5_0/ports/1/link_layer": {Data: []byte("InfiniBand\n")},
		"mlx5_0/ports/1/state":      {Data: []byte("4: ACTIVE\n")},
		"mlx5_0/ports/1/phys_state": {Data: []byte("5: LinkUp\n")},
		"mlx5_0/ports/1/rate":       {Data: []byte("400 Gb/sec (4X NDR)\n")},
	}
}

func TestReaderOptionalCounters(t *testing.T) {
	files := portFiles()
	files["mlx5_0/ports/1/counters/link_downed"] = &fstest.MapFile{Data: []byte("0")}
	files["mlx5_0/ports/1/counters/port_rcv_data"] = &fstest.MapFile{Data: []byte("23")}
	files["mlx5_0/ports/1/counters/port_xmit_data"] = &fstest.MapFile{Data: []byte("42")}
	files["mlx5_0/ports/1/counters/port_rcv_errors"] = &fstest.MapFile{Data: []byte("N/A (no PMA)")}
	files["mlx5_0/ports/1/hw_counters/rx_write_requests"] = &fstest.MapFile{Data: []byte("123")}
	devices, err := newReader(files).Read(t.Context())
	require.NoError(t, err)
	require.Len(t, devices, 1)
	require.Len(t, devices[0].Ports, 1)
	port := devices[0].Ports[0]
	assert.Equal(t, uint64(0), *port.Counters.LinkDowned)
	assert.Equal(t, uint64(92), *port.Counters.PortRcvData)
	assert.Equal(t, uint64(168), *port.Counters.PortXmitData)
	assert.Equal(t, uint64(123), *port.HWCounters.RxWriteRequests)
	assert.Nil(t, port.Counters.LinkErrorRecovery)
	assert.Nil(t, port.Counters.PortRcvErrors)
	assert.Empty(t, devices[0].BoardID)
	assert.Empty(t, devices[0].HCAType)
}

func TestReaderEnumeration(t *testing.T) {
	files := portFiles()
	for name, file := range portFiles() {
		files[strings.Replace(name, "mlx5_0", "mlx5_2", 1)] = file
		files[strings.Replace(name, "mlx5_0", "mlx5_10", 1)] = file
		files[strings.Replace(name, "mlx5_0", "other", 1)] = file
		if strings.Contains(name, "/ports/1/") {
			files[strings.Replace(name, "/ports/1/", "/ports/10/", 1)] = file
			files[strings.Replace(name, "/ports/1/", "/ports/2/", 1)] = file
		}
	}
	files["mlx5_0/ports/invalid"] = &fstest.MapFile{Mode: fs.ModeDir}
	files["mlx5_0/ports/10/link_layer"] = &fstest.MapFile{Data: []byte("Unknown")}
	files["mlx5_0/ports/2/link_layer"] = &fstest.MapFile{Data: []byte("Ethernet")}
	devices, err := newReader(files, "mlx5_2").Read(t.Context())
	require.NoError(t, err)
	require.Len(t, devices, 2)
	assert.Equal(t, "mlx5_0", devices[0].Name)
	assert.Equal(t, "mlx5_10", devices[1].Name)
	require.Len(t, devices[0].Ports, 3)
	for i, layer := range []string{"InfiniBand", "Ethernet", "Unknown"} {
		assert.Equal(t, []uint{1, 2, 10}[i], devices[0].Ports[i].Port)
		assert.Equal(t, layer, devices[0].Ports[i].LinkLayer)
	}

	devices, err = newReader(files, "mlx5_0", "mlx5_2", "mlx5_10").Read(t.Context())
	require.NoError(t, err)
	assert.Equal(t, Devices{}, devices)

	files = fstest.MapFS{
		"mlx5_0/fw_ver": {Data: []byte("28.41.1000")},
		"mlx5_0/ports":  {Mode: fs.ModeDir},
	}
	devices, err = newReader(files).Read(t.Context())
	require.NoError(t, err)
	require.Len(t, devices, 1)
	assert.Equal(t, []Port{}, devices[0].Ports)
}

type failingFS struct {
	fs.ReadLinkFS // Lstat inspects the leaf without calling Open.
	openErrors    map[string]error
	readErrors    map[string]error
	opens         map[string]int
}

func (f *failingFS) Open(name string) (fs.File, error) {
	f.opens[name]++
	if err := f.openErrors[name]; err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	file, err := f.ReadLinkFS.Open(name)
	if err != nil {
		return nil, err
	}
	// A sysfs counter can return the driver's errno on Read after Open succeeds.
	if err := f.readErrors[name]; err != nil {
		return readErrorFile{File: file, err: &fs.PathError{Op: "read", Path: name, Err: err}}, nil
	}
	return file, nil
}

type readErrorFile struct {
	fs.File
	err error
}

func (f readErrorFile) Read([]byte) (int, error) { return 0, f.err }

func TestReaderFailurePolicy(t *testing.T) {
	const counter = "mlx5_0/ports/1/counters/link_downed"
	for _, tc := range []struct {
		name  string
		path  string
		err   error
		fatal bool
	}{
		{"missing root", ".", fs.ErrNotExist, true},
		{"missing firmware", "mlx5_0/fw_ver", fs.ErrNotExist, true},
		{"missing ports", "mlx5_0/ports", fs.ErrNotExist, true},
		{"missing link layer", "mlx5_0/ports/1/link_layer", fs.ErrNotExist, true},
		{"missing state", "mlx5_0/ports/1/state", fs.ErrNotExist, true},
		{"missing physical state", "mlx5_0/ports/1/phys_state", fs.ErrNotExist, true},
		{"missing rate", "mlx5_0/ports/1/rate", fs.ErrNotExist, true},
		{"missing board", "mlx5_0/board_id", fs.ErrNotExist, false},
		{"denied board", "mlx5_0/board_id", fs.ErrPermission, true},
		{"denied hca type", "mlx5_0/hca_type", fs.ErrPermission, true},
		{"missing counters", "mlx5_0/ports/1/counters", fs.ErrNotExist, false},
		{"denied counters", "mlx5_0/ports/1/counters", fs.ErrPermission, false},
		{"denied hw counters", "mlx5_0/ports/1/hw_counters", fs.ErrPermission, false},
		{"missing counter", counter, fs.ErrNotExist, false},
		{"denied counter", counter, fs.ErrPermission, false},
		{"restricted counter", counter, syscall.EINVAL, false},
		{"unsupported counter", counter, syscall.EOPNOTSUPP, false},
		{"broken counter", counter, errors.New("I/O error"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := portFiles()
			files[counter] = &fstest.MapFile{Data: []byte("0")}
			failing := &failingFS{ReadLinkFS: files, openErrors: map[string]error{tc.path: tc.err}, opens: make(map[string]int)}
			devices, err := newReader(failing).Read(t.Context())
			if tc.fatal {
				require.Error(t, err)
				assert.Nil(t, devices, "required failures must not return partial health data")
			} else {
				require.NoError(t, err)
				if tc.name == "missing board" || tc.name == "denied hw counters" {
					assert.Equal(t, uint64(0), *devices[0].Ports[0].Counters.LinkDowned)
				} else {
					assert.Nil(t, devices[0].Ports[0].Counters.LinkDowned)
				}
			}
		})
	}
}

func TestReaderRejectsInvalidValues(t *testing.T) {
	for _, tc := range []struct{ path, value string }{
		{"state", "unknown"},
		{"phys_state", "-1: LinkUp"},
		{"rate", "NaN Gb/sec"},
		{"counters/link_downed", "-1"},
		{"counters/port_rcv_data", "4611686018427387904"},
	} {
		t.Run(tc.path+"/"+tc.value, func(t *testing.T) {
			files := portFiles()
			files["mlx5_0/ports/1/"+tc.path] = &fstest.MapFile{Data: []byte(tc.value)}
			devices, err := newReader(files).Read(t.Context())
			require.Error(t, err)
			assert.Nil(t, devices)
		})
	}
}

func TestReaderRestrictedCounterCache(t *testing.T) {
	for _, group := range []string{"counters/link_downed", "hw_counters/rx_write_requests"} {
		t.Run(group, func(t *testing.T) {
			name := "mlx5_0/ports/1/" + group
			files := portFiles()
			files[name] = &fstest.MapFile{Data: []byte("0")}
			failing := &failingFS{ReadLinkFS: files, openErrors: map[string]error{name: syscall.EINVAL}, opens: make(map[string]int)}
			reader := newReader(failing)
			_, err := reader.Read(t.Context())
			require.NoError(t, err)
			delete(failing.openErrors, name)
			// Port state is refreshed while the restricted counter remains cached.
			files["mlx5_0/ports/1/state"].Data = []byte("1: DOWN")
			devices, err := reader.Read(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "DOWN", devices[0].Ports[0].State)
			assert.Nil(t, devices[0].Ports[0].Counters.LinkDowned)
			assert.Nil(t, devices[0].Ports[0].HWCounters.RxWriteRequests)
			assert.Equal(t, 1, failing.opens[name])
			_, err = newReader(failing).Read(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 2, failing.opens[name], "a new source retries restricted counters")
		})
	}
}

func TestReaderCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	devices, err := newReader(portFiles()).Read(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, devices)
}

func TestReaderRetryExceededCounter(t *testing.T) {
	const dir = "mlx5_0/ports/1/hw_counters/"
	const name = dir + "req_transport_retries_exceeded"
	for _, tc := range []struct {
		name  string
		file  *fstest.MapFile
		err   error
		fatal bool
	}{
		{name: "unavailable", file: &fstest.MapFile{Data: []byte("N/A (no PMA)")}},
		{name: "nonregular", file: &fstest.MapFile{Mode: fs.ModeDir}},
		{name: "leaf symlink", file: &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("local_ack_timeout_err")}},
		{name: "unsupported", err: syscall.EOPNOTSUPP},
		{name: "restricted", err: syscall.EINVAL},
		{name: "permission denied", err: fs.ErrPermission},
		{name: "I/O error", err: syscall.EIO, fatal: true},
		{name: "malformed", file: &fstest.MapFile{Data: []byte("bad value")}, fatal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := portFiles()
			files[dir+"local_ack_timeout_err"] = &fstest.MapFile{Data: []byte("7")}
			files[name] = &fstest.MapFile{Data: []byte("1")}
			if tc.file != nil {
				files[name] = tc.file
			}
			failing := &failingFS{ReadLinkFS: files, readErrors: map[string]error{name: tc.err}, opens: make(map[string]int)}
			reader := newReader(failing)
			devices, err := reader.Read(t.Context())
			if tc.file != nil && !tc.file.Mode.IsRegular() {
				require.Zero(t, failing.opens[name])
			} else {
				require.Equal(t, 1, failing.opens[name])
			}
			if tc.fatal {
				require.ErrorContains(t, err, name)
				require.Nil(t, devices)
				return
			}
			require.NoError(t, err)
			require.Nil(t, devices[0].Ports[0].HWCounters.ReqTransportRetriesExceeded)
			require.Equal(t, new(uint64(7)), devices[0].Ports[0].HWCounters.LocalAckTimeoutErr)
			if tc.err != syscall.EINVAL && tc.err != syscall.EOPNOTSUPP {
				return
			}
			delete(failing.readErrors, name)
			devices, err = reader.Read(t.Context())
			require.NoError(t, err)
			if tc.err == syscall.EINVAL {
				require.Nil(t, devices[0].Ports[0].HWCounters.ReqTransportRetriesExceeded)
				require.Equal(t, 1, failing.opens[name], "a restricted function is only probed once")
			} else {
				require.Equal(t, new(uint64(1)), devices[0].Ports[0].HWCounters.ReqTransportRetriesExceeded)
				require.Equal(t, 2, failing.opens[name], "an unsupported read can recover on the next check")
			}
		})
	}
}

func TestDevicesFromObservations(t *testing.T) {
	port := observation.InfiniBandPortTarget("mlx5_0", 1)
	for _, tc := range []struct {
		name      string
		batch     *observation.ObservationBatch
		wantError bool
	}{
		{name: "nil batch", wantError: true},
		{name: "empty inventory", batch: &observation.ObservationBatch{}},
		{name: "nil observation", batch: &observation.ObservationBatch{Observations: []*observation.Observation{nil}}, wantError: true},
		{name: "missing outcome", batch: &observation.ObservationBatch{Observations: []*observation.Observation{{SignalId: ibsignals.State.ID(), Target: port}}}, wantError: true},
		{name: "required value unavailable", batch: &observation.ObservationBatch{Observations: []*observation.Observation{{
			SignalId: ibsignals.State.ID(), Target: port,
			Outcome: &observation.Observation_NoValue{NoValue: &observation.NoValue{Reason: observation.NoValueReasonNotSupported}},
		}}}, wantError: true},
		{name: "optional counter unsupported", batch: &observation.ObservationBatch{Observations: []*observation.Observation{{
			SignalId: ibsignals.LinkDowned.ID(), Target: port,
			Outcome: &observation.Observation_NoValue{NoValue: &observation.NoValue{Reason: observation.NoValueReasonNotSupported}},
		}}}},
		{name: "whole collection unavailable", batch: &observation.ObservationBatch{Observations: []*observation.Observation{{
			SignalId: ibsignals.BoardID.ID(),
			Outcome:  &observation.Observation_CollectionError{CollectionError: &observation.CollectionError{Category: observation.CollectionErrorCategoryUnavailable, Operation: "read"}},
		}}}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			devices, err := devicesFromObservations(tc.batch)
			if tc.wantError {
				require.Error(t, err)
				assert.Nil(t, devices)
			} else {
				require.NoError(t, err)
				assert.Equal(t, Devices{}, devices)
			}
		})
	}
}

func TestWideCountersPreservePort(t *testing.T) {
	files := portFiles()
	files["mlx5_0/ports/1/link_layer"].Data = []byte("Unspecified")
	files["mlx5_0/ports/1/counters/port_rcv_data"] = &fstest.MapFile{Data: []byte("2305843009213693952")}
	files["mlx5_0/ports/1/counters/link_downed"] = &fstest.MapFile{Data: []byte("2")}
	devices, err := newReader(files).Read(t.Context())
	require.NoError(t, err)
	require.Len(t, devices, 1)
	require.Len(t, devices[0].Ports, 1)
	port := devices[0].Ports[0]
	require.Equal(t, "Unspecified", port.LinkLayer)
	require.Equal(t, uint64(1)<<63, *port.Counters.PortRcvData)
	require.Equal(t, uint64(2), *port.Counters.LinkDowned)
}

func TestPortCounterWireTypes(t *testing.T) {
	for _, tc := range []struct {
		value *observation.Value
		want  uint64
		valid bool
	}{
		{&observation.Value{Kind: &observation.Value_UintValue{UintValue: ^uint64(0)}}, ^uint64(0), true},
		{&observation.Value{Kind: &observation.Value_IntValue{IntValue: 0}}, 0, true},
		{&observation.Value{Kind: &observation.Value_IntValue{IntValue: -1}}, 0, false},
		{&observation.Value{Kind: &observation.Value_StringValue{StringValue: "0"}}, 0, false},
	} {
		var port Port
		err := setPortValue(&port, &observation.Observation{SignalId: ibsignals.LinkDowned.ID(), Outcome: &observation.Observation_Value{Value: tc.value}})
		if tc.valid {
			require.NoError(t, err)
			require.Equal(t, tc.want, *port.Counters.LinkDowned)
		} else {
			require.Error(t, err)
			require.Nil(t, port.Counters.LinkDowned)
		}
	}
}

func TestPortSignalTypes(t *testing.T) {
	for _, tc := range []struct {
		signal string
		value  *observation.Value
	}{
		{ibsignals.LinkLayer.ID(), &observation.Value{Kind: &observation.Value_IntValue{IntValue: 1}}},
		{ibsignals.RateGbps.ID(), &observation.Value{Kind: &observation.Value_StringValue{StringValue: "100"}}},
		{ibsignals.RateGbps.ID(), &observation.Value{Kind: &observation.Value_DoubleValue{DoubleValue: -1}}},
		{ibsignals.RateGbps.ID(), &observation.Value{Kind: &observation.Value_DoubleValue{DoubleValue: math.NaN()}}},
		{ibsignals.RateGbps.ID(), &observation.Value{Kind: &observation.Value_DoubleValue{DoubleValue: math.Inf(1)}}},
	} {
		var port Port
		err := setPortValue(&port, &observation.Observation{SignalId: tc.signal, Outcome: &observation.Observation_Value{Value: tc.value}})
		require.Error(t, err)
		require.Equal(t, Port{}, port)
	}
	for _, signal := range []string{ibsignals.State.ID(), ibsignals.PhysicalState.ID()} {
		var port Port
		value := &observation.Value{Kind: &observation.Value_UintValue{UintValue: math.MaxUint64}}
		err := setPortValue(&port, &observation.Observation{SignalId: signal, Outcome: &observation.Observation_Value{Value: value}})
		if strconv.IntSize == 32 {
			require.ErrorContains(t, err, "overflows")
			require.Equal(t, Port{}, port)
		} else {
			require.NoError(t, err)
			require.Equal(t, ^uint(0), port.StateID|port.PhysStateID)
		}
	}
}

func TestDeviceSignalsRequireText(t *testing.T) {
	for _, id := range []string{ibsignals.FirmwareVersion.ID(), ibsignals.BoardID.ID(), ibsignals.HCAType.ID()} {
		reading := &observation.Observation{SignalId: id, Outcome: &observation.Observation_Value{Value: &observation.Value{Kind: &observation.Value_UintValue{UintValue: 1}}}}
		_, err := devicesFromObservations(&observation.ObservationBatch{Observations: []*observation.Observation{reading}})
		require.ErrorContains(t, err, "requires text")
	}
}

func TestUnsupportedPortSignal(t *testing.T) {
	for _, value := range []*observation.Value{nil,
		{Kind: &observation.Value_StringValue{StringValue: "unknown"}},
		{Kind: &observation.Value_UintValue{UintValue: 1}},
	} {
		var port Port
		err := setPortValue(&port, &observation.Observation{SignalId: "unknown", Outcome: &observation.Observation_Value{Value: value}})
		require.ErrorContains(t, err, "unsupported InfiniBand signal unknown")
		require.Equal(t, Port{}, port)
	}
}

func TestDevicesFromObservationsRejectsStateWithoutPort(t *testing.T) {
	signal := ibsignals.State.ID()
	reading := &observation.Observation{
		SignalId: signal,
		Target:   observation.InfiniBandDeviceTarget("mlx5_0"),
		Outcome:  &observation.Observation_Value{Value: &observation.Value{Kind: &observation.Value_UintValue{UintValue: 4}}},
	}
	devices, err := devicesFromObservations(&observation.ObservationBatch{Observations: []*observation.Observation{reading}})
	require.ErrorContains(t, err, signal)
	require.ErrorContains(t, err, "has no port target")
	require.Nil(t, devices)
}

func TestDevicesFromObservationsRejectsTextState(t *testing.T) {
	port := observation.InfiniBandPortTarget("mlx5_0", 1)
	signal := ibsignals.State.ID()
	batch := &observation.ObservationBatch{Observations: []*observation.Observation{
		{SignalId: signal, Target: port, Outcome: &observation.Observation_Value{Value: &observation.Value{Kind: &observation.Value_UintValue{UintValue: 4}}}},
		{SignalId: signal, Target: port, Outcome: &observation.Observation_Value{Value: &observation.Value{Kind: &observation.Value_StringValue{StringValue: "ACTIVE"}}}},
	}}
	devices, err := devicesFromObservations(batch)
	require.ErrorContains(t, err, signal)
	require.ErrorContains(t, err, "requires an integer")
	require.Nil(t, devices)
}

func TestPortCounterSignalMappings(t *testing.T) {
	const value uint64 = 42
	for _, tc := range []struct {
		name   string
		signal string
		set    func(*Port)
	}{
		{"port receive discards", ibsignals.PortRcvDiscards.ID(), func(p *Port) { p.Counters.PortRcvDiscards = new(value) }},
		{"hardware NP CNP sent", ibsignals.HardwareNpCnpSent.ID(), func(p *Port) { p.HWCounters.NpCnpSent = new(value) }},
		{"hardware NP ECN marked RoCE packets", ibsignals.HardwareNpEcnMarkedRocePackets.ID(), func(p *Port) { p.HWCounters.NpEcnMarkedRocePackets = new(value) }},
		{"hardware RP CNP handled", ibsignals.HardwareRpCnpHandled.ID(), func(p *Port) { p.HWCounters.RpCnpHandled = new(value) }},
		{"hardware RP CNP ignored", ibsignals.HardwareRpCnpIgnored.ID(), func(p *Port) { p.HWCounters.RpCnpIgnored = new(value) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var port, want Port
			tc.set(&want)
			reading := &observation.Observation{SignalId: tc.signal, Outcome: &observation.Observation_Value{Value: &observation.Value{Kind: &observation.Value_UintValue{UintValue: value}}}}
			require.NoError(t, setPortValue(&port, reading))
			require.Equal(t, want, port)
		})
	}
}

func TestPortRejectsInvalidStateAndRate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal string
		value  *observation.Value
		error  string
	}{
		{"negative state", ibsignals.State.ID(), &observation.Value{Kind: &observation.Value_IntValue{IntValue: -1}}, "negative InfiniBand value"},
		{"non-integer rate", ibsignals.Rate.ID(), &observation.Value{Kind: &observation.Value_StringValue{StringValue: "400"}}, "requires an integer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := Port{StateID: 4, Rate: 400}
			original := port
			reading := &observation.Observation{SignalId: tc.signal, Outcome: &observation.Observation_Value{Value: tc.value}}
			err := setPortValue(&port, reading)
			require.ErrorContains(t, err, tc.error)
			require.Equal(t, original, port)
		})
	}
}
