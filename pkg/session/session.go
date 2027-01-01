// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	componentsnvidiagpucounts "github.com/leptonai/gpud/components/accelerator/nvidia/gpu-counts"
	componentsnvidiainfiniband "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband"
	componentsnvidiainfinibanditypes "github.com/leptonai/gpud/components/accelerator/nvidia/infiniband/types"
	componentsnvidianvlink "github.com/leptonai/gpud/components/accelerator/nvidia/nvlink"
	componentstemperature "github.com/leptonai/gpud/components/accelerator/nvidia/temperature"
	componentsxid "github.com/leptonai/gpud/components/accelerator/nvidia/xid"
	componentsnfs "github.com/leptonai/gpud/components/nfs"
	componentsos "github.com/leptonai/gpud/components/os"
	"github.com/leptonai/gpud/pkg/config"
	configcommon "github.com/leptonai/gpud/pkg/config/common"
	pkgcustomplugins "github.com/leptonai/gpud/pkg/custom-plugins"
	pkgfaultinjector "github.com/leptonai/gpud/pkg/fault-injector"
	"github.com/leptonai/gpud/pkg/httputil"
	"github.com/leptonai/gpud/pkg/log"
	pkgmachineinfo "github.com/leptonai/gpud/pkg/machine-info"
	pkgmetadata "github.com/leptonai/gpud/pkg/metadata"
	pkgmetrics "github.com/leptonai/gpud/pkg/metrics"
	pkgnfschecker "github.com/leptonai/gpud/pkg/nfs-checker"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/process"
	sessionstates "github.com/leptonai/gpud/pkg/session/states"
	"github.com/leptonai/gpud/pkg/sqlite"
)

type Op struct {
	auditLogger        log.AuditLogger
	machineID          string
	machineProof       string
	storedLogin        *pkgmetadata.SessionCredentials
	pipeInterval       time.Duration
	enableAutoUpdate   bool
	autoUpdateExitCode int
	rebootCommands     string
	containerd         configcommon.ContainerdConfig
	skipUpdateConfig   bool
	componentsRegistry components.Registry
	dataDir            string
	dbInMemory         bool

	experimentalHealthValidation bool

	nvmlInstance        nvidianvml.Instance
	metricsStore        pkgmetrics.Store
	savePluginSpecsFunc func(context.Context, pkgcustomplugins.Specs) (bool, error)
	faultInjector       pkgfaultinjector.Injector
	dbRW                *sql.DB
	dbRO                *sql.DB
	protocol            Protocol
}

type OpOption func(*Op)

// WithContainerd keeps gossip metadata aligned with the monitored runtime.
func WithContainerd(cfg configcommon.ContainerdConfig) OpOption {
	return func(op *Op) { op.containerd = cfg }
}

var ErrAutoUpdateDisabledButExitCodeSet = errors.New("auto update is disabled but auto update by exit code is set")

func (op *Op) applyOpts(opts []OpOption) error {
	op.autoUpdateExitCode = -1
	op.protocol = ProtocolAuto

	for _, opt := range opts {
		opt(op)
	}

	if op.auditLogger == nil {
		op.auditLogger = log.NewNopAuditLogger()
	}

	if !op.enableAutoUpdate && op.autoUpdateExitCode != -1 {
		return ErrAutoUpdateDisabledButExitCodeSet
	}

	return nil
}

// WithProtocol selects the control-plane session transport.
func WithProtocol(protocol string) OpOption {
	return func(op *Op) {
		op.protocol = Protocol(protocol)
	}
}

func WithAuditLogger(auditLogger log.AuditLogger) OpOption {
	return func(op *Op) {
		op.auditLogger = auditLogger
	}
}

func WithMachineID(machineID string) OpOption {
	return func(op *Op) {
		op.machineID = machineID
	}
}

// WithStoredLogin binds the session and its token rotations to the login
// committed in the runtime database.
func WithStoredLogin(creds pkgmetadata.SessionCredentials) OpOption {
	return func(op *Op) {
		op.machineID, op.machineProof = creds.MachineID, creds.MachineProof
		op.storedLogin = &creds
	}
}

// WithMachineProof sets the per-machine proof returned by control-plane login.
func WithMachineProof(machineProof string) OpOption {
	return func(op *Op) {
		op.machineProof = machineProof
	}
}

func WithPipeInterval(t time.Duration) OpOption {
	return func(op *Op) {
		op.pipeInterval = t
	}
}

func WithEnableAutoUpdate(enableAutoUpdate bool) OpOption {
	return func(op *Op) {
		op.enableAutoUpdate = enableAutoUpdate
	}
}

// WithRebootCommands configures the bash script to run for session reboot requests.
// Empty keeps the built-in host reboot path.
func WithRebootCommands(commands string) OpOption {
	return func(op *Op) {
		op.rebootCommands = commands
	}
}

// WithSkipUpdateConfig skips processing updateConfig session requests when true.
func WithSkipUpdateConfig(skip bool) OpOption {
	return func(op *Op) {
		op.skipUpdateConfig = skip
	}
}

func WithComponentsRegistry(componentsRegistry components.Registry) OpOption {
	return func(op *Op) {
		op.componentsRegistry = componentsRegistry
	}
}

func WithNvidiaInstance(nvmlInstance nvidianvml.Instance) OpOption {
	return func(op *Op) {
		op.nvmlInstance = nvmlInstance
	}
}

func WithDataDir(dataDir string) OpOption {
	return func(op *Op) {
		op.dataDir = dataDir
	}
}

// WithExperimentalHealthValidation preserves the selected collector across auto-updates.
func WithExperimentalHealthValidation(enabled bool) OpOption {
	return func(op *Op) { op.experimentalHealthValidation = enabled }
}

func WithDBInMemory(dbInMemory bool) OpOption {
	return func(op *Op) {
		op.dbInMemory = dbInMemory
	}
}

func WithMetricsStore(metricsStore pkgmetrics.Store) OpOption {
	return func(op *Op) {
		op.metricsStore = metricsStore
	}
}

func WithSavePluginSpecsFunc(savePluginSpecsFunc func(context.Context, pkgcustomplugins.Specs) (bool, error)) OpOption {
	return func(op *Op) {
		op.savePluginSpecsFunc = savePluginSpecsFunc
	}
}

func WithFaultInjector(faultInjector pkgfaultinjector.Injector) OpOption {
	return func(op *Op) {
		op.faultInjector = faultInjector
	}
}

func WithDB(dbRW *sql.DB, dbRO *sql.DB) OpOption {
	return func(op *Op) {
		op.dbRW = dbRW
		op.dbRO = dbRO
	}
}

// Triggers an auto update of GPUd itself by exiting the process with the given exit code.
// Useful when the machine is managed by the Kubernetes daemonset and we want to
// trigger an auto update when the daemonset restarts the machine.
func WithAutoUpdateExitCode(autoUpdateExitCode int) OpOption {
	return func(op *Op) {
		op.autoUpdateExitCode = autoUpdateExitCode
	}
}

type Session struct {
	ctx    context.Context
	cancel context.CancelFunc

	pipeInterval time.Duration

	auditLogger log.AuditLogger

	machineID    string
	machineProof string
	storedLogin  *pkgmetadata.SessionCredentials
	protocol     Protocol

	// epLocalGPUdServer is the endpoint of the local GPUd server
	epLocalGPUdServer string
	// epControlPlane is the endpoint of the control plane
	epControlPlane string

	tokenMu    sync.RWMutex
	token      string
	dataDir    string
	dbInMemory bool

	experimentalHealthValidation bool

	dbRW *sql.DB
	dbRO *sql.DB

	createGossipRequestFunc func(machineID string, nvmlInstance nvidianvml.Instance) (*apiv1.GossipRequest, error)

	setDefaultIbExpectedPortStatesFunc     func(states componentsnvidiainfinibanditypes.ExpectedPortStates)
	setDefaultNVLinkExpectedLinkStatesFunc func(states componentsnvidianvlink.ExpectedLinkStates)
	setDefaultGPUCountsFunc                func(counts componentsnvidiagpucounts.ExpectedGPUCounts)
	setDefaultNFSGroupConfigsFunc          func(cfgs pkgnfschecker.Configs)
	setDefaultXIDThresholdsFunc            func(thresholds componentsxid.Thresholds)
	setDefaultTemperatureThresholdsFunc    func(threshold componentstemperature.Thresholds)
	// setDefaultOSBlockedProcessThresholdsFunc applies os D-state thresholds
	// pushed via updateConfig (e.g., node-group config); returns an error on
	// invalid regexes so the control plane gets feedback.
	setDefaultOSBlockedProcessThresholdsFunc func(thresholds componentsos.BlockedProcessThresholds) error

	nvmlInstance       nvidianvml.Instance
	metricsStore       pkgmetrics.Store
	componentsRegistry components.Registry
	processRunner      process.Runner

	components []string

	closer *closeOnce

	connectionMu         sync.Mutex
	connectionCancel     context.CancelFunc
	connectionGeneration uint64

	writer chan Body
	reader chan Body

	enableAutoUpdate   bool
	autoUpdateExitCode int
	rebootCommands     string

	savePluginSpecsFunc func(context.Context, pkgcustomplugins.Specs) (bool, error)
	faultInjector       pkgfaultinjector.Injector
	skipUpdateConfig    bool
	kapMTLSManager      kapMTLSManager

	diagnosticMu             sync.Mutex
	diagnosticRunning        bool
	diagnosticProcessRunner  process.Runner
	diagnosticExecutablePath string

	lastPackageTimestampMu sync.RWMutex
	lastPackageTimestamp   time.Time

	// Testable functions for dependency injection
	// These allow unit tests to mock time operations, sleep, and connection creation

	// timeAfterFunc returns a channel that receives after duration d
	// In production: time.After, in tests: can be mocked for instant return
	timeAfterFunc func(d time.Duration) <-chan time.Time

	// timeSleepFunc sleeps for duration d
	// In production: time.Sleep, in tests: can be mocked to skip sleep
	timeSleepFunc func(d time.Duration)

	// nowFunc returns the current time.
	// In production: time.Now, in tests: can be mocked for deterministic backoff.
	nowFunc func() time.Time

	// jitterFunc returns a delay in [0, max) for reconnect spreading.
	// In production: random jitter, in tests: can be mocked for deterministic backoff.
	jitterFunc func(max time.Duration) time.Duration

	// startReaderFunc starts a reader connection
	// In production: s.startReader, in tests: can be mocked
	startReaderFunc func(ctx context.Context, readerExit chan reconnectSignal, jar *cookiejar.Jar)

	// startWriterFunc starts a writer connection
	// In production: s.startWriter, in tests: can be mocked
	startWriterFunc func(ctx context.Context, writerExit chan reconnectSignal, jar *cookiejar.Jar)

	// checkServerHealthFunc checks server health
	// In production: s.checkServerHealth, in tests: can be mocked
	checkServerHealthFunc func(ctx context.Context, jar *cookiejar.Jar, token string) error

	// runRebootCommandsFunc runs the configured reboot script.
	// In production: defaultRebootCommands or configured reboot script runner, in tests: can be mocked.
	runRebootCommandsFunc func(ctx context.Context) error
}

type closeOnce struct {
	closer chan any
	once   sync.Once
	sync.RWMutex
}

func (c *closeOnce) Close() {
	c.once.Do(func() {
		close(c.closer)
	})
}

func (c *closeOnce) Done() chan any {
	return c.closer
}

func (s *Session) registerConnectionCancel(cancel context.CancelFunc) func() {
	s.connectionMu.Lock()
	s.connectionGeneration++
	generation := s.connectionGeneration
	s.connectionCancel = cancel
	s.connectionMu.Unlock()

	return func() {
		s.connectionMu.Lock()
		defer s.connectionMu.Unlock()
		if s.connectionGeneration == generation {
			s.connectionCancel = nil
		}
	}
}

func (s *Session) requestReconnect() {
	s.connectionMu.Lock()
	if s.closer != nil {
		s.closer.Close()
	}
	cancel := s.connectionCancel
	s.connectionMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func NewSession(ctx context.Context, epLocalGPUdServer string, epControlPlane string, token string, opts ...OpOption) (*Session, error) {
	op := &Op{}
	if err := op.applyOpts(opts); err != nil {
		return nil, err
	}
	protocol, err := parseProtocol(string(op.protocol))
	if err != nil {
		return nil, err
	}

	dataDir, err := config.ResolveDataDir(op.dataDir)
	if err != nil {
		return nil, err
	}

	cps := make([]string, 0)
	for _, c := range op.componentsRegistry.All() {
		cps = append(cps, c.Name())
	}

	cctx, ccancel := context.WithCancel(ctx)
	instanceType := pkgmachineinfo.NewInstanceTypeCollector(cctx)
	s := &Session{
		ctx:    cctx,
		cancel: ccancel,

		pipeInterval: op.pipeInterval,

		auditLogger: op.auditLogger,

		epLocalGPUdServer: epLocalGPUdServer,
		epControlPlane:    epControlPlane,

		machineID:    op.machineID,
		machineProof: op.machineProof,
		storedLogin:  op.storedLogin,
		protocol:     protocol,
		token:        token,
		dataDir:      dataDir,
		dbInMemory:   op.dbInMemory,

		experimentalHealthValidation: op.experimentalHealthValidation,

		tokenMu: sync.RWMutex{},
		dbRW:    op.dbRW,
		dbRO:    op.dbRO,

		createGossipRequestFunc: func(machineID string, instance nvidianvml.Instance) (*apiv1.GossipRequest, error) {
			req, err := pkgmachineinfo.CreateGossipRequestWithContainerd(machineID, instance, op.containerd)
			if err == nil {
				req.ProviderInstanceType = instanceType.Latest()
			}
			return req, err
		},

		setDefaultIbExpectedPortStatesFunc:       componentsnvidiainfiniband.SetDefaultExpectedPortStates,
		setDefaultNVLinkExpectedLinkStatesFunc:   componentsnvidianvlink.SetDefaultExpectedLinkStates,
		setDefaultGPUCountsFunc:                  componentsnvidiagpucounts.SetDefaultExpectedGPUCounts,
		setDefaultNFSGroupConfigsFunc:            componentsnfs.SetDefaultConfigs,
		setDefaultXIDThresholdsFunc:              componentsxid.SetDefaultThresholds,
		setDefaultTemperatureThresholdsFunc:      componentstemperature.SetDefaultMarginThreshold,
		setDefaultOSBlockedProcessThresholdsFunc: componentsos.SetDefaultBlockedProcessThresholds,

		nvmlInstance:            op.nvmlInstance,
		metricsStore:            op.metricsStore,
		componentsRegistry:      op.componentsRegistry,
		processRunner:           process.NewExclusiveRunner(),
		diagnosticProcessRunner: process.NewExclusiveRunner(),

		components: cps,

		savePluginSpecsFunc: op.savePluginSpecsFunc,
		faultInjector:       op.faultInjector,
		skipUpdateConfig:    op.skipUpdateConfig,

		enableAutoUpdate:   op.enableAutoUpdate,
		autoUpdateExitCode: op.autoUpdateExitCode,
		rebootCommands:     op.rebootCommands,
	}

	s.timeAfterFunc = time.After
	s.timeSleepFunc = time.Sleep
	s.nowFunc = time.Now
	s.jitterFunc = defaultJitter

	s.startReaderFunc = s.startReader
	s.startWriterFunc = s.startWriter
	s.checkServerHealthFunc = s.checkServerHealth
	s.configureRebootCommands(op.rebootCommands)

	s.reader = make(chan Body, 20)
	s.writer = make(chan Body, 20)
	s.closer = &closeOnce{closer: make(chan any)}
	go s.keepAlive()
	go s.serve()

	return s, nil
}

type Body struct {
	Data  []byte `json:"data,omitempty"`
	ReqID string `json:"req_id,omitempty"`
}

// drainReaderChannel removes any stale messages from the reader channel
// to prevent overflow when new connections start writing to it.
// These stale messages could be from:
// - Old reader goroutines that wrote messages before exiting
// - Messages that arrived during the cleanup period
func (s *Session) drainReaderChannel() {
	drained := 0
	for {
		select {
		case <-s.reader:
			drained++
		default:
			// No more messages to drain
			if drained > 0 {
				log.Logger.Warnw("drained stale messages from reader channel", "count", drained)
			}
			return
		}
	}
}

func createHTTPClient(jar *cookiejar.Jar) *http.Client {
	var cookieJar http.CookieJar
	if jar != nil {
		cookieJar = jar
	}
	return &http.Client{
		Jar: cookieJar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			// Session headers carry bearer credentials; never forward them to a redirect target.
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:       30 * time.Second,
				KeepAlive:     30 * time.Second,
				FallbackDelay: 300 * time.Millisecond,
			}).DialContext,
			MaxIdleConns:          10,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 5 * time.Second,
			DisableKeepAlives:     true,
		},
	}
}

func createSessionRequest(ctx context.Context, epControlPlane, machineID, sessionType, token string, body io.Reader) (*http.Request, error) {
	return createSessionRequestWithProof(ctx, epControlPlane, machineID, sessionType, token, "", body)
}

func createSessionRequestWithProof(ctx context.Context, epControlPlane, machineID, sessionType, token, machineProof string, body io.Reader) (*http.Request, error) {
	origin, err := controlPlaneOrigin(epControlPlane)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", epControlPlane+"/api/v1/session", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-GPUD-Machine-ID", machineID)
	req.Header.Set("X-GPUD-Session-Type", sessionType)
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	if machineProof != "" {
		req.Header.Set(httputil.RequestHeaderMachineProof, machineProof)
	}
	req.Header.Set("Origin", origin)

	// Depreciated headers
	req.Header.Set("machine_id", machineID)
	req.Header.Set("session_type", sessionType)
	req.Header.Set("token", token)

	return req, nil
}

func controlPlaneOrigin(epControlPlane string) (string, error) {
	u, err := url.Parse(epControlPlane)
	if err != nil {
		return "", err
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("no host in epControlPlane")
	}
	return host, nil
}

func (s *Session) startWriter(ctx context.Context, writerExit chan reconnectSignal, jar *cookiejar.Jar) {
	sig := reconnectSignal{side: reconnectSideWriter}
	pipeFinishCh := make(chan any)
	goroutineCloseCh := make(chan any)
	defer func() {
		close(goroutineCloseCh)
		s.closer.Close()
		<-pipeFinishCh
		sendReconnectSignal(writerExit, sig)
	}()
	reader, writer := io.Pipe()
	go s.handleWriterPipe(writer, goroutineCloseCh, pipeFinishCh)

	req, err := createSessionRequestWithProof(ctx, s.epControlPlane, s.machineID, "write", s.getToken(), s.machineProof, reader)
	if err != nil {
		sig.err = err
		log.Logger.Warnw("session writer: error creating request", "error", err)
		return
	}

	client := createHTTPClient(jar)
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			sig.err = ctx.Err()
		} else {
			sig.err = err
		}
		log.Logger.Warnw("session writer: error making request", "error", err)
		return
	}

	if resp.StatusCode != http.StatusOK {
		sig = classifySessionHTTPResponse(reconnectSideWriter, resp, s.now())
		log.Logger.Warnw(
			"session writer: request resp not ok -- retrying",
			"status", resp.Status,
			"statusCode", resp.StatusCode,
			"retryAfter", sig.retryAfter.String(),
			"reason", sig.reason,
		)
		return
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	serverID := resp.Header.Get("X-GPUD-Server-ID")
	log.Logger.Infow("session writer: http closed", "status", resp.Status, "statusCode", resp.StatusCode, "serverID", serverID)
}

func (s *Session) handleWriterPipe(writer *io.PipeWriter, closec, finish chan any) {
	defer close(finish)
	defer func() {
		_ = writer.Close()
	}()

	log.Logger.Debugw("session writer: pipe handler started")
	for {
		select {
		case <-s.closer.Done():
			log.Logger.Debugw("session writer: session closed, closing pipe handler")
			return

		case <-closec:
			log.Logger.Debugw("session writer: request finished, closing pipe handler")
			return

		case body := <-s.writer:
			if err := s.writeBodyToPipe(writer, body); err != nil {
				if errors.Is(err, io.ErrClosedPipe) {
					return
				}
			}
		}
	}
}

func (s *Session) writeBodyToPipe(writer *io.PipeWriter, body Body) error {
	bytes, err := json.Marshal(body)
	if err != nil {
		log.Logger.Errorw("session writer: failed to marshal body", "error", err)
		return err
	}

	if _, err := writer.Write(bytes); err != nil {
		log.Logger.Errorw("session writer: failed to write to pipe", "error", err)
		return err
	}

	log.Logger.Debugw("session writer: body written to pipe")
	return nil
}

func (s *Session) startReader(ctx context.Context, readerExit chan reconnectSignal, jar *cookiejar.Jar) {
	sig := reconnectSignal{side: reconnectSideReader}
	goroutineCloseCh := make(chan any)
	pipeFinishCh := make(chan any)
	defer func() {
		close(goroutineCloseCh)
		s.closer.Close()
		<-pipeFinishCh
		sendReconnectSignal(readerExit, sig)
	}()

	req, err := createSessionRequestWithProof(ctx, s.epControlPlane, s.machineID, "read", s.getToken(), s.machineProof, nil)
	if err != nil {
		sig.err = err
		log.Logger.Debugw("session reader: error creating request", "error", err)
		close(pipeFinishCh)
		return
	}

	client := createHTTPClient(jar)
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			sig.err = ctx.Err()
		} else {
			sig.err = err
		}
		log.Logger.Warnw("session reader: error making request -- retrying", "error", err)
		close(pipeFinishCh)
		return
	}

	if resp.StatusCode != http.StatusOK {
		status := resp.Status
		statusCode := resp.StatusCode
		sig = classifySessionHTTPResponse(reconnectSideReader, resp, s.now())
		log.Logger.Warnw(
			"session reader: request resp not ok -- retrying",
			"status", status,
			"statusCode", statusCode,
			"retryAfter", sig.retryAfter.String(),
			"reason", sig.reason,
		)
		if sig.authFailure {
			s.persistLoginStatus(ctx, false, sig.reason)
		}

		close(pipeFinishCh)
		return
	}

	serverID := resp.Header.Get("X-GPUD-Server-ID")
	log.Logger.Infow("session reader got X-GPUD-Server-ID", "serverID", serverID)

	s.processReaderResponse(resp, goroutineCloseCh, pipeFinishCh)
	if ctx.Err() != nil {
		sig.err = ctx.Err()
	}
}

// healthCheckHTTPError is returned by checkServerHealth when the control plane
// responds with a non-OK HTTP status. It carries the status code and response
// body so callers (e.g. keepAlive) can decide whether to persist the failure.
type healthCheckHTTPError struct {
	statusCode int
	body       string
	retryAfter time.Duration
}

func (e *healthCheckHTTPError) Error() string {
	return fmt.Sprintf("server health check failed: HTTP %d: %s", e.statusCode, e.body)
}

const tokenValidationFailureMessage = "failed to validate token"

func loginFailureStatusMessage(statusCode int, body string) (string, bool) {
	switch statusCode {
	case http.StatusForbidden, http.StatusUnauthorized:
	case http.StatusInternalServerError:
		if !strings.Contains(body, tokenValidationFailureMessage) {
			return "", false
		}

		// WHY: some gpud-manager deployments wrap invalid-token validation as
		// HTTP 500/InternalFailure. `gpud status` is operator-facing, so report
		// the authentication cause instead of making a bad token look like a
		// control-plane outage.
		statusCode = http.StatusUnauthorized
		body = invalidTokenStatusBody(body)
	default:
		return "", false
	}

	message := fmt.Sprintf("HTTP %d: %s", statusCode, body)
	if len(message) > 500 {
		message = message[:500]
	}
	return message, true
}

func invalidTokenStatusBody(body string) string {
	payload := make(map[string]any)
	if err := json.Unmarshal([]byte(body), &payload); err == nil {
		payload["code"] = "InvalidToken"
		if _, ok := payload["message"]; !ok {
			payload["message"] = tokenValidationFailureMessage
		}
		if normalized, err := json.Marshal(payload); err == nil {
			return string(normalized)
		}
	}

	return `{"code":"InvalidToken","message":"failed to validate token"}`
}

func (s *Session) checkServerHealth(ctx context.Context, jar *cookiejar.Jar, token string) error {
	u, err := url.Parse(s.epControlPlane)
	if err != nil {
		return err
	}
	if strings.HasPrefix(u.Hostname(), "gpud-gateway.") {
		return nil
	}

	// TODO: we should remove the function once we migrate the session to gpud-gateway
	log.Logger.Infow("session keep alive: checking server health")
	req, err := http.NewRequestWithContext(ctx, "GET", s.epControlPlane+"/healthz", nil)
	if err != nil {
		return err
	}
	if token == "" {
		token = s.getToken()
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))

	client := createHTTPClient(jar)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}

	if resp.StatusCode != http.StatusOK {
		body := readLimitedResponseBody(resp, sessionErrorBodyReadLimit)
		if len(body) > 500 {
			body = body[:500]
		}
		return &healthCheckHTTPError{
			statusCode: resp.StatusCode,
			body:       body,
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), s.now()),
		}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	return nil
}

func (s *Session) setLastPackageTimestamp(t time.Time) {
	s.lastPackageTimestampMu.Lock()
	defer s.lastPackageTimestampMu.Unlock()
	s.lastPackageTimestamp = t
}

func (s *Session) getLastPackageTimestamp() time.Time {
	s.lastPackageTimestampMu.RLock()
	defer s.lastPackageTimestampMu.RUnlock()
	return s.lastPackageTimestamp
}

func (s *Session) setToken(token string) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	s.token = token
}

// ReadLoginState reads the runtime login and reports whether this session
// still owns it. Hold tokenMu across the read so a rotation cannot commit
// between taking the SQLite snapshot and comparing the active token.
func (s *Session) ReadLoginState(ctx context.Context) (pkgmetadata.SessionCredentials, bool, error) {
	s.tokenMu.RLock()
	defer s.tokenMu.RUnlock()
	creds, err := pkgmetadata.ReadSessionCredentials(ctx, s.dbRO)
	if err != nil || s.storedLogin == nil {
		return creds, false, err
	}
	current := *s.storedLogin
	current.Token = s.token
	return creds, creds == current, nil
}

func (s *Session) getToken() string {
	s.tokenMu.RLock()
	defer s.tokenMu.RUnlock()
	return s.token
}

func (s *Session) processReaderResponse(resp *http.Response, goroutineCloseCh, pipeFinishCh chan any) {
	s.setLastPackageTimestamp(time.Now())

	decoder := json.NewDecoder(resp.Body)
	go s.handleReaderPipe(resp.Body, goroutineCloseCh, pipeFinishCh)

	for {
		var content Body
		if err := decoder.Decode(&content); err != nil {
			log.Logger.Errorw("session reader: error decoding response", "error", err)
			break
		}

		if !s.tryWriteToReader(content) {
			return
		}
	}
}

func (s *Session) tryWriteToReader(content Body) bool {
	s.auditLogger.Log(
		log.WithKind("Session"),
		log.WithAuditID(content.ReqID),
		log.WithMachineID(s.machineID),
		log.WithStage("RequestReceived"),
		log.WithRequestURI(s.epControlPlane+"/api/v1/session"),
		log.WithData(auditSessionRequestData(content.Data)),
	)

	select {
	case <-s.closer.Done():
		log.Logger.Debug("session reader: session closed, dropping message")
		return false

	case s.reader <- content:
		s.setLastPackageTimestamp(time.Now())
		log.Logger.Debug("session reader: request received and written to pipe")
		return true

	default:
		log.Logger.Errorw("session reader: reader channel full, dropping message -- WARNING: THIS CAN MAKE GPUd UNRESPONSIVE TO CONTROL PLANE REQUESTS (OFFLINE)")
		return true
	}
}

func (s *Session) handleReaderPipe(respBody io.ReadCloser, closec, finish chan any) {
	defer close(finish)

	log.Logger.Debugw("session reader: pipe handler started")

	threshold := 2 * time.Minute
	ticker := time.NewTicker(1 * time.Second)
	defer func() {
		_ = respBody.Close()
		ticker.Stop()
	}()
	for {
		select {
		case <-s.closer.Done():
			log.Logger.Debugw("session reader: session closed, closing read pipe handler")
			return

		case <-closec:
			log.Logger.Debugw("session reader: request finished, closing read pipe handler")
			return

		case <-ticker.C:
			if time.Since(s.getLastPackageTimestamp()) > threshold {
				log.Logger.Debugw("session reader: exceed read wait timeout, closing read pipe handler")
				return
			}
		}
	}
}

func (s *Session) persistLoginStatus(ctx context.Context, success bool, message string) {
	stateFile := config.StateFilePath(s.dataDir)

	dbRW, err := sqlite.Open(stateFile)
	if err != nil {
		log.Logger.Warnw("failed to open state file for login status", "error", err)
		return
	}
	defer func() {
		_ = dbRW.Close()
	}()

	// Ensure table exists
	if err := sessionstates.CreateTable(ctx, dbRW); err != nil {
		log.Logger.Warnw("failed to create session_states table", "error", err)
		return
	}

	// Insert login status entry
	timestamp := time.Now().Unix()
	if err := sessionstates.Insert(ctx, dbRW, timestamp, success, message); err != nil {
		log.Logger.Warnw("failed to insert login status", "error", err)
		return
	}

	log.Logger.Infow("persisted login status entry", "success", success, "message", message, "timestamp", timestamp)
}

func (s *Session) Stop() {
	// Producers can still be unwinding when Stop returns. Cancellation wakes
	// the queue consumers without closing channels underneath their senders.
	s.cancel()
	s.requestReconnect()
}
