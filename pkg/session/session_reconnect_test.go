package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type reconnectTestReadCloser struct {
	io.Reader
	closed bool
}

func (r *reconnectTestReadCloser) Close() error {
	r.closed = true
	return nil
}

func TestReconnectHelperBoundaryConditions(t *testing.T) {
	t.Run("full exit channel", func(t *testing.T) {
		ch := make(chan reconnectSignal, 1)
		original := reconnectSignal{side: reconnectSideReader, reason: "original"}
		ch <- original

		sendReconnectSignal(ch, reconnectSignal{side: reconnectSideWriter, reason: "dropped"})

		if got, ok := <-ch; !ok || got != original {
			t.Fatalf("first receive = %+v, open = %t, want %+v, open = true", got, ok, original)
		}
		if got, ok := <-ch; ok {
			t.Fatalf("second receive = %+v, want closed channel", got)
		}
	})

	for _, tt := range []struct {
		name string
		max  time.Duration
	}{
		{name: "zero jitter limit", max: 0},
		{name: "negative jitter limit", max: -time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var s *Session
			if got := s.jitter(tt.max); got != 0 {
				t.Fatalf("jitter(%s) = %s, want 0", tt.max, got)
			}
		})
	}
}

func TestReadLimitedResponseBody(t *testing.T) {
	for _, tt := range []struct {
		name string
		resp *http.Response
	}{
		{name: "nil response"},
		{name: "nil body", resp: &http.Response{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := readLimitedResponseBody(tt.resp, 1); got != "" {
				t.Fatalf("body = %q, want empty", got)
			}
		})
	}

	t.Run("default limit truncates and closes", func(t *testing.T) {
		body := strings.Repeat("a", sessionErrorBodyReadLimit) + "extra"
		reader := &reconnectTestReadCloser{Reader: strings.NewReader(body)}
		got := readLimitedResponseBody(&http.Response{Body: reader}, 0)
		if want := body[:sessionErrorBodyReadLimit]; got != want {
			t.Fatalf("body length = %d, want exact prefix of length %d", len(got), len(want))
		}
		if !reader.closed {
			t.Fatal("body was not closed")
		}
	})

	t.Run("read error closes body", func(t *testing.T) {
		reader := &reconnectTestReadCloser{Reader: iotest.ErrReader(errors.New("read failed"))}
		if got := readLimitedResponseBody(&http.Response{Body: reader}, 1); got != "" {
			t.Fatalf("body = %q, want empty", got)
		}
		if !reader.closed {
			t.Fatal("body was not closed")
		}
	})
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 6, 29, 10, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Minute).Format(http.TimeFormat)
	past := now.Add(-time.Minute).Format(http.TimeFormat)

	tests := []struct {
		name string
		in   string
		want time.Duration
	}{
		{name: "empty", in: "", want: 0},
		{name: "seconds", in: "15", want: 15 * time.Second},
		{name: "zero seconds", in: "0", want: 0},
		{name: "negative seconds", in: "-1", want: 0},
		{name: "future http date", in: future, want: 2 * time.Minute},
		{name: "past http date", in: past, want: 0},
		{name: "invalid", in: "soon", want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseRetryAfter(tt.in, now); got != tt.want {
				t.Fatalf("parseRetryAfter(%q) = %s, want %s", tt.in, got, tt.want)
			}
		})
	}
}

func TestClassifySessionHTTPResponse(t *testing.T) {
	now := time.Date(2026, 6, 29, 10, 0, 0, 0, time.UTC)

	t.Run("nil response", func(t *testing.T) {
		got := classifySessionHTTPResponse(reconnectSideReader, nil, now)
		want := reconnectSignal{side: reconnectSideReader}
		if got != want {
			t.Fatalf("signal = %+v, want %+v", got, want)
		}
	})

	t.Run("overload retry after", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"message":"control plane busy"}`)),
		}
		resp.Header.Set("Retry-After", "7")

		sig := classifySessionHTTPResponse(reconnectSideReader, resp, now)
		if sig.side != reconnectSideReader {
			t.Fatalf("side = %q, want %q", sig.side, reconnectSideReader)
		}
		if sig.statusCode != http.StatusServiceUnavailable {
			t.Fatalf("statusCode = %d, want %d", sig.statusCode, http.StatusServiceUnavailable)
		}
		if sig.retryAfter != 7*time.Second {
			t.Fatalf("retryAfter = %s, want 7s", sig.retryAfter)
		}
		if sig.reason != "control plane busy" {
			t.Fatalf("reason = %q, want control plane busy", sig.reason)
		}
		if !sig.isOverload() {
			t.Fatal("expected overload signal")
		}
		if sig.authFailure {
			t.Fatal("did not expect auth failure")
		}
	})

	t.Run("token validation internal failure normalized as auth", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: http.StatusInternalServerError,
			Status:     "500 Internal Server Error",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"code":"InternalFailure","message":"failed to validate token"}`)),
		}

		sig := classifySessionHTTPResponse(reconnectSideWriter, resp, now)
		if !sig.authFailure {
			t.Fatal("expected auth failure")
		}
		if !strings.Contains(sig.reason, "HTTP 401") {
			t.Fatalf("reason %q should contain normalized HTTP 401", sig.reason)
		}
		if !strings.Contains(sig.reason, "InvalidToken") {
			t.Fatalf("reason %q should contain InvalidToken", sig.reason)
		}
	})

	t.Run("falls back to response status", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Status:     "429 Too Many Requests",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("")),
		}

		sig := classifySessionHTTPResponse(reconnectSideReader, resp, now)
		if sig.reason != "429 Too Many Requests" {
			t.Fatalf("reason = %q, want response status", sig.reason)
		}
	})
}

func TestClassifyHealthCheckError(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		statusCode  int
		retryAfter  time.Duration
		reason      string
		authFailure bool
	}{
		{name: "nil error"},
		{
			name: "empty overload response",
			err: fmt.Errorf("health check: %w", &healthCheckHTTPError{
				statusCode: http.StatusServiceUnavailable,
				retryAfter: 9 * time.Second,
			}),
			statusCode: http.StatusServiceUnavailable,
			retryAfter: 9 * time.Second,
			reason:     "Service Unavailable",
		},
		{
			name: "unauthorized response",
			err: fmt.Errorf("health check: %w", &healthCheckHTTPError{
				statusCode: http.StatusUnauthorized,
				body:       "bad token",
			}),
			statusCode:  http.StatusUnauthorized,
			reason:      "HTTP 401: bad token",
			authFailure: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyHealthCheckError(tt.err)
			if got.side != reconnectSideHealthCheck {
				t.Errorf("side = %q, want %q", got.side, reconnectSideHealthCheck)
			}
			if !errors.Is(got.err, tt.err) {
				t.Errorf("err = %v, want retained error %v", got.err, tt.err)
			}
			if got.statusCode != tt.statusCode {
				t.Errorf("statusCode = %d, want %d", got.statusCode, tt.statusCode)
			}
			if got.retryAfter != tt.retryAfter {
				t.Errorf("retryAfter = %s, want %s", got.retryAfter, tt.retryAfter)
			}
			if got.reason != tt.reason {
				t.Errorf("reason = %q, want %q", got.reason, tt.reason)
			}
			if got.authFailure != tt.authFailure {
				t.Errorf("authFailure = %t, want %t", got.authFailure, tt.authFailure)
			}
		})
	}
}

func TestSessionConnectionFailureSignals(t *testing.T) {
	endpoints := []struct {
		name     string
		endpoint string
	}{
		{name: "malformed endpoint", endpoint: "://invalid"},
		{name: "unsupported protocol", endpoint: "unsupported://example.com"},
	}
	sides := []struct {
		name  string
		side  string
		start func(*Session, context.Context, chan reconnectSignal, *cookiejar.Jar)
	}{
		{name: "reader", side: reconnectSideReader, start: (*Session).startReader},
		{name: "writer", side: reconnectSideWriter, start: (*Session).startWriter},
	}

	for _, endpoint := range endpoints {
		for _, side := range sides {
			t.Run(endpoint.name+"/"+side.name, func(t *testing.T) {
				jar, err := cookiejar.New(nil)
				if err != nil {
					t.Fatalf("failed to create cookie jar: %v", err)
				}
				s := &Session{
					epControlPlane: endpoint.endpoint,
					closer:         &closeOnce{closer: make(chan any)},
					writer:         make(chan Body, 1),
				}
				exit := make(chan reconnectSignal, 1)
				side.start(s, context.Background(), exit, jar)

				sig, ok := <-exit
				if !ok {
					t.Fatal("exit channel closed without a signal")
				}
				if sig.side != side.side {
					t.Errorf("side = %q, want %q", sig.side, side.side)
				}
				if sig.err == nil {
					t.Error("signal error = nil, want an error")
				}
				if _, ok := <-exit; ok {
					t.Error("exit channel contained more than one signal")
				}
				select {
				case <-s.closer.Done():
				default:
					t.Error("session closer is not closed")
				}
			})
		}
	}
}

func TestStartReaderCanceledRequest(t *testing.T) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("failed to create cookie jar: %v", err)
	}
	s := &Session{
		epControlPlane: "http://127.0.0.1:1",
		machineID:      "machine-id",
		token:          "token",
		closer:         &closeOnce{closer: make(chan any)},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	exit := make(chan reconnectSignal, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.startReader(ctx, exit, jar)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not exit promptly after cancellation")
	}
	select {
	case <-s.closer.Done():
	default:
		t.Error("session closer is not closed")
	}
	var sig reconnectSignal
	select {
	case got, ok := <-exit:
		if !ok {
			t.Fatal("exit channel closed without a signal")
		}
		sig = got
	default:
		t.Fatal("reader exited without sending a signal")
	}
	if sig.side != reconnectSideReader {
		t.Errorf("side = %q, want %q", sig.side, reconnectSideReader)
	}
	if !errors.Is(sig.err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", sig.err)
	}
	select {
	case _, ok := <-exit:
		if ok {
			t.Error("exit channel contained more than one signal")
		}
	default:
		t.Error("exit channel was not closed")
	}
}

func TestStartReaderRetryAfterSignal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-GPUD-Session-Type"); got != "read" {
			http.Error(w, "unexpected session type: "+got, http.StatusBadRequest)
			return
		}
		w.Header().Set("Retry-After", "13")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"message":"reader overloaded"}`))
	}))
	defer server.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("failed to create cookie jar: %v", err)
	}
	s := &Session{
		epControlPlane: server.URL,
		machineID:      "machine-id",
		token:          "token",
		closer:         &closeOnce{closer: make(chan any)},
		nowFunc: func() time.Time {
			return time.Date(2026, 6, 29, 10, 0, 0, 0, time.UTC)
		},
	}

	readerExit := make(chan reconnectSignal, 1)
	s.startReader(context.Background(), readerExit, jar)

	sig := <-readerExit
	if sig.side != reconnectSideReader {
		t.Fatalf("side = %q, want reader", sig.side)
	}
	if sig.statusCode != http.StatusServiceUnavailable {
		t.Fatalf("statusCode = %d, want %d", sig.statusCode, http.StatusServiceUnavailable)
	}
	if sig.retryAfter != 13*time.Second {
		t.Fatalf("retryAfter = %s, want 13s", sig.retryAfter)
	}
	if sig.reason != "reader overloaded" {
		t.Fatalf("reason = %q, want reader overloaded", sig.reason)
	}
}

func TestStartWriterRetryAfterSignal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-GPUD-Session-Type"); got != "write" {
			http.Error(w, "unexpected session type: "+got, http.StatusBadRequest)
			return
		}
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"writer throttled"}`))
	}))
	defer server.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("failed to create cookie jar: %v", err)
	}
	s := &Session{
		epControlPlane: server.URL,
		machineID:      "machine-id",
		token:          "token",
		closer:         &closeOnce{closer: make(chan any)},
		writer:         make(chan Body, 1),
		nowFunc: func() time.Time {
			return time.Date(2026, 6, 29, 10, 0, 0, 0, time.UTC)
		},
	}

	writerExit := make(chan reconnectSignal, 1)
	s.startWriter(context.Background(), writerExit, jar)

	sig := <-writerExit
	if sig.side != reconnectSideWriter {
		t.Fatalf("side = %q, want writer", sig.side)
	}
	if sig.statusCode != http.StatusTooManyRequests {
		t.Fatalf("statusCode = %d, want %d", sig.statusCode, http.StatusTooManyRequests)
	}
	if sig.retryAfter != 17*time.Second {
		t.Fatalf("retryAfter = %s, want 17s", sig.retryAfter)
	}
	if sig.reason != "writer throttled" {
		t.Fatalf("reason = %q, want writer throttled", sig.reason)
	}
}

func TestReconnectBackoffNextDelay(t *testing.T) {
	t.Run("exponential jitter window", func(t *testing.T) {
		s := &Session{
			jitterFunc: func(max time.Duration) time.Duration {
				return max / 2
			},
		}
		backoff := reconnectBackoff{}

		if got := backoff.nextDelay(s, reconnectSignal{}); got != reconnectInitialBackoff/2 {
			t.Fatalf("first delay = %s, want %s", got, reconnectInitialBackoff/2)
		}
		if got := backoff.nextDelay(s, reconnectSignal{}); got != reconnectInitialBackoff {
			t.Fatalf("second delay = %s, want %s", got, reconnectInitialBackoff)
		}
	})

	t.Run("retry after overrides jitter and adds spreading jitter", func(t *testing.T) {
		s := &Session{
			jitterFunc: func(max time.Duration) time.Duration {
				if max == retryAfterJitterMax {
					return 2 * time.Second
				}
				return time.Second
			},
		}
		backoff := reconnectBackoff{}

		got := backoff.nextDelay(s, reconnectSignal{
			statusCode: http.StatusServiceUnavailable,
			retryAfter: 20 * time.Second,
		})
		if got != 22*time.Second {
			t.Fatalf("delay = %s, want 22s", got)
		}
	})
}

func TestChooseReconnectSignal(t *testing.T) {
	readerGeneric := reconnectSignal{side: reconnectSideReader, reason: "reader failed"}
	writerGeneric := reconnectSignal{side: reconnectSideWriter, reason: "writer failed"}
	readerAuth := reconnectSignal{side: reconnectSideReader, statusCode: http.StatusUnauthorized, authFailure: true, reason: "reader token rejected"}
	writerAuth := reconnectSignal{side: reconnectSideWriter, statusCode: http.StatusUnauthorized, authFailure: true, reason: "writer token rejected"}
	readerRetry := reconnectSignal{side: reconnectSideReader, statusCode: http.StatusTooManyRequests, retryAfter: 11 * time.Second, reason: "reader throttled"}
	writerRetry := reconnectSignal{side: reconnectSideWriter, statusCode: http.StatusServiceUnavailable, retryAfter: 5 * time.Second, reason: "writer overloaded"}
	writerEqualRetry := reconnectSignal{side: reconnectSideWriter, statusCode: http.StatusServiceUnavailable, retryAfter: 11 * time.Second, reason: "writer overloaded"}
	readerOverload := reconnectSignal{side: reconnectSideReader, statusCode: http.StatusTooManyRequests, reason: "reader throttled"}
	writerOverload := reconnectSignal{side: reconnectSideWriter, statusCode: http.StatusServiceUnavailable, reason: "writer overloaded"}
	readerCanceled := reconnectSignal{side: reconnectSideReader, reason: "reader canceled", err: context.Canceled}

	tests := []struct {
		name          string
		first, second reconnectSignal
		want          reconnectSignal
	}{
		{name: "first canceled yields to failure", first: readerCanceled, second: writerGeneric, want: writerGeneric},
		{name: "first overload has longer retry", first: readerRetry, second: writerRetry, want: readerRetry},
		{name: "equal overload retry retains first", first: readerRetry, second: writerEqualRetry, want: readerRetry},
		{name: "first retry overload outranks auth", first: readerRetry, second: writerAuth, want: readerRetry},
		{name: "second retry overload outranks auth", first: readerAuth, second: writerRetry, want: writerRetry},
		{name: "first auth outranks generic", first: readerAuth, second: writerGeneric, want: readerAuth},
		{name: "first overload outranks generic", first: readerOverload, second: writerGeneric, want: readerOverload},
		{name: "second overload outranks generic", first: readerGeneric, second: writerOverload, want: writerOverload},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := chooseReconnectSignal(tt.first, tt.second); got != tt.want {
				t.Fatalf("chooseReconnectSignal() = %+v, want %+v", got, tt.want)
			}
		})
	}

	t.Run("uses longest overload retry after", func(t *testing.T) {
		first := reconnectSignal{side: reconnectSideReader, statusCode: http.StatusTooManyRequests, retryAfter: 5 * time.Second}
		second := reconnectSignal{side: reconnectSideWriter, statusCode: http.StatusServiceUnavailable, retryAfter: 11 * time.Second}

		got := chooseReconnectSignal(first, second)
		if got.side != reconnectSideWriter {
			t.Fatalf("selected side = %q, want writer", got.side)
		}
		if got.retryAfter != 11*time.Second {
			t.Fatalf("selected retryAfter = %s, want 11s", got.retryAfter)
		}
	})

	t.Run("auth failure outranks generic exit", func(t *testing.T) {
		first := reconnectSignal{side: reconnectSideReader}
		second := reconnectSignal{side: reconnectSideWriter, authFailure: true, reason: "bad token"}

		got := chooseReconnectSignal(first, second)
		if got.side != reconnectSideWriter {
			t.Fatalf("selected side = %q, want writer", got.side)
		}
		if !got.authFailure {
			t.Fatal("expected auth failure to be selected")
		}
	})

	t.Run("sibling context shutdown does not hide failure reason", func(t *testing.T) {
		first := reconnectSignal{side: reconnectSideReader, statusCode: http.StatusServiceUnavailable, retryAfter: 30 * time.Second}
		second := reconnectSignal{side: reconnectSideWriter, err: context.Canceled}

		got := chooseReconnectSignal(first, second)
		if got.side != reconnectSideReader {
			t.Fatalf("selected side = %q, want reader", got.side)
		}
		if got.retryAfter != 30*time.Second {
			t.Fatalf("selected retryAfter = %s, want 30s", got.retryAfter)
		}
	})

	t.Run("context shutdown selected when no failure reason exists", func(t *testing.T) {
		first := reconnectSignal{side: reconnectSideReader, err: context.Canceled}
		second := reconnectSignal{}

		got := chooseReconnectSignal(first, second)
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("selected err = %v, want context.Canceled", got.err)
		}
	})
}

func TestCheckServerHealthCapturesRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Retry-After", "9")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"slow down"}`))
	}))
	defer server.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("failed to create cookie jar: %v", err)
	}
	s := &Session{
		epControlPlane: server.URL,
		token:          "token",
		nowFunc: func() time.Time {
			return time.Date(2026, 6, 29, 10, 0, 0, 0, time.UTC)
		},
	}

	err = s.checkServerHealth(context.Background(), jar, "")
	var httpErr *healthCheckHTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("expected healthCheckHTTPError, got %v", err)
	}
	if httpErr.statusCode != http.StatusTooManyRequests {
		t.Fatalf("statusCode = %d, want %d", httpErr.statusCode, http.StatusTooManyRequests)
	}
	if httpErr.retryAfter != 9*time.Second {
		t.Fatalf("retryAfter = %s, want 9s", httpErr.retryAfter)
	}
	if httpErr.body != `{"message":"slow down"}` {
		t.Fatalf("body = %q", httpErr.body)
	}
}

func TestCheckServerHealthRequestFailures(t *testing.T) {
	t.Run("malformed endpoint", func(t *testing.T) {
		s := &Session{epControlPlane: "http://%zz"}
		err := s.checkServerHealth(context.Background(), nil, "token")
		var urlErr *url.Error
		var escapeErr url.EscapeError
		if !errors.As(err, &urlErr) || !errors.As(err, &escapeErr) {
			t.Fatalf("error = %v, want URL escape parsing error", err)
		}
	})

	t.Run("canceled request", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		defer server.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		s := &Session{epControlPlane: server.URL}
		if err := s.checkServerHealth(ctx, nil, "token"); !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	})
}

func TestCheckServerHealthTruncatesErrorBody(t *testing.T) {
	body := strings.Repeat("a", 500) + strings.Repeat("b", 100)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("failed to create cookie jar: %v", err)
	}
	s := &Session{epControlPlane: server.URL, token: "token", nowFunc: time.Now}
	err = s.checkServerHealth(context.Background(), jar, "")
	var httpErr *healthCheckHTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("expected healthCheckHTTPError, got %v", err)
	}
	if httpErr.statusCode != http.StatusServiceUnavailable {
		t.Errorf("statusCode = %d, want %d", httpErr.statusCode, http.StatusServiceUnavailable)
	}
	if httpErr.body != body[:500] {
		t.Errorf("body = %q, want %q", httpErr.body, body[:500])
	}
}
