// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containerd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	configcommon "github.com/leptonai/gpud/pkg/config/common"
	"github.com/leptonai/gpud/pkg/log"
)

const (
	defaultSocketFile = "/run/containerd/containerd.sock"
	// DefaultContainerRuntimeEndpoint is the default CRI socket for containerd.
	DefaultContainerRuntimeEndpoint = configcommon.DefaultContainerdEndpoint

	// DefaultCRIOEndpoint is the default CRI socket for CRI-O, which is also
	// the endpoint kubelet uses for CRI-O runtimes. Uses /run (not /var/run) to
	// match the containerd convention above and the DaemonSet's hostPath mount;
	// on the host /var/run is a symlink to /run.
	DefaultCRIOEndpoint = "unix:///run/crio/crio.sock"
)

// NOTE
// DO NOT USE https://github.com/kubernetes/kubernetes/blob/v1.32.0-alpha.0/staging/src/k8s.io/cri-client/pkg/remote_runtime.go yet
// it fails with
// "code = Unavailable desc = name resolver error: produced zero addresses"

const (
	// maxMsgSize use 16MB as the default message size limit.
	// grpc library default is 4MB
	maxMsgSize = 1024 * 1024 * 16

	// connection parameters
	maxBackoffDelay      = 3 * time.Second
	baseBackoffDelay     = 100 * time.Millisecond
	minConnectionTimeout = 10 * time.Second
)

// ref. https://github.com/kubernetes/kubernetes/blob/v1.29.2/pkg/kubelet/cri/remote/remote_runtime.go
func defaultDialOptions() []grpc.DialOption {
	cps := grpc.ConnectParams{Backoff: backoff.DefaultConfig}
	cps.MinConnectTimeout = minConnectionTimeout
	cps.Backoff.BaseDelay = baseBackoffDelay
	cps.Backoff.MaxDelay = maxBackoffDelay
	return []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMsgSize)),
		grpc.WithConnectParams(cps),
		grpc.WithContextDialer(dialUnix),
		grpc.WithBlock(), //nolint:staticcheck
	}
}

func dialUnix(ctx context.Context, addr string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", addr)
}

func probeUnixSocket(addr string) error {
	probeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	conn, err := dialUnix(probeCtx, addr)
	if err != nil {
		return err
	}

	return conn.Close()
}

func diagnoseDialError(addr string, dialErr error) error {
	// grpc.DialContext with WithBlock can report only the outer context timeout for
	// unix socket failures. On the host we debugged, /run/containerd/containerd.sock
	// was root:root 0660, so a non-root gpud process hit EACCES even though the
	// initial gRPC error surfaced as context deadline exceeded.
	if dialErr == nil || !errors.Is(dialErr, context.DeadlineExceeded) {
		return dialErr
	}

	probeErr := probeUnixSocket(addr)
	if probeErr == nil {
		return dialErr
	}

	return probeErr
}

func dialGRPCContext(ctx context.Context, addr string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	return grpc.DialContext(ctx, addr, opts...) //nolint:staticcheck
}

func isPermanentDialError(err error) bool {
	return errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EPERM)
}

func parseUnixEndpoint(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	if u.Scheme != "unix" {
		return "", fmt.Errorf("invalid scheme: %s (only supports 'unix' protocol)", u.Scheme)
	}
	return u.Path, nil
}

// connect creates a gRPC connection to the CRI service endpoint.
func connect(ctx context.Context, endpoint string) (*grpc.ClientConn, error) {
	if endpoint == "" {
		return nil, fmt.Errorf("endpoint cannot be empty")
	}

	addr, err := parseUnixEndpoint(endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to parse endpoint: %w", err)
	}

	// Validate the socket file exists before attempting connection
	if _, err := os.Stat(addr); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("socket file does not exist: %s", addr)
		}
		return nil, fmt.Errorf("failed to stat socket file: %w", err)
	}

	// Attempt to establish connection with retries
	var conn *grpc.ClientConn
	var dialErr error
	for i := range 3 {
		// "WithBlock" ctx cancel is no-op
		conn, dialErr = dialGRPCContext(ctx, addr, defaultDialOptions()...)
		if conn != nil && dialErr == nil {
			if conn.GetState() == connectivity.Ready {
				break
			}

			log.Logger.Warnw("connection is not ready, closing", "endpoint", endpoint, "connState", conn.GetState())
			_ = conn.Close()
			conn = nil
		} else {
			dialErr = diagnoseDialError(addr, dialErr)
			// Permission errors are not transient. Return immediately so callers see
			// the real socket access problem instead of a misleading retry timeout.
			if isPermanentDialError(dialErr) {
				log.Logger.Warnw("failed to dial endpoint",
					"endpoint", endpoint,
					"error", dialErr,
				)
				return nil, fmt.Errorf("failed to establish connection: %w", dialErr)
			}

			log.Logger.Warnw("failed to dial endpoint, retrying",
				"endpoint", endpoint,
				"attempt", i+1,
				"error", dialErr,
			)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}

	if dialErr != nil {
		return nil, fmt.Errorf("failed to establish connection after retries: %w", dialErr)
	}
	if conn == nil {
		return nil, fmt.Errorf("connection is nil")
	}

	log.Logger.Debugw("successfully established connection", "endpoint", endpoint)
	return conn, nil
}

// createClient creates runtime and image service clients from a gRPC connection.
//
// Cannot use "k8s.io/kubernetes/pkg/kubelet/cri/remote.NewRemoteRuntimeService" directly
// as it causes a bunch of go module errors, importing the whole kubernetes repo.
// ref. https://github.com/kubernetes-sigs/cri-tools/blob/master/cmd/main.go
// ref. https://github.com/kubernetes/kubernetes/blob/v1.29.2/pkg/kubelet/cri/remote/remote_runtime.go
// ref. https://github.com/kubernetes/kubernetes/blob/v1.32.0-alpha.0/staging/src/k8s.io/cri-client/pkg/remote_runtime.go
func createClient(ctx context.Context, conn *grpc.ClientConn) (runtimeapi.RuntimeServiceClient, runtimeapi.ImageServiceClient, error) {
	// ref. https://github.com/kubernetes/kubernetes/blob/v1.32.0-alpha.0/staging/src/k8s.io/cri-client/pkg/remote_runtime.go
	runtimeClient := runtimeapi.NewRuntimeServiceClient(conn)
	version, err := runtimeClient.Version(ctx, &runtimeapi.VersionRequest{})
	if err != nil {
		return nil, nil, err
	}
	log.Logger.Debugw("successfully checked version", "version", version.String())

	status, err := runtimeClient.Status(ctx, &runtimeapi.StatusRequest{})
	if err != nil {
		return nil, nil, err
	}
	log.Logger.Debugw("successfully checked status", "status", status.String())

	imageClient := runtimeapi.NewImageServiceClient(conn)
	return runtimeClient, imageClient, nil
}

// CheckSocketExists reports whether the default containerd socket exists.
func CheckSocketExists() bool {
	return checkSocketExists(defaultSocketFile)
}

func checkSocketExists(socketFile string) bool {
	// if containerd is disabled or aborted (due to invalid config), the socket file will not exist
	// vice versa, if the socket file exists, containerd is running
	if _, err := os.Stat(socketFile); err != nil {
		if os.IsNotExist(err) {
			log.Logger.Debugw("containerd socket file does not exist", "file", socketFile)
		} else {
			log.Logger.Warnw("error checking containerd socket file", "file", socketFile, "error", err)
		}
		return false
	}

	log.Logger.Debugw("containerd socket file exists", "file", socketFile)
	return true
}

// CheckCRIORunning reports whether CRI-O answers a real CRI connection on its
// default endpoint.
//
// The containerd component uses this to tell "containerd socket missing
// because CRI-O runs the node" (expected, healthy) apart from "containerd
// socket missing on a containerd node" (a real failure). It dials instead of
// doing a bare os.Stat so that a stale socket left behind by a crashed CRI-O
// cannot make a containerd node look like a CRI-O node and mask a genuine
// containerd outage.
func CheckCRIORunning(ctx context.Context) bool {
	cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
	defer ccancel()

	conn, err := connect(cctx, DefaultCRIOEndpoint)
	if err != nil {
		log.Logger.Debugw("cri-o default cri endpoint not open", "endpoint", DefaultCRIOEndpoint, "error", err)
		return false
	}
	_ = conn.Close()

	log.Logger.Debugw("cri-o default cri endpoint open, cri-o running", "endpoint", DefaultCRIOEndpoint)
	return true
}

// CheckContainerdRunning reports whether containerd is reachable via its default CRI endpoint.
func CheckContainerdRunning(ctx context.Context) bool {
	return CheckContainerdRunningAt(ctx, DefaultContainerRuntimeEndpoint)
}

// CheckContainerdRunningAt probes only the selected endpoint; no runtime fallback.
func CheckContainerdRunningAt(ctx context.Context, endpoint string) bool {
	cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
	defer ccancel()

	containerdRunning := false
	if conn, err := connect(cctx, endpoint); err == nil {
		log.Logger.Debugw("containerd cri endpoint open, containerd running", "endpoint", endpoint)
		containerdRunning = true
		_ = conn.Close()
	} else {
		log.Logger.Debugw("containerd cri endpoint not open", "endpoint", endpoint, "error", err)
	}

	if containerdRunning {
		log.Logger.Debugw("auto-detected containerd -- configuring containerd pod component")
		return true
	}
	return false
}

// CheckServiceActiveWithCommand runs the given command and reports whether the
// containerd service is active based on its exit code (0 = active). It overrides
// the default in-namespace systemd.IsActive check, e.g. by wrapping
// "systemctl is-active containerd" with nsenter so the check queries the host's
// service manager from inside a container. A non-zero exit means "not active"
// (not an error); only a failure to execute the command itself returns an error.
func CheckServiceActiveWithCommand(ctx context.Context, command string) (bool, error) {
	// #nosec G204 -- command is an operator-provided override (same trust model as reboot-commands).
	out, err := exec.CommandContext(ctx, "bash", "-c", command).CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			log.Logger.Debugw("containerd service-active command reported inactive",
				"command", command, "exitCode", exitErr.ExitCode(), "output", string(out))
			return false, nil
		}
		return false, fmt.Errorf("failed to run containerd service-active command %q: %w", command, err)
	}
	return true, nil
}

// GetVersion gets the version of the containerd runtime.
func GetVersion(ctx context.Context, endpoint string) (string, error) {
	conn, err := connect(ctx, endpoint)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = conn.Close()
	}()

	// ref. https://github.com/kubernetes/kubernetes/blob/v1.32.0-alpha.0/staging/src/k8s.io/cri-client/pkg/remote_runtime.go
	runtimeClient := runtimeapi.NewRuntimeServiceClient(conn)
	version, err := runtimeClient.Version(ctx, &runtimeapi.VersionRequest{})
	if err != nil {
		if !IsErrUnimplemented(err) {
			return "", err
		}
		return GetVersionFromCli(ctx)
	}

	return version.RuntimeVersion, nil
}

// GetVersionFromCli reads the containerd version from the command "containerd --version".
// e.g.,
// "containerd containerd.io 1.7.25 bcc810d6b9066471b0b6fa75f557a15a1cbf31bb"
func GetVersionFromCli(ctx context.Context) (string, error) {
	containerdPath, err := locateContainerd(hostRoot)
	if err != nil {
		return "", err
	}

	// #nosec G204 -- containerdPath is resolved by locateContainerd for the fixed "containerd" binary name.
	out, err := exec.CommandContext(ctx, containerdPath, "--version").Output()
	if err != nil {
		return "", err
	}
	return parseContainerdVersion(string(out))
}

// ListAllSandboxes lists all sandboxes from the containerd runtime.
func ListAllSandboxes(ctx context.Context, endpoint string) ([]PodSandbox, error) {
	conn, err := connect(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = conn.Close()
	}()

	client, _, err := createClient(ctx, conn)
	if err != nil {
		return nil, err
	}

	listPodSandboxResp, err := client.ListPodSandbox(ctx, &runtimeapi.ListPodSandboxRequest{
		Filter: &runtimeapi.PodSandboxFilter{},
	})
	if err != nil {
		return nil, err
	}

	listContainersResp, err := client.ListContainers(ctx, &runtimeapi.ListContainersRequest{
		Filter: &runtimeapi.ContainerFilter{},
	})
	if err != nil {
		return nil, err
	}

	return convertToPodSandboxes(listPodSandboxResp, listContainersResp), nil
}

func convertToPodSandboxes(listPodSandboxResp *runtimeapi.ListPodSandboxResponse, listContainersResp *runtimeapi.ListContainersResponse) []PodSandbox {
	if listPodSandboxResp == nil || listContainersResp == nil {
		return nil
	}

	podSandboxes := make(map[string]PodSandbox, len(listPodSandboxResp.Items))
	for _, podSandbox := range listPodSandboxResp.Items {
		if podSandbox.Metadata == nil {
			continue
		}

		podSandboxes[podSandbox.Id] = PodSandbox{
			ID:        podSandbox.Id,
			Name:      podSandbox.Metadata.Name,
			Namespace: podSandbox.Metadata.Namespace,

			RuntimeHandler: podSandbox.RuntimeHandler,
			CreatedAt:      podSandbox.CreatedAt,
			State:          podSandbox.State.String(),

			// to be filled in later
			Containers: nil,
		}
	}
	for _, container := range listContainersResp.Containers {
		if container == nil || container.Metadata == nil {
			log.Logger.Warnw("skipping malformed container entry", "container", container)
			continue
		}

		podSandboxID := container.PodSandboxId
		podSandbox, ok := podSandboxes[podSandboxID]
		if !ok {
			log.Logger.Warnw("container found but pod sandbox not found", "container", container)
			continue
		}

		c := PodSandboxContainerStatus{
			ID:        container.Id,
			Name:      container.Metadata.Name,
			CreatedAt: container.CreatedAt,
			State:     container.State.String(),
		}
		if container.Image != nil {
			c.Image = container.Image.UserSpecifiedImage
		}
		podSandbox.Containers = append(podSandbox.Containers, c)

		podSandboxes[podSandboxID] = podSandbox
	}
	log.Logger.Debugw("listed pods", "pods", len(podSandboxes))

	pods := make([]PodSandbox, 0, len(podSandboxes))
	for _, s := range podSandboxes {
		pods = append(pods, s)
	}

	sort.Slice(pods, func(i, j int) bool {
		if pods[i].Namespace == pods[j].Namespace {
			return pods[i].Name < pods[j].Name
		}
		return pods[i].Namespace < pods[j].Namespace
	})
	return pods
}

// PodSandbox represents the pod information fetched from the local container runtime.
// Simplified version of k8s.io/cri-api/pkg/apis/runtime/v1.PodSandbox.
// ref. https://pkg.go.dev/k8s.io/cri-api/pkg/apis/runtime/v1#ListPodSandboxResponse
type PodSandbox struct {
	// RuntimeHandler is the resolved CRI handler, not the Kubernetes RuntimeClass name.
	RuntimeHandler string `json:"runtime_handler,omitempty"`
	ID             string `json:"id,omitempty"`
	Namespace      string `json:"namespace,omitempty"`
	Name           string `json:"name,omitempty"`

	// Creation time of the container in nanoseconds.
	CreatedAt int64 `json:"created_at,omitempty"`

	// State of the PodSandbox.
	// e.g., "SANDBOX_READY" or "SANDBOX_NOTREADY".
	// ref. https://pkg.go.dev/k8s.io/cri-api/pkg/apis/runtime/v1#PodSandboxState
	State string `json:"state,omitempty"`

	Containers []PodSandboxContainerStatus `json:"containers,omitempty"`
}

// PodSandboxContainerStatus is the simplified CRI container status attached to a sandbox.
// ref. https://pkg.go.dev/k8s.io/cri-api/pkg/apis/runtime/v1#ContainerStatus
type PodSandboxContainerStatus struct {
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Image string `json:"image,omitempty"`

	// Creation time of the container in nanoseconds.
	CreatedAt int64 `json:"created_at,omitempty"`

	// State of the container.
	// e.g., "CONTAINER_CREATED", "CONTAINER_RUNNING", "CONTAINER_EXITED", "CONTAINER_UNKNOWN".
	// ref. https://pkg.go.dev/k8s.io/cri-api/pkg/apis/runtime/v1#ContainerState
	State string `json:"state,omitempty"`
}

// IsErrUnimplemented checks if the error is due to the unimplemented service.
// e.g.,
// rpc error: code = Unimplemented desc = unknown service runtime.v1.RuntimeService
func IsErrUnimplemented(err error) bool {
	st, ok := status.FromError(err)
	if ok {
		return st.Code() == codes.Unimplemented
	}
	return false
}

// runtimeConfig is the subset of containerd's verbose CRI status needed for
// diagnostics. The loaded settings supplement, rather than replace, the
// on-disk configuration checks.
type runtimeConfig struct {
	EnableCDI  bool `json:"enableCDI"`
	Containerd struct {
		DefaultRuntimeName string                     `json:"defaultRuntimeName"`
		Runtimes           map[string]json.RawMessage `json:"runtimes"`
	} `json:"containerd"`
}

func getRuntimeConfig(ctx context.Context, endpoint string) ([]byte, error) {
	conn, err := connect(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	resp, err := runtimeapi.NewRuntimeServiceClient(conn).Status(ctx, &runtimeapi.StatusRequest{Verbose: true})
	if err != nil {
		return nil, err
	}
	return []byte(resp.GetInfo()["config"]), nil
}

func parseRuntimeConfig(data []byte) (runtimeConfig, error) {
	var config runtimeConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return config, fmt.Errorf("decode containerd runtime configuration: %w", err)
	}
	if config.Containerd.DefaultRuntimeName == "" || len(config.Containerd.Runtimes) == 0 {
		return config, errors.New("containerd CRI status omitted runtime configuration")
	}
	return config, nil
}
