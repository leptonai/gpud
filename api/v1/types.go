// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/olekukonko/tablewriter"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// HealthStateType defines the health state of a component.
type HealthStateType string

const (
	HealthStateTypeHealthy      HealthStateType = "Healthy"
	HealthStateTypeUnhealthy    HealthStateType = "Unhealthy"
	HealthStateTypeDegraded     HealthStateType = "Degraded"
	HealthStateTypeInitializing HealthStateType = "Initializing"
)

// ComponentType defines the type of a component.
type ComponentType string

const (
	// ComponentTypeCustomPlugin represents a custom plugin of GPUd.
	ComponentTypeCustomPlugin ComponentType = "custom-plugin"
)

// RunModeType defines the run mode of a component.
type RunModeType string

const (
	// RunModeTypeAuto is the run mode that runs automatically with the specified interval
	// when enabled as a component.
	RunModeTypeAuto RunModeType = "auto"
	// RunModeTypeManual is the run mode that requires manual trigger to run the check.
	RunModeTypeManual RunModeType = "manual"
)

// HealthState represents the health state of a component.
// The healthiness of the component is already evaluated at the component level,
// so the health state here is to provide more details about the healthiness,
// and other data for the control plane to decide how to alert and remediate the issue.
type HealthState struct {
	Evaluation
	FaultScope FaultScope `json:"fault_scope,omitempty"`

	// Time represents when the event happened.
	Time metav1.Time `json:"time"`

	// Component represents the component name.
	Component string `json:"component,omitempty"`
	// ComponentType represents the type of the component.
	// It is either "" (just 'component') or "custom-plugin".
	ComponentType ComponentType `json:"component_type,omitempty"`

	// Name is the name of the state,
	// can be different from the component name.
	Name string `json:"name,omitempty"`

	// RunMode is the run mode of the state.
	// It can be "manual" that requires manual trigger to run the check.
	// Or it can be empty that runs the check periodically.
	RunMode RunModeType `json:"run_mode,omitempty"`

	// Health represents the health level of the state,
	// including StateHealthy, StateUnhealthy and StateDegraded.
	// StateDegraded is similar to Unhealthy which also can trigger alerts
	// for users or operators, but what StateDegraded means is that the
	// issue detected does not affect users’ workload.
	Health HealthStateType `json:"health,omitempty"`

	// Reason represents what happened or detected by GPUd if it isn’t healthy.
	Reason string `json:"reason,omitempty"`

	// Error represents the detailed error information, which will be shown
	// as More Information to help analyze why it isn’t healthy.
	Error string `json:"error,omitempty"`

	// SuggestedActions represents the suggested actions to mitigate the issue.
	SuggestedActions *SuggestedActions `json:"suggested_actions,omitempty"`

	// ExtraInfo represents the extra information of the state.
	ExtraInfo map[string]string `json:"extra_info,omitempty"`

	// RawOutput represents the raw output of the health checker.
	// e.g., If a custom plugin runs a Python script, the raw output
	// is the stdout/stderr of the script.
	// The maximum length of the raw output is 4096 bytes.
	RawOutput string `json:"raw_output,omitempty"`
}

type HealthStates []HealthState

type ComponentHealthStates struct {
	Component string       `json:"component"`
	States    HealthStates `json:"states"`
}

type GPUdComponentHealthStates []ComponentHealthStates

// Event represents an event that happened in a component at a specific time.
// A single event itself does not dictate whether the component is healthy or not.
// The healthiness of the component is evaluated at the component health state level.
type Event struct {
	// Component represents which component generated the event.
	Component string `json:"component,omitempty"`

	// Time represents when the event happened.
	Time metav1.Time `json:"time"`

	// Name represents the name of the event.
	Name string `json:"name,omitempty"`

	// Type represents the type of the event.
	Type EventType `json:"type,omitempty"`

	// Message represents the detailed message of the event.
	Message string `json:"message,omitempty"`
}

type Events []Event

type ComponentEvents struct {
	Component string    `json:"component"`
	StartTime time.Time `json:"startTime"`
	EndTime   time.Time `json:"endTime"`
	Events    Events    `json:"events"`
}

type GPUdComponentEvents []ComponentEvents

type Metric struct {
	UnixSeconds int64             `json:"unix_seconds"`
	Name        string            `json:"name"`
	Labels      map[string]string `json:"labels,omitempty"`
	Value       float64           `json:"value"`
}

type Metrics []Metric

type ComponentMetrics struct {
	Component string  `json:"component"`
	Metrics   Metrics `json:"metrics"`
}

type GPUdComponentMetrics []ComponentMetrics

type Info struct {
	States  HealthStates `json:"states"`
	Events  Events       `json:"events"`
	Metrics Metrics      `json:"metrics"`
}

type ComponentInfo struct {
	Component string    `json:"component"`
	StartTime time.Time `json:"startTime"`
	EndTime   time.Time `json:"endTime"`
	Info      Info      `json:"info"`
}

type GPUdComponentInfos []ComponentInfo

type PackageStatus struct {
	Name           string       `json:"name"`
	Phase          PackagePhase `json:"phase"`
	Status         string       `json:"status"`
	CurrentVersion string       `json:"current_version"`
}

type PackagePhase string

const (
	InstalledPhase  PackagePhase = "Installed"
	InstallingPhase PackagePhase = "Installing"
	UnknownPhase    PackagePhase = "Unknown"
	SkippedPhase    PackagePhase = "Skipped"
)

type RepairActionType string

const (
	// RepairActionTypeCheckSharedFabric requests domain triage before any local repair.
	RepairActionTypeCheckSharedFabric RepairActionType = "CHECK_SHARED_FABRIC"

	// RepairActionTypeIgnoreNoActionRequired represents a suggested action to ignore the issue,
	// meaning no action is needed until further notice.
	RepairActionTypeIgnoreNoActionRequired RepairActionType = "IGNORE_NO_ACTION_REQUIRED"

	// RepairActionTypeRebootSystem represents a suggested action to reboot the system.
	// Specific to NVIDIA GPUs, this implies GPU reset by rebooting the system.
	RepairActionTypeRebootSystem RepairActionType = "REBOOT_SYSTEM"

	// RepairActionTypeHardwareInspection represents a suggested action for hardware inspection
	// and repair if any issue is found. This often involves data center (or cloud provider) support
	// to physically check/repair the machine.
	RepairActionTypeHardwareInspection RepairActionType = "HARDWARE_INSPECTION"

	// RepairActionTypeCheckUserApp represents a suggested action to check the user application.
	// For instance, NVIDIA may report XID 45 as user app error, but the underlying GPU might have other issues
	// thus requires further diagnosis of the application and the GPU.
	RepairActionTypeCheckUserAppAndGPU RepairActionType = "CHECK_USER_APP_AND_GPU"
)

// SuggestedActions represents a set of suggested actions to mitigate an issue.
type SuggestedActions struct {
	// Description describes the issue in detail.
	Description string `json:"description"`

	// A list of repair actions to mitigate the issue.
	RepairActions []RepairActionType `json:"repair_actions"`
}

func (sa *SuggestedActions) DescribeActions() string {
	acts := make([]string, 0)
	for _, act := range sa.RepairActions {
		acts = append(acts, string(act))
	}
	return strings.Join(acts, ", ")
}

type EventType string

const (
	EventTypeUnknown EventType = "Unknown"

	// EventTypeInfo represents a general event that requires no action.
	// Info - Informative, no further action needed.
	EventTypeInfo EventType = "Info"

	// EventTypeWarning represents an event that may impact workloads.
	// Warning - Some issue happened but no further action needed, expecting automatic recovery.
	EventTypeWarning EventType = "Warning"

	// EventTypeCritical represents an event that is definitely impacting workloads
	// and requires immediate attention.
	// Critical - Some critical issue happened thus action required, not a hardware issue.
	EventTypeCritical EventType = "Critical"

	// EventTypeFatal represents a fatal event that impacts wide systems
	// and requires immediate attention and action.
	// Fatal - Fatal/hardware issue occurred thus immediate action required, may require reboot/hardware repair.
	EventTypeFatal EventType = "Fatal"
)

func EventTypeFromString(s string) EventType {
	switch s {
	case "Info":
		return EventTypeInfo
	case "Warning":
		return EventTypeWarning
	case "Critical":
		return EventTypeCritical
	case "Fatal":
		return EventTypeFatal
	default:
		return EventTypeUnknown
	}
}

type MachineInfo struct {
	// GPUdVersion represents the current version of GPUd
	GPUdVersion string `json:"gpudVersion,omitempty"`
	// GPUDriverVersion represents the current version of GPU driver installed
	GPUDriverVersion string `json:"gpuDriverVersion,omitempty"`
	// CUDAVersion represents the current version of cuda library.
	CUDAVersion string `json:"cudaVersion,omitempty"`
	// ContainerRuntime Version reported by the node through runtime remote API (e.g. containerd://1.4.2).
	ContainerRuntimeVersion string `json:"containerRuntimeVersion,omitempty"`
	// TailscaleVersion represents the version of the tailscale client binary (e.g. 1.76.6).
	TailscaleVersion string `json:"tailscaleVersion,omitempty"`
	// Kernel Version reported by the node from 'uname -r' (e.g. 3.16.0-0.bpo.4-amd64).
	KernelVersion string `json:"kernelVersion,omitempty"`
	// OS Image reported by the node from /etc/os-release (e.g. Debian GNU/Linux 7 (wheezy)).
	OSImage string `json:"osImage,omitempty"`
	// The Operating System reported by the node
	OperatingSystem string `json:"operatingSystem,omitempty"`
	// SystemUUID comes from https://github.com/google/cadvisor/blob/master/utils/sysfs/sysfs.go#L442
	SystemUUID string `json:"systemUUID,omitempty"`
	// MachineID is collected by GPUd. It comes from /etc/machine-id or /var/lib/dbus/machine-id
	MachineID string `json:"machineID,omitempty"`
	// BootID is collected by GPUd.
	BootID string `json:"bootID,omitempty"`
	// Hostname is the current host of machine
	Hostname string `json:"hostname,omitempty"`
	// Uptime represents when the machine up
	Uptime metav1.Time `json:"uptime,omitempty"`

	// CPUInfo is the CPU info of the machine.
	CPUInfo *MachineCPUInfo `json:"cpuInfo,omitempty"`
	// MemoryInfo is the memory info of the machine.
	MemoryInfo *MachineMemoryInfo `json:"memoryInfo,omitempty"`
	// GPUInfo is the GPU info of the machine.
	GPUInfo *MachineGPUInfo `json:"gpuInfo,omitempty"`
	// DiskInfo is the Disk info of the machine.
	DiskInfo *MachineDiskInfo `json:"diskInfo,omitempty"`
	// NICInfo is the network info of the machine.
	NICInfo *MachineNICInfo `json:"nicInfo,omitempty"`

	// Firmware lists the firmware and host software versions read on the node,
	// one entry per (component, version), sorted by component and then version.
	// GPUd refreshes it at startup and every 4 hours.
	// Omitted when nothing was collected; consumers must treat absence as unknown.
	Firmware []MachineFirmware `json:"firmware,omitempty"`
}

// Firmware component names reported in MachineFirmware.Component.
const (
	// FirmwareComponentGPU is the GPU VBIOS version read through NVML.
	FirmwareComponentGPU = "GPU"
	// FirmwareComponentCX8 is the firmware of a ConnectX-8 NIC (PCI device 0x1023).
	FirmwareComponentCX8 = "cx8"
	// FirmwareComponentCX8AWS is the firmware of a ConnectX-8 NIC whose PSID starts with "AS".
	FirmwareComponentCX8AWS = "cx8-aws"
	// FirmwareComponentBF3NIC is the firmware of a BlueField-3 NIC (PCI device 0xa2dc).
	FirmwareComponentBF3NIC = "bf3_nic"
	// FirmwareComponentHMCSBIOS is the system BIOS version of an NVIDIA Grace bare-metal host.
	FirmwareComponentHMCSBIOS = "hmc-sbios"
	// FirmwareComponentDOCAHost is the version of the installed DOCA host package.
	FirmwareComponentDOCAHost = "doca_host"
)

// MachineFirmware is one version of one firmware component. Instances of the
// same component that run the same version share one entry.
type MachineFirmware struct {
	// Component is one of "GPU", "cx8", "cx8-aws", "bf3_nic", "hmc-sbios" or "doca_host".
	Component string `json:"component"`
	// Version is the version string as read on the node, without normalization.
	Version string `json:"version"`
	// Instances is the number of instances that run this version.
	Instances int32 `json:"instances"`
	// InstanceNames names the instances in natural order: "gpu1".."gpuN" by PCI bus ID
	// for GPUs, and the InfiniBand device name of each card for NICs.
	// Omitted for host-level components ("hmc-sbios", "doca_host").
	InstanceNames []string `json:"instanceNames,omitempty"`
	// LastUpdated is the UTC time, in whole seconds, of the read that produced this entry.
	LastUpdated metav1.Time `json:"lastUpdated"`
}

func (i *MachineInfo) RenderTable(wr io.Writer) {
	table := tablewriter.NewWriter(wr)
	table.SetAlignment(tablewriter.ALIGN_CENTER)
	table.Append([]string{"GPUd Version", i.GPUdVersion})
	table.Append([]string{"Container Runtime Version", i.ContainerRuntimeVersion})
	table.Append([]string{"OS Image", i.OSImage})
	table.Append([]string{"Kernel Version", i.KernelVersion})

	if i.CPUInfo != nil {
		table.Append([]string{"CPU Type", i.CPUInfo.Type})
		table.Append([]string{"CPU Manufacturer", i.CPUInfo.Manufacturer})
		table.Append([]string{"CPU Architecture", i.CPUInfo.Architecture})
		table.Append([]string{"CPU Logical Cores", fmt.Sprintf("%d", i.CPUInfo.LogicalCores)})
		if i.CPUInfo.CPUsPerCore > 0 {
			table.Append([]string{"CPU Threads Per Core", fmt.Sprintf("%d", i.CPUInfo.CPUsPerCore)})
		}
		if i.CPUInfo.NumCores > 0 {
			table.Append([]string{"CPU Physical Cores", fmt.Sprintf("%d", i.CPUInfo.NumCores)})
		}
		if i.CPUInfo.NumSockets > 0 {
			table.Append([]string{"CPU Sockets", fmt.Sprintf("%d", i.CPUInfo.NumSockets)})
		}
	}
	if i.MemoryInfo != nil {
		table.Append([]string{"Memory Total", humanize.IBytes(i.MemoryInfo.TotalBytes)})
	}

	table.Append([]string{"CUDA Version", i.CUDAVersion})
	if i.GPUInfo != nil {
		table.Append([]string{"GPU Driver Version", i.GPUDriverVersion})
		table.Append([]string{"GPU Product", i.GPUInfo.Product})
		table.Append([]string{"GPU Manufacturer", i.GPUInfo.Manufacturer})
		table.Append([]string{"GPU Architecture", i.GPUInfo.Architecture})
		table.Append([]string{"GPU Memory", i.GPUInfo.Memory})
	}

	if i.GPUInfo != nil {
		if i.GPUInfo.ClusterUUID != "" {
			table.Append([]string{"GPU Fabric Cluster UUID", i.GPUInfo.ClusterUUID})
		}
		if i.GPUInfo.CliqueID != nil {
			table.Append([]string{"GPU Fabric Clique ID", fmt.Sprintf("%d", *i.GPUInfo.CliqueID)})
		}
		for _, clique := range i.GPUInfo.Cliques {
			table.Append([]string{"GPU Fabric " + clique.TypeName(), fmt.Sprintf("%d", clique.ID)})
		}
		if i.GPUInfo.ChassisSerial != "" {
			table.Append([]string{"Chassis Serial", i.GPUInfo.ChassisSerial})
		}
	}

	if i.NICInfo != nil {
		for idx, nic := range i.NICInfo.PrivateIPInterfaces {
			table.Append([]string{fmt.Sprintf("Private IP Interface %d", idx+1), fmt.Sprintf("%s (%s, %s)", nic.Interface, nic.MAC, nic.IP)})
		}
	}

	if i.DiskInfo != nil {
		table.Append([]string{"Container Root Disk", i.DiskInfo.ContainerRootDisk})
	}

	table.Render()
	_, _ = fmt.Fprintf(wr, "\n")

	if i.DiskInfo != nil {
		i.DiskInfo.RenderTable(wr)
		_, _ = fmt.Fprintf(wr, "\n")
	}

	if i.GPUInfo != nil {
		i.GPUInfo.RenderTable(wr)
		_, _ = fmt.Fprintf(wr, "\n")
	}

	if len(i.Firmware) > 0 {
		renderFirmwareTable(wr, i.Firmware)
		_, _ = fmt.Fprintf(wr, "\n")
	}
}

func renderFirmwareTable(wr io.Writer, rows []MachineFirmware) {
	table := tablewriter.NewWriter(wr)
	table.SetAlignment(tablewriter.ALIGN_CENTER)
	table.SetHeader([]string{"Component", "Version", "Instances", "Instance names", "Last updated (UTC)"})
	for _, fw := range rows {
		lastUpdated := ""
		if !fw.LastUpdated.IsZero() {
			lastUpdated = fw.LastUpdated.UTC().Format(time.RFC3339)
		}
		table.Append([]string{
			fw.Component,
			fw.Version,
			strconv.Itoa(int(fw.Instances)),
			strings.Join(fw.InstanceNames, ", "),
			lastUpdated,
		})
	}
	table.Render()
}

type MachineCPUInfo struct {
	Type         string `json:"type,omitempty"`
	Manufacturer string `json:"manufacturer,omitempty"`
	Architecture string `json:"architecture,omitempty"`
	LogicalCores int64  `json:"logicalCores,omitempty"`

	// CPUsPerCore is the uniform number of online hardware threads per core.
	// Omitted when topology is unavailable or online thread counts are nonuniform.
	CPUsPerCore int64 `json:"cpusPerCore,omitempty"`
	// NumCores is the total physical cores represented by online CPUs across all sockets.
	// Omitted when topology is unavailable.
	NumCores int64 `json:"numCores,omitempty"`
	// NumSockets is the number of physical sockets represented by online CPUs.
	// Omitted when topology or CPU package IDs are unavailable.
	NumSockets int64 `json:"numSockets,omitempty"`
}

type MachineMemoryInfo struct {
	TotalBytes uint64 `json:"totalBytes"`
}

type MachineGPUInfo struct {
	// Product is the driver name with whitespace normalized to hyphens.
	// Development Blackwell and Rubin drivers may report "NVIDIA-Graphics-Device".
	Product string `json:"product,omitempty"`

	// Manufacturer is "NVIDIA" for NVIDIA GPUs (same as Brand).
	Manufacturer string `json:"manufacturer,omitempty"`

	// Architecture is "blackwell" for NVIDIA GB200.
	Architecture string `json:"architecture,omitempty"`

	Memory string `json:"memory,omitempty"`

	// ClusterUUID is the GPU fabric cluster UUID ("Cluster UUID" in nvidia-smi -q).
	// All nodes in one NVLink fabric, for example one NVIDIA GB200 NVL72 rack,
	// report the same value. NVIDIA uses it to group nodes by fabric domain.
	// Collected with the NVML fabric state API. Empty when the node is not in
	// an NVLink fabric.
	ClusterUUID string `json:"clusterUUID,omitempty"`
	// CliqueID retains the deprecated single-clique wire field for compatibility.
	// With fabric-info V4 it is the first Unicast Pointer clique, never a logical
	// endpoint clique. Nil means unavailable; a pointer preserves a valid zero.
	CliqueID *uint32 `json:"cliqueID,omitempty"`
	// Cliques contains the typed V4 assignments shared by every GPU on the node.
	// Older APIs cannot supply this list; do not infer other types from CliqueID.
	Cliques []GPUFabricClique `json:"cliques,omitempty"`
	// ChassisSerial is the serial number of the chassis that contains the GPUs
	// as reported by NVML platform info. Support and operations teams use it to
	// find the physical hardware for repair or replacement.
	// Empty when the platform does not report a chassis serial number.
	ChassisSerial string `json:"chassisSerial,omitempty"`

	// GPUs is the GPU info of the machine.
	GPUs []MachineGPUInstance `json:"gpus,omitempty"`
}

// GPUFabricClique preserves NVML's (type, id) pair, including future types and
// multiple assignments of one type. IDs from different types are not interchangeable.
type GPUFabricClique struct {
	Type uint8  `json:"type"`
	ID   uint32 `json:"id"`
}

// TypeName returns the nvidia-smi label for a fabric clique type.
func (c GPUFabricClique) TypeName() string {
	switch c.Type {
	case 0:
		return "Unicast Pointer"
	case 1:
		return "Multicast Pointer"
	case 2:
		return "Unicast LE"
	case 3:
		return "Multicast LE"
	default:
		return fmt.Sprintf("Unknown Type %d", c.Type)
	}
}

type MachineGPUInstance struct {
	Errors   map[string]string `json:"errors,omitempty"`
	Platform *GPUPlatformInfo  `json:"platform,omitempty"`

	// UUID is the GPU UUID from the nvml API.
	// e.g., "GPU-46a3bbe2-3e87-3dde-b464-a03eba0c21d7"
	UUID string `json:"uuid,omitempty"`

	// BusID is the GPU bus ID from the nvml API.
	//  e.g., "0000:0f:00.0"
	BusID string `json:"busID,omitempty"`

	SN      string `json:"sn,omitempty"`
	MinorID string `json:"minorID,omitempty"`
	BoardID uint32 `json:"boardID,omitempty"`
}

func (gi *MachineGPUInfo) RenderTable(wr io.Writer) {
	if len(gi.GPUs) > 0 {
		table := tablewriter.NewWriter(wr)
		table.SetAlignment(tablewriter.ALIGN_CENTER)
		table.SetHeader([]string{"GPU UUID", "GPU Bus ID", "SN", "Minor ID", "Board ID"})

		for _, gpu := range gi.GPUs {
			table.Append([]string{
				gpu.UUID,
				gpu.BusID,
				gpu.SN,
				gpu.MinorID,
				strconv.Itoa(int(gpu.BoardID)),
			})
		}

		table.Render()
	}
}

type MachineDiskInfo struct {
	BlockDevices []MachineDiskDevice `json:"blockDevices,omitempty"`
	// ContainerRootDisk is the disk device name that mounts the container root (such as "/var/lib/kubelet" mount point).
	ContainerRootDisk string `json:"containerRootDisk,omitempty"`
}

type MachineDiskDevice struct {
	Name       string   `json:"name,omitempty"`
	Type       string   `json:"type,omitempty"`
	Size       int64    `json:"size,omitempty"`
	Used       int64    `json:"used,omitempty"`
	Rota       bool     `json:"rota,omitempty"`
	Serial     string   `json:"serial,omitempty"`
	WWN        string   `json:"wwn,omitempty"`
	Vendor     string   `json:"vendor,omitempty"`
	Model      string   `json:"model,omitempty"`
	Rev        string   `json:"rev,omitempty"`
	MountPoint string   `json:"mountPoint,omitempty"`
	FSType     string   `json:"fsType,omitempty"`
	PartUUID   string   `json:"partUUID,omitempty"`
	Parents    []string `json:"parents,omitempty"`
	Children   []string `json:"children,omitempty"`
}

func (di *MachineDiskInfo) RenderTable(wr io.Writer) {
	if len(di.BlockDevices) > 0 {
		table := tablewriter.NewWriter(wr)
		table.SetAlignment(tablewriter.ALIGN_CENTER)
		table.SetHeader([]string{"Name", "Type", "FSType", "Used", "Size", "Mount Point", "Parents", "Children"})

		for _, blk := range di.BlockDevices {
			table.Append([]string{
				blk.Name,
				blk.Type,
				blk.FSType,
				humanize.IBytes(uint64(blk.Used)),
				humanize.IBytes(uint64(blk.Size)),
				blk.MountPoint,
				strings.Join(blk.Parents, "\n"),
				strings.Join(blk.Children, "\n"),
			})
		}

		table.Render()
	}
}

// MachineNetwork is the network info of the machine.
type MachineNetwork struct {
	// PublicIP is the public IP address of the machine.
	PublicIP string `json:"publicIP,omitempty"`
	// PrivateIP is the local IPv4 used by the host networking stack.
	// This is usually an RFC1918 private address, but some providers
	// may report a routable host-local IPv4 via metadata, and hosts
	// without metadata fall back to the default-route interface IPv4
	// (the address kubelet uses as the node InternalIP).
	// May be overridden by the user with the private IP address.
	PrivateIP string `json:"privateIP,omitempty"`
}

// MachineNICInfo consists of the network info of the machine.
type MachineNICInfo struct {
	// PrivateIPInterfaces is the private network interface info of the machine.
	PrivateIPInterfaces []MachineNetworkInterface `json:"privateIPInterfaces,omitempty"`
}

// MachineNetworkInterface is the network interface info of the machine.
type MachineNetworkInterface struct {
	// Interface is the network interface name of the machine.
	Interface string `json:"interface,omitempty"`

	// MAC is the MAC address of the machine.
	MAC string `json:"mac,omitempty"`

	// IP is the string representation of the netip.Addr of the machine.
	IP string `json:"ip,omitempty"`

	// Addr is the netip.Addr of the machine.
	Addr netip.Addr `json:"-"`
}

// MachineLocation is the location info of the machine.
type MachineLocation struct {
	// Region is a provider-specific region identifier.
	// This may be an AWS-style region code (e.g., "us-east-1")
	// or a provider metadata region ID.
	Region string `json:"region,omitempty"`
	Zone   string `json:"zone,omitempty"`
}
