package machineinfo

import (
	"fmt"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	apiv1 "github.com/leptonai/gpud/api/v1"
	configcommon "github.com/leptonai/gpud/pkg/config/common"
	"github.com/leptonai/gpud/pkg/log"
	"github.com/leptonai/gpud/pkg/netutil"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/providers"
)

// RegionUnknown is reported as the login request region when neither the
// provider metadata (e.g., IMDS unsupported or unreachable) nor the
// DERP-latency fallback produced one. Matches the "unknown" provider
// convention in GetProvider, and gives downstream consumers (e.g., node
// region label propagation) a stable non-empty value.
const RegionUnknown = "unknown"

func CreateLoginRequest(token string, machineID string, nodeGroup string, gpuCount string, nvmlInstance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
	return CreateLoginRequestWithOverrides(token, machineID, nodeGroup, gpuCount, "", "", nvmlInstance)
}

// CreateLoginRequestWithOverrides applies explicit region and instance ID values only during enrollment.
func CreateLoginRequestWithOverrides(token, machineID, nodeGroup, gpuCount, region, instanceID string, nvmlInstance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
	return CreateLoginRequestWithContainerd(token, machineID, nodeGroup, gpuCount, region, instanceID, nvmlInstance, configcommon.ContainerdConfig{})
}

// CreateLoginRequestWithContainerd uses the configured runtime for enrollment metadata.
func CreateLoginRequestWithContainerd(token, machineID, nodeGroup, gpuCount, region, instanceID string, nvmlInstance nvidianvml.Instance, cfg configcommon.ContainerdConfig) (*apiv1.LoginRequest, error) {
	return createLoginRequest(
		token,
		machineID,
		nodeGroup,
		gpuCount,
		nvmlInstance,
		netutil.PublicIP,
		GetMachineLocation,
		func(instance nvidianvml.Instance) (*apiv1.MachineInfo, error) {
			return GetMachineInfoWithContainerd(instance, cfg)
		},
		func(ip string) *providers.Info { return getProviderForLogin(ip, region, instanceID) },
		GetSystemResourceRootVolumeTotal,
		GetSystemResourceGPUCount,
		netutil.DefaultRouteHostIPv4,
	)
}

func createLoginRequest(
	token string,
	machineID string,
	nodeGroup string,
	gpuCount string,
	nvmlInstance nvidianvml.Instance,
	getPublicIPFunc func() (string, error),
	getMachineLocationFunc func() *apiv1.MachineLocation,
	getMachineInfoFunc func(nvmlInstance nvidianvml.Instance) (*apiv1.MachineInfo, error),
	getProviderFunc func(ip string) *providers.Info,
	getSystemResourceRootVolumeTotalFunc func() (string, error),
	getSystemResourceGPUCountFunc func(nvmlInstance nvidianvml.Instance) (string, error),
	getDefaultRouteHostIPv4Func func() (netutil.InterfaceAddr, error),
) (*apiv1.LoginRequest, error) {
	donec := make(chan struct{})
	defer close(donec)

	var machineLocationCh <-chan *apiv1.MachineLocation
	startMachineLocationLookup := func() {
		// Deciding machine location can take awhile depending on network latency,
		// so keep the DERP fallback asynchronous while the rest of login is built.
		ch := make(chan *apiv1.MachineLocation, 1)
		machineLocationCh = ch
		go func() {
			select {
			case <-donec:
				return
			case ch <- getMachineLocationFunc():
			}
		}()
	}

	req := &apiv1.LoginRequest{
		Token:     token,
		MachineID: machineID,
		NodeGroup: nodeGroup,
		Network:   &apiv1.MachineNetwork{},
		Resources: map[string]string{},
	}

	egressIP, err := getPublicIPFunc()
	if err != nil {
		log.Logger.Errorw("failed to get public ip", "error", err)
	}
	log.Logger.Debugw("detected egress IP", "egressIP", egressIP)

	detectedProvider := getProviderFunc(egressIP)
	if detectedProvider.IMDSDetected {
		if strings.TrimSpace(detectedProvider.InstanceID) == "" {
			return nil, fmt.Errorf("provider %q IMDS did not return an instance ID after retries; aborting login", detectedProvider.Provider)
		}
		if detectedProvider.Provider != "nscale" {
			if region := strings.TrimSpace(detectedProvider.Region); region == "" || strings.EqualFold(region, RegionUnknown) {
				return nil, fmt.Errorf("provider %q IMDS did not return a region after retries; set one with gpud up --region", detectedProvider.Provider)
			}
		}
	}
	log.Logger.Debugw("provider detection completed",
		"provider", detectedProvider.Provider,
		"providerInstanceID", detectedProvider.InstanceID,
		"publicIP", detectedProvider.PublicIP)

	req.Provider = detectedProvider.Provider
	req.ProviderInstanceID = detectedProvider.InstanceID
	var node launchLayerNode
	if !detectedProvider.IMDSDetected {
		node = readLaunchLayerNode(os.Getenv("GPUD_NODE_METADATA_FILE"))
		if req.ProviderInstanceID == "" {
			req.ProviderInstanceID = node.instanceID
		}
	}
	req.ProviderInstanceType = detectedProvider.InstanceType
	providerLocation := getProviderLocation(detectedProvider)
	if providerLocation == nil {
		startMachineLocationLookup()
	}

	// we always prioritize the provider's public IP and private IP
	// even if the local network interface has a private IP
	req.Network.PublicIP = detectedProvider.PublicIP

	log.Logger.Debugw("login request provider fields set",
		"provider", req.Provider,
		"providerInstanceID", req.ProviderInstanceID)

	req.MachineInfo, err = getMachineInfoFunc(nvmlInstance)
	if err != nil {
		return nil, fmt.Errorf("failed to get machine info: %w", err)
	}

	var nicInfo *apiv1.MachineNICInfo
	if req.MachineInfo != nil {
		nicInfo = req.MachineInfo.NICInfo
	}
	publicIPForPrivateSelection := req.Network.PublicIP
	if publicIPForPrivateSelection == "" {
		publicIPForPrivateSelection = egressIP
	}
	req.Network.PrivateIP = selectPrivateIP(detectedProvider.PrivateIP, publicIPForPrivateSelection, nicInfo, node.internalIPs, getDefaultRouteHostIPv4Func)

	if req.Network.PrivateIP == "" {
		log.Logger.Warnw("no private ip found", "provider", req.Provider, "providerPrivateIP", detectedProvider.PrivateIP)
	}

	// represents the CPU, in cores (500m = .5 cores).
	// Must be parsed using the "resource.ParseQuantity" function in https://pkg.go.dev/k8s.io/apimachinery/pkg/api/resource.
	req.Resources[string(corev1.ResourceCPU)] = resource.NewQuantity(req.MachineInfo.CPUInfo.LogicalCores, resource.DecimalSI).String()

	// represents the Memory, in bytes (500Gi = 500GiB = 500 * 1024 * 1024 * 1024).
	// Must be parsed using the "resource.ParseQuantity" function in https://pkg.go.dev/k8s.io/apimachinery/pkg/api/resource.
	req.Resources[string(corev1.ResourceMemory)] = resource.NewQuantity(int64(req.MachineInfo.MemoryInfo.TotalBytes), resource.DecimalSI).String()

	volumeSize, err := getSystemResourceRootVolumeTotalFunc()
	if err != nil {
		return nil, fmt.Errorf("failed to get system resource root volume total: %w", err)
	}
	req.Resources[string(corev1.ResourceEphemeralStorage)] = volumeSize

	gpuCnt := gpuCount
	if gpuCnt == "" {
		gpuCnt, err = getSystemResourceGPUCountFunc(nvmlInstance)
		if err != nil {
			return nil, fmt.Errorf("failed to get system resource gpu count: %w", err)
		}
	}
	if gpuCnt != "0" {
		req.Resources["nvidia.com/gpu"] = gpuCnt
	}

	if providerLocation != nil {
		req.Location = providerLocation
	} else if machineLocationCh != nil {
		req.Location = <-machineLocationCh
	}

	// Never report an empty region: when the provider metadata lookup
	// failed or is unsupported AND the DERP-latency fallback also failed,
	// mark the region "unknown" so downstream region consumers (e.g.,
	// node region label propagation) see a stable value instead of "".
	// An explicit gpud up region is applied before this request is built.
	if req.Location == nil {
		req.Location = &apiv1.MachineLocation{}
	}
	if strings.TrimSpace(req.Location.Region) == "" {
		req.Location.Region = RegionUnknown
	}

	return req, nil
}

func getProviderLocation(providerInfo *providers.Info) *apiv1.MachineLocation {
	if providerInfo == nil {
		return nil
	}
	region := strings.TrimSpace(providerInfo.Region)
	if region == "" {
		return nil
	}
	return &apiv1.MachineLocation{Region: region}
}
