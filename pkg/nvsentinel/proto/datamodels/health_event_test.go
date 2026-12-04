package datamodels

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestHealthEventEnumContract(t *testing.T) {
	check := func(t *testing.T, value protoreflect.Enum, gotString, wantName string, wantNumber protoreflect.EnumNumber, wantDescriptor protoreflect.FullName, known bool) {
		t.Helper()
		if gotString != wantName {
			t.Errorf("String() = %q, want %q", gotString, wantName)
		}
		if got := value.Number(); got != wantNumber {
			t.Errorf("Number() = %d, want %d", got, wantNumber)
		}
		desc := value.Type().Descriptor()
		if got := desc.FullName(); got != wantDescriptor {
			t.Errorf("descriptor = %q, want %q", got, wantDescriptor)
		}
		if got := value.Descriptor().FullName(); got != wantDescriptor {
			t.Errorf("Descriptor() = %q, want %q", got, wantDescriptor)
		}
		entry := desc.Values().ByNumber(wantNumber)
		if known {
			if entry == nil || string(entry.Name()) != wantName {
				t.Errorf("descriptor value for %d = %v, want %q", wantNumber, entry, wantName)
			}
		} else if entry != nil {
			t.Errorf("descriptor unexpectedly contains unknown number %d", wantNumber)
		}
	}

	actions := []struct {
		name   string
		value  RecommendedAction
		number protoreflect.EnumNumber
		known  bool
	}{
		{"NONE", RecommendedAction_NONE, 0, true},
		{"COMPONENT_RESET", RecommendedAction_COMPONENT_RESET, 2, true},
		{"CONTACT_SUPPORT", RecommendedAction_CONTACT_SUPPORT, 5, true},
		{"RUN_FIELDDIAG", RecommendedAction_RUN_FIELDDIAG, 6, true},
		{"RESTART_VM", RecommendedAction_RESTART_VM, 15, true},
		{"RESTART_BM", RecommendedAction_RESTART_BM, 24, true},
		{"REPLACE_VM", RecommendedAction_REPLACE_VM, 25, true},
		{"RUN_DCGMEUD", RecommendedAction_RUN_DCGMEUD, 26, true},
		{"CUSTOM", RecommendedAction_CUSTOM, 27, true},
		{"UNKNOWN", RecommendedAction_UNKNOWN, 99, true},
		{"123", RecommendedAction(123), 123, false},
	}
	for _, tc := range actions {
		t.Run("RecommendedAction/"+tc.name, func(t *testing.T) {
			check(t, tc.value, tc.value.String(), tc.name, tc.number, "datamodels.RecommendedAction", tc.known)
			if got := *tc.value.Enum(); got != tc.value {
				t.Errorf("Enum() = %d, want %d", got, tc.value)
			}
		})
	}

	strategies := []struct {
		name   string
		value  ProcessingStrategy
		number protoreflect.EnumNumber
		known  bool
	}{
		{"UNSPECIFIED", ProcessingStrategy_UNSPECIFIED, 0, true},
		{"EXECUTE_REMEDIATION", ProcessingStrategy_EXECUTE_REMEDIATION, 1, true},
		{"STORE_ONLY", ProcessingStrategy_STORE_ONLY, 2, true},
		{"STORE_AND_ANALYSE", ProcessingStrategy_STORE_AND_ANALYSE, 3, true}, //nolint:misspell // Preserve the protobuf enum name.
		{"123", ProcessingStrategy(123), 123, false},
	}
	for _, tc := range strategies {
		t.Run("ProcessingStrategy/"+tc.name, func(t *testing.T) {
			check(t, tc.value, tc.value.String(), tc.name, tc.number, "datamodels.ProcessingStrategy", tc.known)
			if got := *tc.value.Enum(); got != tc.value {
				t.Errorf("Enum() = %d, want %d", got, tc.value)
			}
		})
	}
}

func TestHealthEventMessageReset(t *testing.T) {
	checkReset := func(t *testing.T, got, empty proto.Message, wantName protoreflect.FullName) {
		t.Helper()
		if !proto.Equal(got, empty) {
			t.Errorf("reset message = %v, want empty %v", got, empty)
		}
		if name := got.ProtoReflect().Descriptor().FullName(); name != wantName {
			t.Errorf("descriptor = %q, want %q", name, wantName)
		}
	}
	checkMarshal := func(t *testing.T, message proto.Message) {
		t.Helper()
		if _, err := proto.Marshal(message); err != nil {
			t.Errorf("marshal repopulated message: %v", err)
		}
	}

	t.Run("HealthEvents", func(t *testing.T) {
		message := &HealthEvents{Version: 1, Events: []*HealthEvent{{Agent: "agent", EntitiesImpacted: []*Entity{{EntityType: "GPU", EntityValue: "0"}}, Metadata: map[string]string{"key": "value"}}}}
		message.Reset()
		checkReset(t, message, &HealthEvents{}, "datamodels.HealthEvents")
		message.Version = 2
		checkMarshal(t, message)
	})
	t.Run("HealthEvent", func(t *testing.T) {
		message := &HealthEvent{Version: 1, Agent: "agent", EntitiesImpacted: []*Entity{{EntityType: "GPU", EntityValue: "0"}}, Metadata: map[string]string{"key": "value"}}
		message.Reset()
		checkReset(t, message, &HealthEvent{}, "datamodels.HealthEvent")
		message.Agent = "new agent"
		checkMarshal(t, message)
	})
	t.Run("Entity", func(t *testing.T) {
		message := &Entity{EntityType: "GPU", EntityValue: "0"}
		message.Reset()
		checkReset(t, message, &Entity{}, "datamodels.Entity")
		message.EntityValue = "1"
		checkMarshal(t, message)
	})
}

func TestHealthEventsWireDecode(t *testing.T) {
	// Field numbers and enum values come from health_event.proto, independently
	// of the generated marshaler.
	wire := []byte{
		0x08, 0x01, // HealthEvents.version = 1
		0x12, 0x12, // HealthEvents.events, 18-byte HealthEvent
		0x12, 0x01, 'a', // agent
		0x40, 0x18, // recommendedAction = RESTART_BM (24)
		0x52, 0x08, // entitiesImpacted, 8-byte Entity
		0x0a, 0x03, 'G', 'P', 'U', // entityType
		0x12, 0x01, 'g', // entityValue
		0x80, 0x01, 0x02, // processingStrategy = STORE_ONLY (2)
	}

	var batch HealthEvents
	if err := proto.Unmarshal(wire, &batch); err != nil {
		t.Fatalf("unmarshal health events: %v", err)
	}
	if got := batch.GetVersion(); got != 1 {
		t.Errorf("version = %d, want 1", got)
	}
	events := batch.GetEvents()
	if len(events) != 1 || events[0] == nil {
		t.Fatalf("events = %v, want one non-nil event", events)
	}
	event := events[0]
	if got := event.GetAgent(); got != "a" {
		t.Errorf("agent = %q, want a", got)
	}
	if got := event.GetRecommendedAction(); got != RecommendedAction_RESTART_BM {
		t.Errorf("recommended action = %v, want RESTART_BM", got)
	}
	if got := event.GetProcessingStrategy(); got != ProcessingStrategy_STORE_ONLY {
		t.Errorf("processing strategy = %v, want STORE_ONLY", got)
	}
	entities := event.GetEntitiesImpacted()
	if len(entities) != 1 || entities[0] == nil {
		t.Fatalf("entities = %v, want one non-nil entity", entities)
	}
	if got := entities[0].GetEntityType(); got != "GPU" {
		t.Errorf("entity type = %q, want GPU", got)
	}
	if got := entities[0].GetEntityValue(); got != "g" {
		t.Errorf("entity value = %q, want g", got)
	}

	var nilBatch *HealthEvents
	if nilBatch.GetVersion() != 0 || nilBatch.GetEvents() != nil {
		t.Error("nil HealthEvents getters did not return zero defaults")
	}
	var nilEvent *HealthEvent
	if nilEvent.GetAgent() != "" || nilEvent.GetRecommendedAction() != RecommendedAction_NONE ||
		nilEvent.GetEntitiesImpacted() != nil || nilEvent.GetProcessingStrategy() != ProcessingStrategy_UNSPECIFIED {
		t.Error("nil HealthEvent getters did not return zero defaults")
	}
	var nilEntity *Entity
	if nilEntity.GetEntityType() != "" || nilEntity.GetEntityValue() != "" {
		t.Error("nil Entity getters did not return zero defaults")
	}
}

type dispatchClientConn struct {
	invoke func(context.Context, string, interface{}, interface{}, ...grpc.CallOption) error
}

func (c *dispatchClientConn) Invoke(ctx context.Context, method string, args, reply interface{}, opts ...grpc.CallOption) error {
	return c.invoke(ctx, method, args, reply, opts...)
}

func (*dispatchClientConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.New("unexpected stream")
}

type dispatchServer struct {
	UnimplementedPlatformConnectorServer
	request  *HealthEvents
	response *emptypb.Empty
	calls    int
}

func (s *dispatchServer) HealthEventOccurredV1(_ context.Context, request *HealthEvents) (*emptypb.Empty, error) {
	s.calls++
	s.request = request
	return s.response, nil
}

type dispatchRegistrar struct {
	desc *grpc.ServiceDesc
	srv  interface{}
}

func (r *dispatchRegistrar) RegisterService(desc *grpc.ServiceDesc, srv interface{}) {
	r.desc, r.srv = desc, srv
}

func TestPlatformConnectorDispatch(t *testing.T) {
	ctx := context.Background()
	invokeErr := errors.New("invoke failed")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "client success"},
		{name: "client error", err: invokeErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &HealthEvents{Version: 7}
			called := false
			conn := &dispatchClientConn{invoke: func(_ context.Context, method string, args, reply interface{}, _ ...grpc.CallOption) error {
				called = true
				if method != "/datamodels.PlatformConnector/HealthEventOccurredV1" || args != request {
					t.Errorf("Invoke method = %q, args = %v; want method and original request", method, args)
				}
				if _, ok := reply.(*emptypb.Empty); !ok {
					t.Errorf("Invoke reply type = %T, want *emptypb.Empty", reply)
				}
				return tc.err
			}}
			response, err := NewPlatformConnectorClient(conn).HealthEventOccurredV1(ctx, request)
			if !called || !errors.Is(err, tc.err) {
				t.Fatalf("Invoke called = %v, error = %v; want true, %v", called, err, tc.err)
			}
			if tc.err == nil && (response == nil || !proto.Equal(response, &emptypb.Empty{})) {
				t.Errorf("response = %v, want empty response", response)
			}
			if tc.err != nil && response != nil {
				t.Errorf("response = %v, want nil on error", response)
			}
		})
	}

	t.Run("registration", func(t *testing.T) {
		srv := &dispatchServer{}
		registrar := &dispatchRegistrar{}
		RegisterPlatformConnectorServer(registrar, srv)
		if registrar.desc != &PlatformConnector_ServiceDesc || registrar.srv != srv {
			t.Errorf("registered descriptor = %v, server = %v", registrar.desc, registrar.srv)
		}
	})

	for _, intercepted := range []bool{false, true} {
		name := "direct"
		if intercepted {
			name = "intercepted"
		}
		t.Run(name, func(t *testing.T) {
			response := &emptypb.Empty{}
			srv := &dispatchServer{response: response}
			decoded := func(v interface{}) error {
				v.(*HealthEvents).Version = 7
				return nil
			}
			interceptorCalled := false
			var interceptor grpc.UnaryServerInterceptor
			if intercepted {
				interceptor = func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
					interceptorCalled = true
					if info.Server != srv || info.FullMethod != "/datamodels.PlatformConnector/HealthEventOccurredV1" {
						t.Errorf("interceptor info = %+v", info)
					}
					return handler(ctx, req)
				}
			}
			got, err := _PlatformConnector_HealthEventOccurredV1_Handler(srv, ctx, decoded, interceptor)
			if err != nil || got != response || srv.calls != 1 || srv.request == nil || srv.request.GetVersion() != 7 || interceptorCalled != intercepted {
				t.Errorf("response = %v, error = %v, calls = %d, request = %v, intercepted = %v", got, err, srv.calls, srv.request, interceptorCalled)
			}
		})
	}

	t.Run("decode error", func(t *testing.T) {
		srv := &dispatchServer{}
		decodeErr := errors.New("decode failed")
		got, err := _PlatformConnector_HealthEventOccurredV1_Handler(srv, ctx, func(interface{}) error { return decodeErr }, nil)
		if got != nil || !errors.Is(err, decodeErr) || srv.calls != 0 {
			t.Errorf("response = %v, error = %v, calls = %d; want nil, decode error, 0", got, err, srv.calls)
		}
	})

	t.Run("unimplemented", func(t *testing.T) {
		response, err := (UnimplementedPlatformConnectorServer{}).HealthEventOccurredV1(ctx, &HealthEvents{})
		if response != nil || status.Code(err) != codes.Unimplemented {
			t.Errorf("response = %v, error = %v; want nil and Unimplemented", response, err)
		}

		var srv PlatformConnectorServer = UnimplementedPlatformConnectorServer{}
		srv.mustEmbedUnimplementedPlatformConnectorServer()
		got, err := _PlatformConnector_HealthEventOccurredV1_Handler(srv, ctx, func(interface{}) error { return nil }, nil)
		handlerResponse, ok := got.(*emptypb.Empty)
		if !ok || handlerResponse != nil || status.Code(err) != codes.Unimplemented {
			t.Errorf("handler response = %v (type %T), error = %v; want nil *emptypb.Empty and Unimplemented", got, got, err)
		}
	})
}
