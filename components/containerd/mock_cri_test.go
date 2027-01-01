// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containerd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	pkgfile "github.com/leptonai/gpud/pkg/file"
)

type fakeRuntimeServer struct {
	runtimeapi.UnimplementedRuntimeServiceServer
	version            string
	versionErr         error
	statusResp         *runtimeapi.StatusResponse
	statusErr          error
	listPodSandboxResp *runtimeapi.ListPodSandboxResponse
	listPodSandboxErr  error
	listContainersResp *runtimeapi.ListContainersResponse
	listContainersErr  error
}

func (f *fakeRuntimeServer) Version(_ context.Context, _ *runtimeapi.VersionRequest) (*runtimeapi.VersionResponse, error) {
	if f.versionErr != nil {
		return nil, f.versionErr
	}
	return &runtimeapi.VersionResponse{RuntimeVersion: f.version}, nil
}

func (f *fakeRuntimeServer) Status(_ context.Context, _ *runtimeapi.StatusRequest) (*runtimeapi.StatusResponse, error) {
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	if f.statusResp != nil {
		return f.statusResp, nil
	}
	return &runtimeapi.StatusResponse{}, nil
}

func (f *fakeRuntimeServer) ListPodSandbox(_ context.Context, _ *runtimeapi.ListPodSandboxRequest) (*runtimeapi.ListPodSandboxResponse, error) {
	if f.listPodSandboxErr != nil {
		return nil, f.listPodSandboxErr
	}
	return f.listPodSandboxResp, nil
}

func (f *fakeRuntimeServer) ListContainers(_ context.Context, _ *runtimeapi.ListContainersRequest) (*runtimeapi.ListContainersResponse, error) {
	if f.listContainersErr != nil {
		return nil, f.listContainersErr
	}
	return f.listContainersResp, nil
}

func startFakeRuntimeServer(t *testing.T, srv runtimeapi.RuntimeServiceServer) (string, func()) {
	t.Helper()

	dir, err := os.MkdirTemp("/tmp", "ctrd-")
	require.NoError(t, err)
	socketPath := filepath.Join(dir, "s.sock")
	lis, err := net.Listen("unix", socketPath)
	require.NoError(t, err)

	grpcServer := grpc.NewServer()
	runtimeapi.RegisterRuntimeServiceServer(grpcServer, srv)
	go func() {
		_ = grpcServer.Serve(lis)
	}()

	cleanup := func() {
		grpcServer.Stop()
		_ = lis.Close()
		_ = os.RemoveAll(dir)
	}
	return "unix://" + socketPath, cleanup
}

func TestGetVersionAndListAllSandboxes(t *testing.T) {
	srv := &fakeRuntimeServer{
		version: "1.7.25",
		listPodSandboxResp: &runtimeapi.ListPodSandboxResponse{
			Items: []*runtimeapi.PodSandbox{
				{
					Id:        "pod-1",
					CreatedAt: time.Now().UnixNano(),
					State:     runtimeapi.PodSandboxState_SANDBOX_READY,
					Metadata: &runtimeapi.PodSandboxMetadata{
						Name:      "pod",
						Namespace: "default",
					},
				},
			},
		},
		listContainersResp: &runtimeapi.ListContainersResponse{
			Containers: []*runtimeapi.Container{
				{
					Id:           "container-1",
					PodSandboxId: "pod-1",
					CreatedAt:    time.Now().UnixNano(),
					State:        runtimeapi.ContainerState_CONTAINER_RUNNING,
					Metadata: &runtimeapi.ContainerMetadata{
						Name: "container",
					},
					Image: &runtimeapi.ImageSpec{Image: "busybox"},
				},
			},
		},
	}

	endpoint, cleanup := startFakeRuntimeServer(t, srv)
	t.Cleanup(cleanup)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	version, err := GetVersion(ctx, endpoint)
	require.NoError(t, err)
	assert.Equal(t, "1.7.25", version)

	pods, err := ListAllSandboxes(ctx, endpoint)
	require.NoError(t, err)
	require.Len(t, pods, 1)
	assert.Equal(t, "pod", pods[0].Name)
	require.Len(t, pods[0].Containers, 1)
	assert.Equal(t, "container", pods[0].Containers[0].Name)
}

func TestCheckContainerdRunning_WithMockey(t *testing.T) {
	srv := &fakeRuntimeServer{
		version: "1.7.25",
	}
	endpoint, cleanup := startFakeRuntimeServer(t, srv)
	t.Cleanup(cleanup)

	addr, err := parseUnixEndpoint(endpoint)
	require.NoError(t, err)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(dialUnix))
	require.NoError(t, err)

	mockey.PatchConvey("CheckContainerdRunning uses mocked connect", t, func() {
		mockey.Mock(connect).To(func(_ context.Context, _ string) (*grpc.ClientConn, error) {
			return conn, nil
		}).Build()

		assert.True(t, CheckContainerdRunning(context.Background()))
	})
}

func TestCheckContainerdRunning_ConnectErrorWithMockey(t *testing.T) {
	mockey.PatchConvey("CheckContainerdRunning returns false on connect error", t, func() {
		mockey.Mock(connect).To(func(_ context.Context, _ string) (*grpc.ClientConn, error) {
			return nil, errors.New("connect failed")
		}).Build()
		assert.False(t, CheckContainerdRunning(context.Background()))
	})
}

func TestCheckCRIORunning_WithMockey(t *testing.T) {
	srv := &fakeRuntimeServer{
		version: "1.30.3",
	}
	endpoint, cleanup := startFakeRuntimeServer(t, srv)
	t.Cleanup(cleanup)

	addr, err := parseUnixEndpoint(endpoint)
	require.NoError(t, err)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(dialUnix))
	require.NoError(t, err)

	mockey.PatchConvey("CheckCRIORunning returns true when the CRI-O endpoint answers", t, func() {
		mockey.Mock(connect).To(func(_ context.Context, _ string) (*grpc.ClientConn, error) {
			return conn, nil
		}).Build()

		assert.True(t, CheckCRIORunning(context.Background()))
	})
}

func TestCheckCRIORunning_ConnectErrorWithMockey(t *testing.T) {
	mockey.PatchConvey("CheckCRIORunning returns false on connect error", t, func() {
		// the missing-socket path is the common one: on a node without CRI-O,
		// connect fails its os.Stat pre-check and CheckCRIORunning must say
		// "not running" so the containerd failure logic stays in charge
		mockey.Mock(connect).To(func(_ context.Context, _ string) (*grpc.ClientConn, error) {
			return nil, errors.New("socket file does not exist: /run/crio/crio.sock")
		}).Build()
		assert.False(t, CheckCRIORunning(context.Background()))
	})
}

func TestCheckSocketExists_WithMockey(t *testing.T) {
	mockey.PatchConvey("CheckSocketExists respects Stat results", t, func() {
		tempFile, err := os.CreateTemp("", "containerd-sock")
		require.NoError(t, err)
		info, err := tempFile.Stat()
		require.NoError(t, err)
		require.NoError(t, tempFile.Close())

		mockey.Mock(os.Stat).To(func(_ string) (os.FileInfo, error) {
			return info, nil
		}).Build()

		assert.True(t, CheckSocketExists())
	})

	mockey.PatchConvey("CheckSocketExists returns false for missing socket", t, func() {
		mockey.Mock(os.Stat).To(func(_ string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		}).Build()

		assert.False(t, CheckSocketExists())
	})

	mockey.PatchConvey("CheckSocketExists returns false for stat error", t, func() {
		mockey.Mock(os.Stat).To(func(_ string) (os.FileInfo, error) {
			return nil, fmt.Errorf("stat failed")
		}).Build()

		assert.False(t, CheckSocketExists())
	})
}

func TestGetVersionFromCli_WithMockey(t *testing.T) {
	mockey.PatchConvey("GetVersionFromCli parses version", t, func() {
		mockey.Mock(pkgfile.LocateExecutable).To(func(_ string) (string, error) {
			return "/usr/bin/containerd", nil
		}).Build()
		mockey.Mock((*exec.Cmd).Output).To(func(_ *exec.Cmd) ([]byte, error) {
			return []byte("containerd containerd.io 1.7.25 bcc810d6b9066471b0b6fa75f557a15a1cbf31bb"), nil
		}).Build()

		version, err := GetVersionFromCli(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "1.7.25", version)
	})
}

func TestGetVersionFromCliErrors(t *testing.T) {
	mockey.PatchConvey("lookup failure", t, func() {
		lookupErr := errors.New("containerd lookup failed")
		mockey.Mock(locateContainerd).To(func(_ string) (string, error) {
			return "", lookupErr
		}).Build()

		version, err := GetVersionFromCli(context.Background())
		assert.Empty(t, version)
		assert.ErrorIs(t, err, lookupErr)
	})

	mockey.PatchConvey("command failure", t, func() {
		commandErr := errors.New("containerd command failed")
		mockey.Mock(locateContainerd).To(func(_ string) (string, error) {
			return "/usr/bin/containerd", nil
		}).Build()
		mockey.Mock((*exec.Cmd).Output).To(func(cmd *exec.Cmd) ([]byte, error) {
			assert.Equal(t, "/usr/bin/containerd", cmd.Path)
			assert.Equal(t, []string{"/usr/bin/containerd", "--version"}, cmd.Args)
			return nil, commandErr
		}).Build()

		version, err := GetVersionFromCli(context.Background())
		assert.Empty(t, version)
		assert.ErrorIs(t, err, commandErr)
	})
}

func TestComponentMethods(t *testing.T) {
	comp := &component{}
	assert.True(t, comp.IsSupported())

	cr := &checkResult{}
	assert.Equal(t, Name, cr.ComponentName())
}

func TestConnectAndCreateClientWithFakeRuntimeServer(t *testing.T) {
	srv := &fakeRuntimeServer{
		version: "1.7.25",
	}
	endpoint, cleanup := startFakeRuntimeServer(t, srv)
	t.Cleanup(cleanup)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := connect(ctx, endpoint)
	require.NoError(t, err)
	require.NotNil(t, conn)
	t.Cleanup(func() {
		_ = conn.Close()
	})

	runtimeClient, imageClient, err := createClient(ctx, conn)
	require.NoError(t, err)
	require.NotNil(t, runtimeClient)
	require.NotNil(t, imageClient)
}

func TestDiagnoseDialErrorReachableSocket(t *testing.T) {
	endpoint, cleanup := startFakeRuntimeServer(t, &fakeRuntimeServer{})
	defer cleanup()

	socketPath, err := parseUnixEndpoint(endpoint)
	require.NoError(t, err)

	dialErr := fmt.Errorf("dial timed out: %w", context.DeadlineExceeded)
	assert.Same(t, dialErr, diagnoseDialError(socketPath, dialErr))
}

func TestConnectSurfacesPermissionDeniedErrorWithMockey(t *testing.T) {
	mockey.PatchConvey("connect returns permission denied when unix socket access is blocked", t, func() {
		tmpDir := t.TempDir()
		socketPath := filepath.Join(tmpDir, "containerd.sock")
		f, err := os.Create(socketPath)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		endpoint := "unix://" + socketPath

		var grpcDialCalls int
		mockey.Mock(dialGRPCContext).To(func(_ context.Context, _ string, _ ...grpc.DialOption) (*grpc.ClientConn, error) {
			grpcDialCalls++
			return nil, context.DeadlineExceeded
		}).Build()

		var probeCalls int
		mockey.Mock(probeUnixSocket).To(func(_ string) error {
			probeCalls++
			return &net.OpError{Op: "dial", Net: "unix", Err: os.ErrPermission}
		}).Build()

		_, err = connect(context.Background(), endpoint)
		require.Error(t, err)
		assert.ErrorContains(t, err, "permission denied")
		assert.Equal(t, 1, grpcDialCalls)
		assert.Equal(t, 1, probeCalls)
	})
}

func TestCreateClientVersionAndStatusErrors(t *testing.T) {
	testCases := []struct {
		name    string
		server  *fakeRuntimeServer
		wantErr string
	}{
		{
			name: "version error",
			server: &fakeRuntimeServer{
				versionErr: errors.New("version failed"),
			},
			wantErr: "version failed",
		},
		{
			name: "status error",
			server: &fakeRuntimeServer{
				version:   "1.7.25",
				statusErr: errors.New("status failed"),
			},
			wantErr: "status failed",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint, cleanup := startFakeRuntimeServer(t, tc.server)
			t.Cleanup(cleanup)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			conn, err := connect(ctx, endpoint)
			require.NoError(t, err)
			t.Cleanup(func() {
				_ = conn.Close()
			})

			_, _, err = createClient(ctx, conn)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestVersionErrorPropagatesToCallers(t *testing.T) {
	srv := &fakeRuntimeServer{versionErr: status.Error(codes.Unavailable, "version unavailable")}
	endpoint, cleanup := startFakeRuntimeServer(t, srv)
	t.Cleanup(cleanup)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	version, err := GetVersion(ctx, endpoint)
	require.Error(t, err)
	assert.Empty(t, version)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.ErrorContains(t, err, "version unavailable")

	pods, err := ListAllSandboxes(ctx, endpoint)
	require.Error(t, err)
	assert.Nil(t, pods)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.ErrorContains(t, err, "version unavailable")
}

func TestGetVersion_UnimplementedFallbackWithMockey(t *testing.T) {
	srv := &fakeRuntimeServer{
		versionErr: status.Error(codes.Unimplemented, "unimplemented"),
	}
	endpoint, cleanup := startFakeRuntimeServer(t, srv)
	t.Cleanup(cleanup)

	mockey.PatchConvey("GetVersion falls back to cli on unimplemented", t, func() {
		mockey.Mock(GetVersionFromCli).To(func(_ context.Context) (string, error) {
			return "1.7.99", nil
		}).Build()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		version, err := GetVersion(ctx, endpoint)
		require.NoError(t, err)
		assert.Equal(t, "1.7.99", version)
	})
}

func TestListAllSandboxes_ServerErrors(t *testing.T) {
	testCases := []struct {
		name   string
		server *fakeRuntimeServer
	}{
		{
			name: "list pod sandbox error",
			server: &fakeRuntimeServer{
				version:           "1.7.25",
				listPodSandboxErr: errors.New("list pods failed"),
			},
		},
		{
			name: "list containers error",
			server: &fakeRuntimeServer{
				version: "1.7.25",
				listPodSandboxResp: &runtimeapi.ListPodSandboxResponse{
					Items: []*runtimeapi.PodSandbox{},
				},
				listContainersErr: errors.New("list containers failed"),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint, cleanup := startFakeRuntimeServer(t, tc.server)
			t.Cleanup(cleanup)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			_, err := ListAllSandboxes(ctx, endpoint)
			require.Error(t, err)
		})
	}
}
