// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sessionv2

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type unimplementedSessionServer struct {
	UnimplementedSessionServiceServer
}

type failingSessionClientConn struct {
	t      *testing.T
	err    error
	desc   *grpc.StreamDesc
	method string
}

func (c *failingSessionClientConn) Invoke(context.Context, string, any, any, ...grpc.CallOption) error {
	c.t.Fatal("unexpected unary Invoke")
	return nil
}

func (c *failingSessionClientConn) NewStream(_ context.Context, desc *grpc.StreamDesc, method string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	c.desc = desc
	c.method = method
	return nil, c.err
}

func TestSessionServiceConnectStreamError(t *testing.T) {
	wantErr := errors.New("stream creation failed")
	conn := &failingSessionClientConn{t: t, err: wantErr}
	stream, err := NewSessionServiceClient(conn).Connect(context.Background())
	require.Nil(t, stream)
	require.ErrorIs(t, err, wantErr)
	require.Equal(t, SessionService_Connect_FullMethodName, conn.method)
	require.NotNil(t, conn.desc)
	require.Equal(t, "Connect", conn.desc.StreamName)
	require.True(t, conn.desc.ClientStreams)
	require.True(t, conn.desc.ServerStreams)

	var server SessionServiceServer = unimplementedSessionServer{}
	server.mustEmbedUnimplementedSessionServiceServer()
}

func TestSessionServiceUnimplementedConnect(t *testing.T) {
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	RegisterSessionServiceServer(server, unimplementedSessionServer{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := NewSessionServiceClient(conn).Connect(ctx)
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.Contains(t, err.Error(), "method Connect not implemented")
}

func TestWireContract(t *testing.T) {
	require.Equal(t, "gpud.session.v2", string(File_session_proto.Package()))
	require.Equal(t, "/gpud.session.v2.SessionService/Connect", SessionService_Connect_FullMethodName)
	require.Equal(t, "authorization", MetadataAuthorization)
	require.Equal(t, "x-gpud-machine-id", MetadataMachineID)
	require.Equal(t, "x-gpud-machine-proof", MetadataMachineProof)

	managerPacket := File_session_proto.Messages().ByName("ManagerPacket")
	require.NotNil(t, managerPacket)
	require.True(t, managerPacket.ReservedRanges().Has(protoreflect.FieldNumber(2)))
	require.True(t, managerPacket.ReservedRanges().Has(protoreflect.FieldNumber(29)))
	require.True(t, managerPacket.ReservedNames().Has(protoreflect.Name("node_credentials")))

	hello := &AgentPacket{Payload: &AgentPacket_Hello{Hello: &Hello{
		MinProtocolRevision:    1,
		MaxProtocolRevision:    1,
		AgentVersion:           "gpud",
		MaxReceiveMessageBytes: 1024,
		Capabilities:           []string{"typed-requests"},
	}}}
	require.Equal(t, "0a1d080110011a04677075642080082a0e74797065642d7265717565737473", marshalWireHex(t, hello))

	request := &ManagerPacket{
		RequestId: "r1",
		Payload:   &ManagerPacket_GetHealthStates{GetHealthStates: &GetHealthStatesRequest{}},
	}
	require.Equal(t, "220272315200", marshalWireHex(t, request))
}

func marshalWireHex(t *testing.T, message proto.Message) string {
	t.Helper()
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	require.NoError(t, err)
	return hex.EncodeToString(data)
}
