// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package machineinfo

import (
	"context"
	"fmt"
	"io/fs"
	"strconv"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/cpuset"
)

type topologyTestCore struct {
	socket int
	cpus   string
}

func topologyTestFS(t *testing.T, online string, groups []topologyTestCore) fstest.MapFS {
	t.Helper()
	files := fstest.MapFS{"online": {Data: []byte(online + "\n")}}
	for _, group := range groups {
		cpus, err := cpuset.Parse(group.cpus)
		require.NoError(t, err)
		for _, id := range cpus.UnsortedList() {
			base := fmt.Sprintf("cpu%d/topology/", id)
			files[base+"physical_package_id"] = &fstest.MapFile{Data: []byte(strconv.Itoa(group.socket) + "\n")}
			files[base+"core_cpus_list"] = &fstest.MapFile{Data: []byte(group.cpus + "\n")}
			// Reused IDs must not merge distinct sibling groups or sockets.
			files[base+"core_id"] = &fstest.MapFile{Data: []byte("0\n")}
		}
	}
	return files
}

func TestReadCPUTopology(t *testing.T) {
	tests := []struct {
		name   string
		online string
		groups []topologyTestCore
		want   cpuTopology
	}{
		{
			name:   "SMT enabled across sockets with reused core IDs",
			online: "0-7",
			groups: []topologyTestCore{{0, "0,4"}, {0, "1,5"}, {1, "2,6"}, {1, "3,7"}},
			want:   cpuTopology{cpusPerCore: 2, numCores: 4, numSockets: 2},
		},
		{
			name:   "SMT disabled",
			online: "0-3",
			groups: []topologyTestCore{{0, "0"}, {0, "1"}, {1, "2"}, {1, "3"}},
			want:   cpuTopology{cpusPerCore: 1, numCores: 4, numSockets: 2},
		},
		{
			name:   "offline siblings cores and socket excluded",
			online: "2,8",
			groups: []topologyTestCore{{3, "2-3"}, {3, "8-9"}, {3, "10-11"}, {7, "12-13"}},
			want:   cpuTopology{cpusPerCore: 1, numCores: 2, numSockets: 1},
		},
		{
			name:   "asymmetric online siblings are not averaged",
			online: "0-3",
			groups: []topologyTestCore{{0, "0-1"}, {0, "2"}, {0, "3"}},
			want:   cpuTopology{numCores: 3, numSockets: 1},
		},
		{
			name:   "partial offline SMT leaves multiplier unknown",
			online: "0-2",
			groups: []topologyTestCore{{0, "0,2"}, {1, "1,3"}},
			want:   cpuTopology{numCores: 2, numSockets: 2},
		},
		{
			name:   "more than two hardware threads per core",
			online: "0-7",
			groups: []topologyTestCore{{0, "0-3"}, {0, "4-7"}},
			want:   cpuTopology{cpusPerCore: 4, numCores: 2, numSockets: 1},
		},
		{
			name:   "unknown package keeps measurable cores",
			online: "0-3",
			groups: []topologyTestCore{{-1, "0,2"}, {-1, "1,3"}},
			want:   cpuTopology{cpusPerCore: 2, numCores: 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := topologyTestFS(t, tt.online, tt.groups)
			got, err := readCPUTopology(context.Background(), files)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Enumeration order must not affect counts: some hosts interleave sockets
// (even CPUs on socket 0, odd on socket 1) while others place SMT siblings in a
// second contiguous half (CPU N and N+cores share a core).
func TestReadCPUTopologyHostEnumerationLayouts(t *testing.T) {
	interleaved := make([]topologyTestCore, 0, 128)
	for id := range 128 {
		interleaved = append(interleaved, topologyTestCore{socket: id % 2, cpus: strconv.Itoa(id)})
	}
	splitSiblings := make([]topologyTestCore, 0, 112)
	for id := range 112 {
		splitSiblings = append(splitSiblings, topologyTestCore{socket: id / 56, cpus: fmt.Sprintf("%d,%d", id, id+112)})
	}

	tests := []struct {
		name   string
		online string
		groups []topologyTestCore
		want   cpuTopology
	}{
		{
			name:   "interleaved sockets with SMT disabled",
			online: "0-127",
			groups: interleaved,
			want:   cpuTopology{cpusPerCore: 1, numCores: 128, numSockets: 2},
		},
		{
			name:   "contiguous sockets with siblings in the upper half",
			online: "0-223",
			groups: splitSiblings,
			want:   cpuTopology{cpusPerCore: 2, numCores: 112, numSockets: 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readCPUTopology(context.Background(), topologyTestFS(t, tt.online, tt.groups))
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReadCPUTopologyLegacySiblingLists(t *testing.T) {
	files := topologyTestFS(t, "0-3", []topologyTestCore{{0, "0,2"}, {0, "1,3"}})
	for id := range 4 {
		base := fmt.Sprintf("cpu%d/topology/", id)
		files[base+"thread_siblings_list"] = files[base+"core_cpus_list"]
		delete(files, base+"core_cpus_list")
	}
	got, err := readCPUTopology(context.Background(), files)
	require.NoError(t, err)
	assert.Equal(t, cpuTopology{cpusPerCore: 2, numCores: 2, numSockets: 1}, got)
}

func TestReadCPUTopologyRejectsIncompleteOrInvalidData(t *testing.T) {
	tests := []struct {
		name  string
		path  string
		value string
	}{
		{name: "missing online list", path: "online"},
		{name: "empty online list", path: "online", value: "\n"},
		{name: "malformed online list", path: "online", value: "0-x"},
		{name: "negative CPU", path: "online", value: "-1,0"},
		{name: "missing online CPU directory", path: "online", value: "0-4"},
		{name: "missing socket", path: "cpu3/topology/physical_package_id"},
		{name: "invalid socket", path: "cpu3/topology/physical_package_id", value: "socket0"},
		{name: "overflow socket", path: "cpu3/topology/physical_package_id", value: "9223372036854775808"},
		{name: "socket disagreement", path: "cpu3/topology/physical_package_id", value: "1"},
		{name: "missing siblings", path: "cpu3/topology/core_cpus_list"},
		{name: "empty siblings", path: "cpu3/topology/core_cpus_list", value: "\n"},
		{name: "invalid siblings", path: "cpu3/topology/core_cpus_list", value: "1-"},
		{name: "reversed sibling range", path: "cpu3/topology/core_cpus_list", value: "3-1"},
		{name: "siblings omit self", path: "cpu3/topology/core_cpus_list", value: "1"},
		{name: "asymmetric sibling membership", path: "cpu3/topology/core_cpus_list", value: "3"},
		{name: "overlapping sibling groups", path: "cpu3/topology/core_cpus_list", value: "0-3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := topologyTestFS(t, "0-3", []topologyTestCore{{0, "0,2"}, {0, "1,3"}})
			if tt.value == "" {
				delete(files, tt.path)
			} else {
				files[tt.path] = &fstest.MapFile{Data: []byte(tt.value)}
			}
			got, err := readCPUTopology(context.Background(), files)
			require.Error(t, err)
			assert.Equal(t, cpuTopology{}, got, "partial topology must not escape on errors")
		})
	}
}

func TestReadCPUTopologyDoesNotHideInvalidModernSiblingList(t *testing.T) {
	files := topologyTestFS(t, "0", []topologyTestCore{{0, "0"}})
	files["cpu0/topology/thread_siblings_list"] = files["cpu0/topology/core_cpus_list"]
	files["cpu0/topology/core_cpus_list"] = &fstest.MapFile{Data: []byte("invalid")}
	_, err := readCPUTopology(context.Background(), files)
	require.Error(t, err)
}

type overlappingSiblingFS struct {
	fs.FS
	firstCPU string
}

func (f *overlappingSiblingFS) ReadFile(name string) ([]byte, error) {
	var cpu string
	switch name {
	case "cpu0/topology/core_cpus_list":
		cpu = "0"
	case "cpu1/topology/core_cpus_list":
		cpu = "1"
	default:
		return fs.ReadFile(f.FS, name)
	}
	if f.firstCPU == "" {
		f.firstCPU = cpu
		return []byte(cpu + "\n"), nil
	}
	return []byte(cpu + "," + f.firstCPU + "\n"), nil
}

func TestReadCPUTopologyRejectsOverlappingSiblingGroups(t *testing.T) {
	files := topologyTestFS(t, "0-1", []topologyTestCore{{0, "0"}, {0, "1"}})
	got, err := readCPUTopology(context.Background(), &overlappingSiblingFS{FS: files})
	require.ErrorContains(t, err, "overlapping sibling topology")
	assert.Equal(t, cpuTopology{}, got)
}

type changingOnlineFS struct {
	fs.FS
	reads         int
	secondPayload string
}

func (f *changingOnlineFS) ReadFile(name string) ([]byte, error) {
	if name == "online" {
		f.reads++
		if f.reads > 1 {
			if f.secondPayload != "" {
				return []byte(f.secondPayload), nil
			}
			return []byte("0-2\n"), nil
		}
	}
	return fs.ReadFile(f.FS, name)
}

func TestReadCPUTopologyRejectsOnlineCPUChanges(t *testing.T) {
	files := topologyTestFS(t, "0-3", []topologyTestCore{{0, "0,2"}, {0, "1,3"}})
	got, err := readCPUTopology(context.Background(), &changingOnlineFS{FS: files})
	require.ErrorContains(t, err, "online CPUs changed")
	assert.Equal(t, cpuTopology{}, got)
}

func TestReadCPUTopologyInvalidSecondOnlineRead(t *testing.T) {
	files := topologyTestFS(t, "0", []topologyTestCore{{0, "0"}})
	sysfs := &changingOnlineFS{FS: files, secondPayload: "0-x\n"}
	got, err := readCPUTopology(context.Background(), sysfs)
	require.ErrorContains(t, err, "invalid CPU list in online")
	assert.Equal(t, cpuTopology{}, got)
	assert.Equal(t, 2, sysfs.reads)
}

func TestReadCPUTopologyCanceled(t *testing.T) {
	files := topologyTestFS(t, "0", []topologyTestCore{{0, "0"}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := readCPUTopology(ctx, files)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, cpuTopology{}, got)
}
