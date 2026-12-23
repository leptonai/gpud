package session

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/log"
	pkgmetadata "github.com/leptonai/gpud/pkg/metadata"
	"github.com/leptonai/gpud/pkg/sqlite"
)

func TestApplyOpts(t *testing.T) {
	tests := []struct {
		name    string
		opts    []OpOption
		wantErr bool
	}{
		{
			name:    "Default options",
			opts:    []OpOption{},
			wantErr: false,
		},
		{
			name: "Enable auto update",
			opts: []OpOption{
				WithEnableAutoUpdate(true),
			},
			wantErr: false,
		},
		{
			name: "Disable auto update",
			opts: []OpOption{
				WithEnableAutoUpdate(false),
			},
			wantErr: false,
		},
		{
			name: "Set auto update by exit code with auto update enabled",
			opts: []OpOption{
				WithEnableAutoUpdate(true),
				WithAutoUpdateExitCode(1),
			},
			wantErr: false,
		},
		{
			name: "Set auto update by exit code with auto update disabled",
			opts: []OpOption{
				WithEnableAutoUpdate(false),
				WithAutoUpdateExitCode(1),
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := &Op{}
			err := op.applyOpts(tt.opts)
			if (err != nil) != tt.wantErr {
				t.Errorf("applyOpts() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && err != ErrAutoUpdateDisabledButExitCodeSet {
				t.Errorf("applyOpts() expected error %v, got %v", ErrAutoUpdateDisabledButExitCodeSet, err)
			}
		})
	}
}

func TestNewSessionRejectsDisabledAutoUpdateExitCode(t *testing.T) {
	session, err := NewSession(context.Background(), "", "", "", WithEnableAutoUpdate(false), WithAutoUpdateExitCode(1))
	require.ErrorIs(t, err, ErrAutoUpdateDisabledButExitCodeSet)
	assert.Nil(t, session)
}

func TestNewSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	endpoint := "test-endpoint.com"
	machineID := "test-machine-id"
	machineProof := "test-machine-proof"
	injector := new(mockFaultInjector)

	session, err := NewSession(ctx, "", endpoint, "", WithMachineID(machineID), WithMachineProof(machineProof), WithPipeInterval(time.Second), WithEnableAutoUpdate(true), WithComponentsRegistry(components.NewRegistry(nil)), WithFaultInjector(injector))
	if err != nil {
		t.Fatalf("error creating session: %v", err)
	}
	defer session.Stop()

	if session == nil {
		t.Fatal("Expected non-nil session")
	}
	if session.epControlPlane != endpoint {
		t.Errorf("expected endpoint %s, got %s", endpoint, session.epControlPlane)
	}
	if session.machineID != machineID {
		t.Errorf("expected machineID %s, got %s", machineID, session.machineID)
	}
	if session.machineProof != machineProof {
		t.Errorf("expected machineProof %s, got %s", machineProof, session.machineProof)
	}
	assert.Same(t, injector, session.faultInjector)
}

func TestCreateSessionRequestIncludesMachineProof(t *testing.T) {
	req, err := createSessionRequestWithProof(
		context.Background(),
		"https://control.example.com",
		"machine-1",
		"read",
		"token",
		"machine-proof",
		nil,
	)
	require.NoError(t, err)
	assert.Equal(t, "machine-proof", req.Header.Get("X-GPUD-Machine-Proof"))
}

func TestSessionClientRejectsRedirects(t *testing.T) {
	received := make(chan struct{}, 1)
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		received <- struct{}{}
	}))
	defer sink.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(sink.URL, "127.0.0.1", "localhost", 1), http.StatusFound)
	}))
	defer origin.Close()

	req, err := createSessionRequestWithProof(context.Background(), origin.URL, "machine-1", "read", "token", "machine-proof", nil)
	require.NoError(t, err)
	resp, err := createHTTPClient(nil).Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	select {
	case <-received:
		t.Fatal("session client forwarded credentials to redirect target")
	default:
	}
}

func TestStop(t *testing.T) {
	for _, stop := range []string{"stop", "parent cancellation"} {
		t.Run(stop, func(t *testing.T) {
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx, stopSession := context.WithCancel(parent)
			s := &Session{ctx: ctx, cancel: stopSession, reader: make(chan Body)}
			done := make(chan struct{})
			go func() {
				s.serve()
				close(done)
			}()
			if stop == "stop" {
				s.Stop()
			} else {
				cancel()
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("request loop did not exit")
			}
			s.Stop()
		})
	}
}

func TestStartWriterAndReader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		// Check both new and deprecated headers for compatibility
		sessionType := r.Header.Get("X-GPUD-Session-Type")
		if sessionType == "" {
			sessionType = r.Header.Get("session_type")
		}
		switch sessionType {
		case "write":
			var body Body
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "Failed to decode request body", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)

		case "read":
			// Set up streaming response
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "Streaming not supported", http.StatusInternalServerError)
				return
			}

			// Send multiple responses to simulate a stream
			encoder := json.NewEncoder(w)
			for i := 0; i < 10; i++ {
				if err := encoder.Encode(Body{ReqID: "server_response_id"}); err != nil {
					return
				}
				flusher.Flush()
				time.Sleep(100 * time.Millisecond)
			}

		default:
			http.Error(w, "Invalid session type", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	// create session
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := &Session{
		ctx:               ctx,
		cancel:            cancel,
		pipeInterval:      10 * time.Millisecond, // Reduce interval for faster testing
		epLocalGPUdServer: server.URL,
		epControlPlane:    server.URL,
		token:             "testToken",
		machineID:         "test_machine",
		auditLogger:       log.NewNopAuditLogger(),
		writer:            make(chan Body, 100),
		reader:            make(chan Body, 100),
		closer:            &closeOnce{closer: make(chan any)},
	}

	// Initialize testable functions with controlled implementations to make
	// goroutine lifecycles deterministic during the test.
	s.jitterFunc = func(max time.Duration) time.Duration {
		if max == startupJitterMax {
			return 0
		}
		return max
	}
	s.timeAfterFunc = func(d time.Duration) <-chan time.Time {
		// Block reconnection attempts after the first session so we can
		// explicitly control shutdown ordering in the test.
		return make(chan time.Time)
	}
	s.timeSleepFunc = time.Sleep
	originalStartReader := s.startReader
	originalStartWriter := s.startWriter

	var exitMu sync.Mutex
	var readerExitChans []<-chan reconnectSignal
	var writerExitChans []<-chan reconnectSignal

	s.startReaderFunc = func(ctx context.Context, readerExit chan reconnectSignal, jar *cookiejar.Jar) {
		exitMu.Lock()
		readerExitChans = append(readerExitChans, readerExit)
		exitMu.Unlock()
		originalStartReader(ctx, readerExit, jar)
	}

	s.startWriterFunc = func(ctx context.Context, writerExit chan reconnectSignal, jar *cookiejar.Jar) {
		exitMu.Lock()
		writerExitChans = append(writerExitChans, writerExit)
		exitMu.Unlock()
		originalStartWriter(ctx, writerExit, jar)
	}

	s.checkServerHealthFunc = s.checkServerHealth

	// start writer reader keepAlive
	go s.keepAlive()

	// allow more time for the connection to be established
	// The keepAlive function needs time to:
	// 1. Check server health
	// 2. Start reader and writer goroutines
	// 3. Establish HTTP connections
	time.Sleep(500 * time.Millisecond)

	waitForGoroutineRegistration := func(getCount func() int, name string) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			if count := getCount(); count > 0 {
				return
			}
			select {
			case <-ticker.C:
			case <-deadline:
				t.Fatalf("timeout waiting for %s goroutine to start", name)
			}
		}
	}

	waitForGoroutineRegistration(func() int {
		exitMu.Lock()
		defer exitMu.Unlock()
		return len(readerExitChans)
	}, "reader")

	waitForGoroutineRegistration(func() int {
		exitMu.Lock()
		defer exitMu.Unlock()
		return len(writerExitChans)
	}, "writer")

	// Test cases
	testCases := []struct {
		name      string
		sendReqID string
	}{
		{"request1", "client_req_1"},
		{"request2", "client_req_2"},
		{"request3", "client_req_3"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			select {
			case s.writer <- Body{ReqID: tc.sendReqID}:
			default:
				t.Fatal("writer timeout")
			}

			select {
			case body := <-s.reader:
				if body.ReqID != "server_response_id" {
					t.Errorf("expected ReqID 'server_response_id', got '%s'", body.ReqID)
				}

			case <-time.After(3 * time.Second):
				t.Error("reader timeout")
			}
		})
	}

	// Signal active session goroutines to exit and wait for them to finish
	s.closer.Close()

	waitForExit := func(chans []<-chan reconnectSignal, name string) {
		t.Helper()
		for idx, ch := range chans {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatalf("timeout waiting for %s exit channel %d to close", name, idx)
			}
		}
	}

	exitMu.Lock()
	readerChans := append([]<-chan reconnectSignal(nil), readerExitChans...)
	writerChans := append([]<-chan reconnectSignal(nil), writerExitChans...)
	exitMu.Unlock()

	if len(readerChans) == 0 {
		t.Fatal("no reader exit channels registered")
	}
	if len(writerChans) == 0 {
		t.Fatal("no writer exit channels registered")
	}

	waitForExit(readerChans, "reader")
	waitForExit(writerChans, "writer")

	s.Stop()
	require.ErrorIs(t, s.ctx.Err(), context.Canceled)
}

func TestReaderWriterServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check both new and deprecated headers for compatibility
		sessionType := r.Header.Get("X-GPUD-Session-Type")
		if sessionType == "" {
			sessionType = r.Header.Get("session_type")
		}
		switch sessionType {
		case "write":
			w.WriteHeader(http.StatusInternalServerError)
		case "read":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.Error(w, "Invalid session type", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	// create session
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := &Session{
		ctx:            ctx,
		cancel:         cancel,
		pipeInterval:   10 * time.Millisecond, // Reduce interval for faster testing
		epControlPlane: server.URL,
		auditLogger:    log.NewNopAuditLogger(),
		machineID:      "test_machine",
		writer:         make(chan Body, 100),
		reader:         make(chan Body, 100),
		closer:         &closeOnce{closer: make(chan any)},
	}
	localCtx, localCancel := context.WithCancel(context.Background()) // create local context for each session
	defer localCancel()
	// start reader
	readerExit := make(chan reconnectSignal, 1)
	jar, _ := cookiejar.New(nil)
	go s.startReader(localCtx, readerExit, jar)

	select {
	case <-readerExit:
	case <-time.After(3 * time.Second):
		t.Error("reader timeout")
	}
	// start writer
	writerExit := make(chan reconnectSignal, 1)
	go s.startWriter(localCtx, writerExit, jar)

	select {
	case <-writerExit:
	case <-time.After(3 * time.Second):
		t.Error("writer timeout")
	}

	s.Stop()
	require.ErrorIs(t, s.ctx.Err(), context.Canceled)
}

func TestCreateHTTPClient(t *testing.T) {
	jar, _ := cookiejar.New(nil)
	client := createHTTPClient(jar)
	if client == nil {
		t.Fatal("Expected non-nil HTTP client")
	}

	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatal("Expected *http.Transport")
	}

	if transport.DisableKeepAlives != true {
		t.Error("Expected DisableKeepAlives to be true")
	}

	if transport.MaxIdleConns != 10 {
		t.Errorf("Expected MaxIdleConns to be 10, got %d", transport.MaxIdleConns)
	}
}

func TestCreateSessionRequest(t *testing.T) {
	tests := []struct {
		name        string
		ctx         context.Context
		endpoint    string
		machineID   string
		sessionType string
		body        io.Reader
		wantErr     bool
	}{
		{
			name:        "valid request with no body",
			ctx:         context.Background(),
			endpoint:    "http://test.com",
			machineID:   "test-machine",
			sessionType: "read",
			body:        nil,
			wantErr:     false,
		},
		{
			name:        "valid request with body",
			ctx:         context.Background(),
			endpoint:    "http://test.com",
			machineID:   "test-machine",
			sessionType: "write",
			body:        strings.NewReader("test-body"),
			wantErr:     false,
		},
		{
			name:        "invalid endpoint",
			ctx:         context.Background(),
			endpoint:    "://invalid-url",
			machineID:   "test-machine",
			sessionType: "read",
			body:        nil,
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := createSessionRequest(tt.ctx, tt.endpoint, tt.machineID, tt.sessionType, "", tt.body)
			if (err != nil) != tt.wantErr {
				t.Errorf("createSessionRequest() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				if req.Header.Get("machine_id") != tt.machineID {
					t.Errorf("Expected machine_id header %s, got %s", tt.machineID, req.Header.Get("machine_id"))
				}
				if req.Header.Get("session_type") != tt.sessionType {
					t.Errorf("Expected session_type header %s, got %s", tt.sessionType, req.Header.Get("session_type"))
				}
			}
		})
	}
}

func TestWriteBodyToPipe(t *testing.T) {
	tests := []struct {
		name    string
		body    Body
		wantErr bool
	}{
		{
			name: "valid body",
			body: Body{
				ReqID: "test-req",
				Data:  []byte("test-data"),
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader, writer := io.Pipe()
			s := &Session{
				auditLogger: log.NewNopAuditLogger(),
			}

			// Start a goroutine to read from the pipe
			done := make(chan struct{})
			var readErr error
			var readBody Body

			go func() {
				defer close(done)
				decoder := json.NewDecoder(reader)
				readErr = decoder.Decode(&readBody)
			}()

			err := s.writeBodyToPipe(writer, tt.body)
			require.NoError(t, writer.Close())

			<-done // Wait for reading to complete

			if (err != nil) != tt.wantErr {
				t.Errorf("writeBodyToPipe() error = %v, wantErr %v", err, tt.wantErr)
			}

			if !tt.wantErr {
				if readErr != nil {
					t.Errorf("Error reading from pipe: %v", readErr)
				}
				if readBody.ReqID != tt.body.ReqID {
					t.Errorf("Expected ReqID %s, got %s", tt.body.ReqID, readBody.ReqID)
				}
			}
		})
	}
}

func TestHandleWriterPipeClosedReader(t *testing.T) {
	reader, writer := io.Pipe()
	require.NoError(t, reader.Close())

	s := &Session{
		writer: make(chan Body, 1),
		closer: &closeOnce{closer: make(chan any)},
	}
	s.writer <- Body{ReqID: "test-req", Data: []byte("test-data")}
	closec := make(chan any)
	finish := make(chan any)
	defer close(closec)
	go s.handleWriterPipe(writer, closec, finish)

	select {
	case <-finish:
	case <-time.After(3 * time.Second):
		t.Fatal("writer handler did not finish after the pipe reader closed")
	}
	assert.Empty(t, s.writer)
	_, err := writer.Write([]byte("after handler exit"))
	assert.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestProcessReaderResponseClosedSession(t *testing.T) {
	s := &Session{
		auditLogger: log.NewNopAuditLogger(),
		reader:      make(chan Body),
		closer:      &closeOnce{closer: make(chan any)},
	}
	s.closer.Close()
	body := &reconnectTestReadCloser{Reader: strings.NewReader(`{"req_id":"closed-request"}`)}
	closec := make(chan any)
	finish := make(chan any)
	defer close(closec)

	done := make(chan struct{})
	go func() {
		s.processReaderResponse(&http.Response{Body: body}, closec, finish)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("response processing did not return after session close")
	}
	select {
	case msg := <-s.reader:
		t.Fatalf("received message after session close: %+v", msg)
	default:
	}
	select {
	case <-finish:
		assert.True(t, body.closed, "reader pipe must close the response body")
	case <-time.After(3 * time.Second):
		t.Fatal("reader pipe did not finish after session close")
	}
}

func TestTryWriteToReader(t *testing.T) {
	tests := []struct {
		name             string
		setupCloser      bool
		readerBufferSize int
		content          Body
		preloadMessages  int
		expectedResult   bool
	}{
		{
			name:             "successful write",
			readerBufferSize: 1,
			content: Body{
				ReqID: "test",
			},
			expectedResult: true,
		},
		{
			name:        "closed session",
			setupCloser: true,
			content: Body{
				ReqID: "test",
			},
			expectedResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)

			s := &Session{
				auditLogger: log.NewNopAuditLogger(),
				reader:      make(chan Body, tt.readerBufferSize),
				closer:      &closeOnce{closer: make(chan any)},
			}

			if tt.setupCloser {
				s.closer.Close()
			}

			// Preload messages if needed
			for i := 0; i < tt.preloadMessages; i++ {
				s.reader <- Body{ReqID: "preload"}
			}

			beforeWrite := time.Now()
			result := s.tryWriteToReader(tt.content)

			assert.Equal(tt.expectedResult, result)

			if result && !tt.setupCloser {
				timestamp := s.getLastPackageTimestamp()
				assert.False(timestamp.Before(beforeWrite), "Expected timestamp to be updated after successful write")
			}
		})
	}
}

func TestTryWriteToReaderFullQueue(t *testing.T) {
	s := &Session{
		auditLogger: log.NewNopAuditLogger(),
		reader:      make(chan Body, 1),
		closer:      &closeOnce{closer: make(chan any)},
	}
	queued := Body{ReqID: "queued", Data: []byte("existing")}
	s.reader <- queued
	timestamp := time.Unix(123, 0)
	s.setLastPackageTimestamp(timestamp)

	assert.True(t, s.tryWriteToReader(Body{ReqID: "incoming", Data: []byte("new")}))
	assert.Equal(t, timestamp, s.getLastPackageTimestamp())
	require.Len(t, s.reader, 1)
	assert.Equal(t, queued, <-s.reader)
	assert.Empty(t, s.reader)
}

func TestHandleReaderPipe(t *testing.T) {
	tests := []struct {
		name              string
		setupCloser       bool
		timeoutDuration   time.Duration
		expectedExitAfter time.Duration
	}{
		{
			name:              "normal operation",
			timeoutDuration:   5 * time.Second,
			expectedExitAfter: 10 * time.Second,
		},
		{
			name:              "timeout exceeded",
			timeoutDuration:   100 * time.Millisecond,
			expectedExitAfter: 3 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)

			s := &Session{
				auditLogger: log.NewNopAuditLogger(),
				closer:      &closeOnce{closer: make(chan any)},
			}

			if tt.setupCloser {
				s.closer.Close()
			}

			reader, writer := io.Pipe()
			closec := make(chan any)
			finish := make(chan any)

			// Set initial timestamp
			s.setLastPackageTimestamp(time.Now())

			go s.handleReaderPipe(reader, closec, finish)

			select {
			case <-finish:
				assert.Fail("Pipe handler exited too early")
			case <-time.After(50 * time.Millisecond):
				// Expected - handler should still be running
			}

			if tt.setupCloser {
				select {
				case <-finish:
					// Expected - handler should exit when session is closed
				case <-time.After(tt.expectedExitAfter):
					assert.Fail("Pipe handler didn't exit after session close")
				}
			}

			require.NoError(t, writer.Close())
			require.NoError(t, reader.Close())
		})
	}
}

func TestHandleReaderPipeStaleTimestamp(t *testing.T) {
	s := &Session{closer: &closeOnce{closer: make(chan any)}}
	s.setLastPackageTimestamp(time.Now().Add(-3 * time.Minute))
	body := &reconnectTestReadCloser{Reader: strings.NewReader("")}
	closec := make(chan any)
	finish := make(chan any)

	go s.handleReaderPipe(body, closec, finish)

	select {
	case <-finish:
		assert.True(t, body.closed, "reader pipe must close the response body")
	case <-time.After(5 * time.Second):
		close(closec)
		<-finish
		t.Fatal("reader pipe did not exit for a stale timestamp")
	}
}

func TestCloseOnce(t *testing.T) {
	c := &closeOnce{
		closer: make(chan any),
	}

	// First close should succeed
	c.Close()

	// Second close should not panic
	c.Close()

	// Channel should be closed
	select {
	case <-c.Done():
		// Expected
	default:
		t.Error("Channel should be closed")
	}
}

func TestSessionKeepAlive(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		ctx:            ctx,
		cancel:         cancel,
		epControlPlane: server.URL,
		auditLogger:    log.NewNopAuditLogger(),
		machineID:      "test",
		pipeInterval:   100 * time.Millisecond,
		writer:         make(chan Body, 10),
		reader:         make(chan Body, 10),
		closer:         &closeOnce{closer: make(chan any)},
	}

	// Initialize testable functions with controlled implementations to prevent race conditions
	s.jitterFunc = func(max time.Duration) time.Duration {
		if max == startupJitterMax {
			return 0
		}
		return max
	}
	s.timeAfterFunc = func(d time.Duration) <-chan time.Time {
		// Block reconnection attempts to control shutdown
		return make(chan time.Time)
	}
	s.timeSleepFunc = time.Sleep
	originalStartReader := s.startReader
	originalStartWriter := s.startWriter

	var exitMu sync.Mutex
	var readerExitChans []<-chan reconnectSignal
	var writerExitChans []<-chan reconnectSignal

	s.startReaderFunc = func(ctx context.Context, readerExit chan reconnectSignal, jar *cookiejar.Jar) {
		exitMu.Lock()
		readerExitChans = append(readerExitChans, readerExit)
		exitMu.Unlock()
		originalStartReader(ctx, readerExit, jar)
	}

	s.startWriterFunc = func(ctx context.Context, writerExit chan reconnectSignal, jar *cookiejar.Jar) {
		exitMu.Lock()
		writerExitChans = append(writerExitChans, writerExit)
		exitMu.Unlock()
		originalStartWriter(ctx, writerExit, jar)
	}

	s.checkServerHealthFunc = s.checkServerHealth

	go s.keepAlive()

	// Let it run for a bit to establish connections
	time.Sleep(300 * time.Millisecond)

	// CRITICAL FIX: Cancel the context first to stop the keepAlive loop
	// This prevents the race where keepAlive might be writing to s.closer
	// while we're trying to read it
	cancel()

	// Give keepAlive loop time to exit after context cancellation
	time.Sleep(100 * time.Millisecond)

	// Now it's safe to signal goroutines to exit via closer
	// since keepAlive loop has stopped and won't recreate s.closer
	s.closer.Close()

	// Wait for all goroutines to exit
	waitForExit := func(chans []<-chan reconnectSignal, name string) {
		t.Helper()
		for idx, ch := range chans {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Logf("timeout waiting for %s exit channel %d to close", name, idx)
			}
		}
	}

	exitMu.Lock()
	readerChans := append([]<-chan reconnectSignal(nil), readerExitChans...)
	writerChans := append([]<-chan reconnectSignal(nil), writerExitChans...)
	exitMu.Unlock()

	require.NotEmpty(t, readerChans, "reader goroutine should start")
	require.NotEmpty(t, writerChans, "writer goroutine should start")
	waitForExit(readerChans, "reader")
	waitForExit(writerChans, "writer")

	// Give a bit of time for any pending operations
	time.Sleep(100 * time.Millisecond)

	// Should be able to stop cleanly
	s.Stop()

	require.ErrorIs(t, s.ctx.Err(), context.Canceled)
}

func TestLastPackageTimestamp(t *testing.T) {
	assert := assert.New(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := &Session{
		ctx:         ctx,
		cancel:      cancel,
		auditLogger: log.NewNopAuditLogger(),
		closer:      &closeOnce{closer: make(chan any)},
	}

	// Test initial state
	initialTime := s.getLastPackageTimestamp()
	assert.True(initialTime.IsZero(), "Expected initial timestamp to be zero")

	// Test setting and getting timestamp
	now := time.Now()
	s.setLastPackageTimestamp(now)
	gotTime := s.getLastPackageTimestamp()
	assert.True(gotTime.Equal(now), "Expected timestamp to match set time")

	// Test concurrent access
	const numGoroutines = 100
	var wg sync.WaitGroup
	wg.Add(numGoroutines * 2) // For both readers and writers

	// Launch multiple goroutines to test concurrent reads
	for i := 0; i < numGoroutines; i++ {
		go func() {
			defer wg.Done()
			_ = s.getLastPackageTimestamp()
		}()
	}

	// Launch multiple goroutines to test concurrent writes
	for i := 0; i < numGoroutines; i++ {
		go func(i int) {
			defer wg.Done()
			s.setLastPackageTimestamp(time.Now().Add(time.Duration(i) * time.Millisecond))
		}(i)
	}

	wg.Wait()

	// Verify timestamp was updated during concurrent operations
	finalTime := s.getLastPackageTimestamp()
	assert.False(finalTime.Equal(now), "Expected timestamp to be updated during concurrent operations")
}

func TestReadLoginStateAfterRotation(t *testing.T) {
	ctx := t.Context()
	db, ro, cleanup := sqlite.OpenTestDB(t)
	defer cleanup()
	require.NoError(t, pkgmetadata.CreateTableMetadata(ctx, db))
	login := pkgmetadata.SessionCredentials{Endpoint: "example.com", Token: "first", MachineID: "machine", MachineProof: "proof", LoginID: "first-login"}
	require.NoError(t, login.Store(ctx, db))
	s := &Session{dbRW: db, dbRO: ro, storedLogin: &login, token: login.Token}
	require.NoError(t, s.commitToken(ctx, login.Token, "rotated"))

	current, active, err := s.ReadLoginState(ctx)
	require.NoError(t, err)
	require.True(t, active)
	require.Equal(t, "rotated", current.Token)

	current.LoginID = "next-login"
	require.NoError(t, current.Store(ctx, db))
	latest, active, err := s.ReadLoginState(ctx)
	require.NoError(t, err)
	require.False(t, active)
	require.Equal(t, current, latest)
}

func TestWithStoredLoginCopiesCredentials(t *testing.T) {
	creds := pkgmetadata.SessionCredentials{Endpoint: "control.example", Token: "original-token", MachineID: "machine-123", MachineProof: "proof-456", LoginID: "login-789"}
	want := creds
	option := WithStoredLogin(creds)
	creds.MachineID = "changed-machine"
	creds.MachineProof = "changed-proof"
	op := &Op{}
	option(op)

	assert.NotEqual(t, creds.MachineID, op.machineID)
	assert.NotEqual(t, creds.MachineProof, op.machineProof)
	assert.Equal(t, want.MachineID, op.machineID)
	assert.Equal(t, want.MachineProof, op.machineProof)
	require.NotNil(t, op.storedLogin)
	assert.Equal(t, want, *op.storedLogin)
}

func TestNewSessionInvalidDataDirectory(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(filePath, nil, 0600))

	s, err := NewSession(context.Background(), "", "", "", WithDataDir(filepath.Join(filePath, "child")), WithComponentsRegistry(components.NewRegistry(nil)))
	require.Error(t, err)
	assert.Nil(t, s)
}
