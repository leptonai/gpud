// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	stdos "os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	swaggerfiles "github.com/swaggo/files"
	ginswagger "github.com/swaggo/gin-swagger"

	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/components/all"
	_ "github.com/leptonai/gpud/docs/apis"
	lepconfig "github.com/leptonai/gpud/pkg/config"
	pkgcustomplugins "github.com/leptonai/gpud/pkg/custom-plugins"
	"github.com/leptonai/gpud/pkg/eventstore"
	pkgfaultinjector "github.com/leptonai/gpud/pkg/fault-injector"
	pkgfirmware "github.com/leptonai/gpud/pkg/firmware"
	gpudmanager "github.com/leptonai/gpud/pkg/gpud-manager"
	pkghost "github.com/leptonai/gpud/pkg/host"
	"github.com/leptonai/gpud/pkg/httputil"
	pkgkmsgwriter "github.com/leptonai/gpud/pkg/kmsg/writer"
	"github.com/leptonai/gpud/pkg/log"
	pkgmetadata "github.com/leptonai/gpud/pkg/metadata"
	pkgmetrics "github.com/leptonai/gpud/pkg/metrics"
	pkgmetricsrecorder "github.com/leptonai/gpud/pkg/metrics/recorder"
	pkgmetricsscraper "github.com/leptonai/gpud/pkg/metrics/scraper"
	pkgmetricsstore "github.com/leptonai/gpud/pkg/metrics/store"
	pkgmetricssyncer "github.com/leptonai/gpud/pkg/metrics/syncer"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/nvsentinel"
	"github.com/leptonai/gpud/pkg/session"
	"github.com/leptonai/gpud/pkg/sqlite"
	pkgupdate "github.com/leptonai/gpud/pkg/update"
)

// firmwareFirstCollectTimeout bounds how long New waits for the first firmware
// collection before the session starts.
const firmwareFirstCollectTimeout = 30 * time.Second

// Server is the gpud main daemon
type Server struct {
	listener      net.Listener
	httpServer    *http.Server
	stopOnce      sync.Once
	cancel        context.CancelFunc
	metricsSyncer *pkgmetricssyncer.Syncer
	nvmlInstance  nvidianvml.Instance

	auditLogger log.AuditLogger

	dbRW      *sql.DB
	dbRO      *sql.DB
	stateFile string

	// initRegistry is the registry for init plugins
	// that runs before the regular components
	// e.g., install python, ...
	// in most cases, this runs only once
	// to avoid conflicting with other periodic checks
	initRegistry components.Registry

	// componentsRegistry is the registry for the regular components
	componentsRegistry components.Registry

	machineIDMu sync.RWMutex
	machineID   string

	// epLocalGPUdServer is the endpoint of the local GPUd server
	epLocalGPUdServer string

	fifoPath string
	fifo     *stdos.File

	dataDir    string
	dbInMemory bool

	gpudInstance *components.GPUdInstance
	session      *session.Session
	tokenMu      sync.Mutex // protects session replacement and FIFO setup during shutdown
	stopped      bool

	enableAutoUpdate        bool
	autoUpdateExitCode      int
	rebootCommands          string
	skipSessionUpdateConfig bool
	sessionProtocol         string

	pluginSpecsFile        string
	pluginSpecsFileManaged bool
	faultInjector          pkgfaultinjector.Injector
}

type UserToken struct {
	userToken string
	mu        sync.RWMutex
}

func createURL(endpoint string) string {
	host := endpoint
	if strings.Contains(endpoint, "://") {
		u, err := url.Parse(endpoint)
		if err == nil && u != nil {
			host = u.Host
		}
	}
	return fmt.Sprintf("https://%s", host)
}

// New acquires the listening socket before initializing the server.
func New(ctx context.Context, auditLogger log.AuditLogger, config *lepconfig.Config, packageManager *gpudmanager.Manager) (*Server, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("failed to validate config: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", config.Address)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire listener: %w", err)
	}
	return NewWithListener(ctx, auditLogger, config, packageManager, listener)
}

// NewWithListener serves HTTPS on an already acquired TCP listener. It takes
// ownership of listener, closing it on initialization failure or Server.Stop.
// Callers that log in before constructing the server must acquire the listener
// before login and retain it until this call, including across credential refresh.
func NewWithListener(ctx context.Context, auditLogger log.AuditLogger, config *lepconfig.Config, packageManager *gpudmanager.Manager, listener net.Listener) (_ *Server, retErr error) {
	if listener == nil {
		return nil, errors.New("listener is required")
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Server{listener: listener, cancel: cancel, auditLogger: auditLogger}
	defer func() {
		if retErr != nil {
			s.Stop()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("failed to validate config: %w", err)
	}

	s.dbInMemory = config.DBInMemory
	s.enableAutoUpdate = config.EnableAutoUpdate
	s.autoUpdateExitCode = config.AutoUpdateExitCode
	s.rebootCommands = config.RebootCommands
	s.skipSessionUpdateConfig = config.SkipSessionUpdateConfig
	s.sessionProtocol = config.SessionProtocol
	s.pluginSpecsFile = config.PluginSpecsFile
	s.pluginSpecsFileManaged = config.PluginSpecsFileManaged

	// Local requests must reach this listener, including when a caller supplies
	// a socket bound on a different port. Preserve the configured hostname.
	listenAddress := config.Address
	if addr, ok := listener.Addr().(*net.TCPAddr); ok {
		if host, _, err := net.SplitHostPort(config.Address); err == nil {
			listenAddress = net.JoinHostPort(host, strconv.Itoa(addr.Port))
		}
	}

	dataDir, err := lepconfig.ResolveDataDir(config.DataDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve data dir: %w", err)
	}
	config.DataDir = dataDir
	s.dataDir = dataDir
	if config.State == "" {
		config.State = lepconfig.StateFilePath(config.DataDir)
	}

	s.stateFile = config.State

	if config.DBInMemory {
		// Use shared in-memory database for both read-write and read-only connections
		// ref. https://github.com/mattn/go-sqlite3?tab=readme-ov-file#faq
		s.dbRW, err = sqlite.Open(":memory:", sqlite.WithCache("shared"))
		if err != nil {
			return nil, fmt.Errorf("failed to open in-memory database (for read-write): %w", err)
		}
		s.dbRO, err = sqlite.Open(":memory:", sqlite.WithCache("shared"), sqlite.WithReadOnly(true))
		if err != nil {
			return nil, fmt.Errorf("failed to open in-memory database (for read-only): %w", err)
		}
		log.Logger.Infow("using in-memory SQLite database", "connection", "file::memory:?cache=shared")
	} else {
		// File-based database (config.State is guaranteed to be set earlier)
		s.dbRW, err = sqlite.Open(config.State)
		if err != nil {
			return nil, fmt.Errorf("failed to open state file (for read-write): %w", err)
		}
		s.dbRO, err = sqlite.Open(config.State, sqlite.WithReadOnly(true))
		if err != nil {
			return nil, fmt.Errorf("failed to open state file (for read-only): %w", err)
		}
	}

	dbRW, dbRO := s.dbRW, s.dbRO
	if err := pkgmetadata.CreateTableMetadata(ctx, dbRW); err != nil {
		return nil, fmt.Errorf("failed to create metadata table: %w", err)
	}

	seed := pkgmetadata.SessionCredentials{
		MachineID: config.SessionMachineID, Endpoint: config.SessionEndpoint,
		Token: config.SessionToken, MachineProof: config.SessionMachineProof,
	}
	if config.DBInMemory && seed.Complete() {
		if err := seed.Store(ctx, dbRW); err != nil {
			return nil, fmt.Errorf("failed to seed session credentials: %w", err)
		}
	}

	eventsRetentionPeriod := config.EventsRetentionPeriod.Duration
	if eventsRetentionPeriod <= 0 {
		// Backward-compatible fallback for callers that still only populate retention_period.
		eventsRetentionPeriod = config.MetricsRetentionPeriod.Duration
	}
	eventStore, err := eventstore.New(dbRW, dbRO, eventsRetentionPeriod)
	if err != nil {
		return nil, fmt.Errorf("failed to open events database: %w", err)
	}

	rebootEventStore := pkghost.NewRebootEventStoreWithRetention(eventStore, eventsRetentionPeriod)

	// only record once when we create the server instance
	cctx, ccancel := context.WithTimeout(ctx, time.Minute)
	err = rebootEventStore.RecordReboot(cctx)
	ccancel()
	if err != nil {
		log.Logger.Errorw("failed to record reboot", "error", err)
	}

	promScraper, err := pkgmetricsscraper.NewPrometheusScraper(pkgmetrics.DefaultGatherer())
	if err != nil {
		return nil, fmt.Errorf("failed to create scraper: %w", err)
	}
	metricsSQLiteStore, err := pkgmetricsstore.NewSQLiteStore(ctx, dbRW, dbRO, pkgmetricsstore.DefaultTableName)
	if err != nil {
		return nil, fmt.Errorf("failed to create metrics store: %w", err)
	}
	syncer := pkgmetricssyncer.NewSyncer(
		ctx,
		promScraper,
		metricsSQLiteStore,
		time.Minute,
		time.Minute,
		config.MetricsRetentionPeriod.Duration,
	)
	s.metricsSyncer = syncer
	syncer.Start()

	promRecorder := pkgmetricsrecorder.NewPrometheusRecorder(ctx, 15*time.Minute, dbRO)
	promRecorder.Start()

	s.fifoPath = lepconfig.FifoFilePath(dataDir)

	s.machineID, err = pkgmetadata.ReadMachineID(ctx, dbRO)
	if err != nil {
		return nil, fmt.Errorf("failed to read machine uid: %w", err)
	}

	kmsgWriter := pkgkmsgwriter.NewWriter(pkgkmsgwriter.DefaultDevKmsg)
	s.faultInjector = pkgfaultinjector.NewInjector(kmsgWriter)

	var nvmlInstance nvidianvml.Instance
	if config.FailureInjector != nil && (len(config.FailureInjector.GPUUUIDsWithGPULost) > 0 ||
		len(config.FailureInjector.GPUUUIDsWithGPURequiresReset) > 0 ||
		len(config.FailureInjector.GPUUUIDsWithFabricStateHealthSummaryUnhealthy) > 0 ||
		config.FailureInjector.GPUProductNameOverride != "" ||
		config.FailureInjector.NVMLDeviceGetDevicesError) {
		// If failure injector is configured for NVML-level errors or product name override, use it
		nvmlInstance, err = nvidianvml.NewWithFailureInjector(&nvidianvml.FailureInjectorConfig{
			GPUUUIDsWithGPULost:                           config.FailureInjector.GPUUUIDsWithGPULost,
			GPUUUIDsWithGPURequiresReset:                  config.FailureInjector.GPUUUIDsWithGPURequiresReset,
			GPUUUIDsWithFabricStateHealthSummaryUnhealthy: config.FailureInjector.GPUUUIDsWithFabricStateHealthSummaryUnhealthy,
			GPUProductNameOverride:                        config.FailureInjector.GPUProductNameOverride,
			NVMLDeviceGetDevicesError:                     config.FailureInjector.NVMLDeviceGetDevicesError,
		})
	} else {
		nvmlInstance, err = nvidianvml.NewWithExitOnSuccessfulLoad(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create NVML instance: %w", err)
	}

	s.nvmlInstance = nvmlInstance

	// Start early so the first collection overlaps component startup.
	// It also runs without NVML: CPU-only hosts can report NIC and DOCA versions.
	firmwareReady := pkgfirmware.Start(ctx, pkgfirmware.Options{
		NVMLInstance:           nvmlInstance,
		InfinibandClassRootDir: config.NvidiaToolOverwrites.InfinibandClassRootDir,
	}, pkgfirmware.DefaultCollectInterval)

	// Start the NVSentinel receiver before component registration.
	// Components subscribe to it in their constructors, so it must be
	// ready when they are created.
	var nvsSource nvsentinel.Source
	nvsDedupWindow := nvsentinel.DefaultEventDedupWindow
	if config.NVSentinel != nil {
		if config.NVSentinel.EventDedupWindow.Duration > 0 {
			nvsDedupWindow = config.NVSentinel.EventDedupWindow.Duration
		}
		if config.NVSentinel.Enabled {
			socketPath := config.NVSentinel.SocketPath
			if socketPath == "" {
				socketPath = nvsentinel.DefaultSocketPath
			}
			nvsSource, err = nvsentinel.New(socketPath)
			if err != nil {
				return nil, fmt.Errorf("failed to start nvsentinel receiver: %w", err)
			}
		}
	}

	s.gpudInstance = &components.GPUdInstance{
		RootCtx:                      ctx,
		ExperimentalHealthValidation: config.ExperimentalHealthValidation,

		MachineID: s.machineID,

		NVMLInstance:         nvmlInstance,
		NVIDIAToolOverwrites: config.NvidiaToolOverwrites,

		DBRW: dbRW,
		DBRO: dbRO,

		EventStore:       eventStore,
		RebootEventStore: rebootEventStore,

		MountPoints:  []string{"/"},
		MountTargets: []string{"/var/lib/kubelet"},

		FindmntCommands:       config.FindmntCommands,
		LsblkCommands:         config.LsblkCommands,
		BlockdevUsageCommands: config.BlockdevUsageCommands,
		NFSHostRoot:           config.NFSHostRoot,

		ContainerdServiceActiveCommands:  config.ContainerdServiceActiveCommands,
		Containerd:                       config.Containerd,
		ContainerdDanglingPodGracePeriod: config.ContainerdDanglingPodGracePeriod.Duration,

		FailureInjector: config.FailureInjector,

		NVSentinel:                 nvsSource,
		NVSentinelEventDedupWindow: nvsDedupWindow,
	}
	if s.gpudInstance.MachineID == "" {
		s.gpudInstance.MachineID = pkghost.MachineID()
		log.Logger.Infow("assigned machine id not found, using host level machine ID", "machineID", s.gpudInstance.MachineID)
	}

	s.componentsRegistry = components.NewRegistry(s.gpudInstance)
	for _, c := range all.All() {
		name := c.Name

		shouldEnable := config.ShouldEnable(name)
		if config.ShouldDisable(name) {
			shouldEnable = false
		}

		if shouldEnable {
			s.componentsRegistry.MustRegister(c.InitFunc)
		}
	}

	// must be registered before starting the components
	s.initRegistry = components.NewRegistry(s.gpudInstance)
	if err := s.loadPluginSpecs(config.PluginSpecsFile); err != nil {
		if !config.PluginSpecsFileManaged {
			return nil, err
		}
		s.quarantinePluginSpecs(config.PluginSpecsFile, err)
	}

	// component must be started after initialization
	for _, c := range s.componentsRegistry.All() {
		if err = c.Start(); err != nil {
			return nil, fmt.Errorf("failed to start component %s: %w", c.Name(), err)
		}
	}
	go doCompact(ctx, dbRW, config.CompactPeriod.Duration)

	cert, err := s.generateSelfSignedCert()
	if err != nil {
		return nil, fmt.Errorf("failed to generate tls cert: %w", err)
	}

	router := gin.Default()
	installRootGinMiddlewares(router)
	installCommonGinMiddlewares(router, log.Logger.Desugar())

	globalHandler := newGlobalHandler(config, s.componentsRegistry, metricsSQLiteStore, s.gpudInstance, s.faultInjector)

	// if the request header is set "Accept-Encoding: gzip",
	// the middleware automatically gzip-compresses the response with the response header "Content-Encoding: gzip"
	v1Group := router.Group("/v1")
	v1Group.Use(gzip.Gzip(gzip.DefaultCompression, gzip.WithExcludedPaths([]string{"/update/"})))
	globalHandler.registerComponentRoutes(v1Group)
	globalHandler.registerPluginRoutes(v1Group)

	promHandler := promhttp.HandlerFor(pkgmetrics.DefaultGatherer(), promhttp.HandlerOpts{})
	router.GET("/metrics", func(ctx *gin.Context) {
		promHandler.ServeHTTP(ctx.Writer, ctx.Request)
	})

	router.GET(URLPathSwagger, ginswagger.WrapHandler(swaggerfiles.Handler))
	router.GET(URLPathHealthz, healthz())
	router.GET(URLPathMachineInfo, globalHandler.machineInfo)
	router.POST(URLPathInjectFault, globalHandler.injectFault)

	adminGroup := router.Group(urlPathAdmin)
	adminGroup.GET(urlPathConfig, handleAdminConfig(config))
	adminGroup.GET(urlPathPackages, handleAdminPackagesStatus(packageManager))

	if config.Pprof {
		log.Logger.Debugw("registering pprof handlers")
		adminGroup.GET("/pprof/profile", gin.WrapH(http.HandlerFunc(pprof.Profile)))
		adminGroup.GET("/pprof/heap", gin.WrapH(pprof.Handler("heap")))
		adminGroup.GET("/pprof/trace", gin.WrapH(http.HandlerFunc(pprof.Trace)))
	}

	s.epLocalGPUdServer, err = httputil.CreateURL("https", listenAddress, "")
	if err != nil {
		return nil, fmt.Errorf("failed to create local GPUd server endpoint: %w", err)
	}

	// The control plane replaces the stored machine info on every gossip, so a
	// session that starts before the first collection would clear firmware
	// until the next gossip.
	if !pkgfirmware.WaitFirst(ctx, firmwareReady, firmwareFirstCollectTimeout) {
		log.Logger.Warnw("starting session before the first firmware collection finished", "timeout", firmwareFirstCollectTimeout)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.httpServer = &http.Server{
		Addr:      listenAddress,
		Handler:   router,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
	}
	userToken := &UserToken{}
	go s.updateToken(ctx, metricsSQLiteStore, userToken)
	go s.startListener(config)
	go updateFromVersionFile(ctx, config.AutoUpdateExitCode, config.VersionFile)

	return s, nil
}

func (s *Server) Stop() {
	s.stopOnce.Do(s.stop)
}

func (s *Server) stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.tokenMu.Lock()
	s.stopped = true
	if s.session != nil {
		s.session.Stop()
	}
	if s.fifo != nil {
		owned, statErr := s.fifo.Stat()
		current, pathErr := stdos.Lstat(s.fifoPath)
		if statErr == nil && pathErr == nil && stdos.SameFile(owned, current) {
			if err := stdos.Remove(s.fifoPath); err != nil && !stdos.IsNotExist(err) {
				log.Logger.Warnw("failed to remove fifo", "error", err)
			}
		}
		if err := s.fifo.Close(); err != nil {
			log.Logger.Warnw("failed to close fifo", "error", err)
		}
	}
	s.tokenMu.Unlock()

	if s.gpudInstance != nil && s.gpudInstance.NVSentinel != nil {
		log.Logger.Debugw("closing nvsentinel receiver")
		if err := s.gpudInstance.NVSentinel.Close(); err != nil {
			log.Logger.Warnw("failed to close nvsentinel receiver", "error", err)
		}
	}
	if s.httpServer != nil {
		_ = s.httpServer.Close()
	}
	if s.listener != nil {
		_ = s.listener.Close()
	}

	if s.componentsRegistry != nil {
		for _, component := range s.componentsRegistry.All() {
			closer, ok := component.(io.Closer)
			if !ok {
				continue
			}
			if err := closer.Close(); err != nil {
				log.Logger.Errorf("failed to close plugin %v: %v", component.Name(), err)
			}
		}
	}

	if s.nvmlInstance != nil {
		if err := s.nvmlInstance.Shutdown(); err != nil {
			log.Logger.Warnw("failed to shut down NVML instance", "error", err)
		}
	}
	if s.metricsSyncer != nil {
		s.metricsSyncer.Stop()
	}

	if s.gpudInstance != nil && s.gpudInstance.RebootEventStore != nil {
		if closer, ok := s.gpudInstance.RebootEventStore.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				log.Logger.Warnw("failed to close reboot event store", "error", err)
			}
		}
	}

	if s.dbRW != nil {
		if cerr := s.dbRW.Close(); cerr != nil {
			log.Logger.Warnw("failed to close read-write db", "error", cerr)
		} else {
			log.Logger.Debugw("successfully closed read-write db")
		}
	}
	if s.dbRO != nil {
		if cerr := s.dbRO.Close(); cerr != nil {
			log.Logger.Warnw("failed to close read-only db", "error", cerr)
		} else {
			log.Logger.Debugw("successfully closed read-only db")
		}
	}
}

func (s *Server) generateSelfSignedCert() (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}

	// Create a certificate template
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			Organization: []string{"Lepton AI"},
		},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}

	// Create the certificate
	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}

	// Encode the certificate and private key to PEM format
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	privDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: privDER})

	// Load the certificate
	cert, err := tls.X509KeyPair(certPEM, privPEM)
	if err != nil {
		return tls.Certificate{}, err
	}

	return cert, nil
}

func (s *Server) WaitUntilMachineID(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	log.Logger.Infow("waiting for machine id")
	for {
		s.machineIDMu.RLock()
		machineID := s.machineID
		s.machineIDMu.RUnlock()

		log.Logger.Infow("current server machine id", "id", machineID)

		if machineID != "" {
			break
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		machineID, err := pkgmetadata.ReadMachineID(ctx, s.dbRO)
		if err != nil {
			log.Logger.Errorw("failed to read machine uid", "error", err)
			continue
		}
		if machineID == "" {
			log.Logger.Debugw("machine id is not set, waiting for it to be set")
			continue
		}

		s.machineIDMu.Lock()
		s.machineID = machineID
		s.machineIDMu.Unlock()

		log.Logger.Infow("loaded server machine id", "id", machineID)
		break
	}
}

// login always commits to the state file, even when the server uses an
// in-memory database or a custom runtime database.
func (s *Server) readLoginCredentials(ctx context.Context) (pkgmetadata.SessionCredentials, error) {
	db, err := sqlite.Open(lepconfig.StateFilePath(s.dataDir), sqlite.WithReadOnly(true))
	if err != nil {
		return pkgmetadata.SessionCredentials{}, err
	}
	defer func() { _ = db.Close() }()
	return pkgmetadata.ReadSessionCredentials(ctx, db)
}

func (s *Server) updateToken(ctx context.Context, metricsStore pkgmetrics.Store, token *UserToken) {
	// Subscribe before taking the snapshot. A login that commits while the
	// first session starts can already queue its notification.
	pipe, pipeErr := s.openTokenFIFO(s.fifoPath)
	creds, err := pkgmetadata.ReadSessionCredentials(ctx, s.dbRO)
	if err != nil {
		log.Logger.Warnw("failed to read initial session credentials", "error", err)
	}
	separateDB := !s.usesLoginState()
	fromExternalLogin := false
	var lastApplied pkgmetadata.SessionCredentials
	if separateDB && (err == nil || s.dbInMemory) {
		if latest, readErr := s.readLoginCredentials(ctx); readErr == nil && latest.Complete() {
			// Only replace a custom DB's existing login when both records
			// identify distinct registrations. Older DBs can be independently configured.
			sameLogin := creds.SameLogin(latest)
			newLogin := creds.LoginID != "" && latest.LoginID != "" && latest.LoginID != creds.LoginID
			switch {
			case !s.dbInMemory && sameLogin && creds.Token != "":
				// A custom state file can retain a rotation across restarts.
				// Remember the imported login while keeping its runtime token.
				lastApplied = latest
			case s.dbInMemory || creds == (pkgmetadata.SessionCredentials{}) || newLogin || sameLogin:
				// Login can commit before this process opens its FIFO.
				creds, fromExternalLogin = latest, true
			}
		}
	}
	for ctx.Err() == nil {
		if creds.Complete() && (!fromExternalLogin || creds != lastApplied) {
			// A separate runtime DB owns control-plane rotations. Import each
			// committed login once so a second FIFO read cannot undo a rotation.
			if fromExternalLogin {
				err = creds.Store(ctx, s.dbRW)
			}
			if err != nil {
				log.Logger.Warnw("could not import login credentials", "error", err)
			} else if s.replaceSession(ctx, creds, metricsStore) {
				if fromExternalLogin {
					lastApplied = creds
				}
				token.mu.Lock()
				token.userToken = creds.Token
				token.mu.Unlock()
			}
		}
		if pipeErr != nil {
			if !errors.Is(pipeErr, context.Canceled) {
				log.Logger.Warnw("could not open token pipe", "error", pipeErr)
			}
			return
		}

		// A FIFO is a byte stream. Reads can split a token or coalesce several
		// writes. Existing login clients commit before writing, so any bytes
		// are sufficient to reload the latest complete credential set.
		var signal [4096]byte
		if _, err := pipe.Read(signal[:]); err != nil {
			if !errors.Is(err, stdos.ErrClosed) && !errors.Is(err, io.EOF) {
				log.Logger.Warnw("could not read token pipe", "error", err)
			}
			return
		}
		fromExternalLogin = separateDB
		creds, err = s.readLoginCredentials(ctx)
		if err != nil {
			log.Logger.Warnw("could not reload login credentials", "error", err)
		}
	}
}

// Stop retires the FIFO before releasing the listener. A late-starting token
// worker must never remove or recreate the next server's FIFO.
func (s *Server) openTokenFIFO(path string) (*stdos.File, error) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.stopped {
		return nil, context.Canceled
	}
	if info, err := stdos.Lstat(path); err == nil {
		if info.Mode()&stdos.ModeNamedPipe == 0 {
			return nil, errors.New("token path is not a FIFO")
		}
		if err := stdos.Remove(path); err != nil {
			return nil, err
		}
	} else if !stdos.IsNotExist(err) {
		return nil, err
	}
	if err := syscall.Mkfifo(path, 0600); err != nil {
		return nil, err
	}
	// On Linux O_RDWR avoids waiting for a writer at open and avoids EOF
	// between writers. O_NONBLOCK lets Go's poller interrupt Read on Close.
	pipe, err := stdos.OpenFile(path, stdos.O_RDWR|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := pipe.Stat()
	if err != nil || info.Mode()&stdos.ModeNamedPipe == 0 {
		_ = pipe.Close()
		return nil, errors.New("could not verify open token pipe")
	}
	s.fifo = pipe
	return pipe, nil
}

func (s *Server) replaceSession(ctx context.Context, creds pkgmetadata.SessionCredentials, metricsStore pkgmetrics.Store) bool {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.stopped || ctx.Err() != nil {
		return false
	}
	if s.session != nil {
		// A FIFO snapshot can predate an in-flight control-plane rotation.
		latest, active, err := s.session.ReadLoginState(ctx)
		if err != nil {
			log.Logger.Warnw("could not read current session credentials", "error", err)
			return false
		}
		if active {
			return true
		}
		if !latest.Complete() {
			return false
		}
		creds = latest
	}
	next, err := session.NewSession(ctx, s.epLocalGPUdServer, createURL(creds.Endpoint), creds.Token,
		session.WithStoredLogin(creds),
		session.WithAuditLogger(s.auditLogger),
		session.WithPipeInterval(3*time.Second),
		session.WithEnableAutoUpdate(s.enableAutoUpdate),
		session.WithAutoUpdateExitCode(s.autoUpdateExitCode),
		session.WithRebootCommands(s.rebootCommands),
		session.WithContainerd(s.gpudInstance.Containerd),
		session.WithSkipUpdateConfig(s.skipSessionUpdateConfig),
		session.WithProtocol(s.sessionProtocol),
		session.WithComponentsRegistry(s.componentsRegistry),
		session.WithDataDir(s.dataDir),
		session.WithDBInMemory(s.dbInMemory),
		session.WithExperimentalHealthValidation(s.gpudInstance.ExperimentalHealthValidation),
		session.WithNvidiaInstance(s.gpudInstance.NVMLInstance),
		session.WithMetricsStore(metricsStore),
		session.WithSavePluginSpecsFunc(func(ctx context.Context, specs pkgcustomplugins.Specs) (bool, error) {
			return s.savePluginSpecs(specs)
		}),
		session.WithFaultInjector(s.faultInjector),
		session.WithDB(s.dbRW, s.dbRO),
	)
	if err != nil {
		log.Logger.Errorw("error creating session", "error", err)
		return false
	}
	if s.session != nil {
		s.session.Stop()
	}
	s.session = next
	return true
}

// Session token rotations use the runtime DB. In memory mode or with a
// separate state file, standalone login commits to a different database.
func (s *Server) usesLoginState() bool {
	if s.dbInMemory {
		return false
	}
	loginPath := lepconfig.StateFilePath(s.dataDir)
	if s.stateFile == loginPath {
		return true
	}
	runtimeFile, err := stdos.Stat(s.stateFile)
	if err != nil {
		return false
	}
	loginFile, err := stdos.Stat(loginPath)
	return err == nil && stdos.SameFile(runtimeFile, loginFile)
}

func WriteToken(token string, fifoFile string) error {
	var info stdos.FileInfo
	var err error
	for i := 0; i < 10; i++ {
		if info, err = stdos.Lstat(fifoFile); stdos.IsNotExist(err) {
			time.Sleep(1 * time.Second)
			continue
		} else if err != nil {
			return fmt.Errorf("failed to stat fifo file: %w", err)
		}
		break
	}
	if err != nil {
		return errors.New("server not ready")
	}
	return writeTokenToFIFO(token, fifoFile, info, false)
}

// TryWriteToken notifies a foreground daemon through an existing private FIFO.
// Only the caller or root may own the pipe that receives the session token.
func TryWriteToken(token, fifoFile string) error {
	info, err := stdos.Lstat(fifoFile)
	if err != nil {
		return err
	}
	return writeTokenToFIFO(token, fifoFile, info, true)
}

func writeTokenToFIFO(token, fifoFile string, info stdos.FileInfo, private bool) error {
	if info.Mode()&stdos.ModeNamedPipe == 0 {
		return errors.New("token path is not a FIFO")
	}

	f, err := stdos.OpenFile(fifoFile, stdos.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("failed to open fifo file: %w", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			log.Logger.Errorf("failed to close token fifo: %v", err)
		}
	}()

	info, err = f.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat open token pipe: %w", err)
	}
	if info.Mode()&stdos.ModeNamedPipe == 0 {
		return errors.New("token path is not a FIFO")
	}
	if private {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (stat.Uid != 0 && int64(stat.Uid) != int64(stdos.Geteuid())) || info.Mode().Perm()&0077 != 0 {
			return errors.New("token FIFO must be private and owned by the daemon user or root")
		}
	}
	if err := f.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return fmt.Errorf("failed to set token write deadline: %w", err)
	}
	_, err = f.Write([]byte(token))
	if err != nil {
		return fmt.Errorf("failed to write token: %w", err)
	}
	return nil
}

func doCompact(ctx context.Context, db *sql.DB, compactPeriod time.Duration) {
	if compactPeriod <= 0 {
		log.Logger.Debugw("compact period is not set, skipping compacting")
		return
	}

	ticker := time.NewTicker(compactPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ticker.Reset(compactPeriod)
		}

		start := time.Now()
		err := sqlite.Compact(ctx, db)
		pkgmetricsrecorder.RecordSQLiteVacuum(time.Since(start).Seconds())

		if err != nil {
			log.Logger.Errorw("failed to compact state database", "error", err)
		}
	}
}

func (s *Server) startListener(config *lepconfig.Config) {
	log.Logger.Infow("gpud started serving", "address", s.httpServer.Addr, "pluginSpecFile", config.PluginSpecsFile)

	if err := s.httpServer.ServeTLS(s.listener, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Logger.Warnw("gpud serve failed", "address", s.httpServer.Addr, "error", err)
		s.Stop()
		stdos.Exit(1)
	}
}

func updateFromVersionFile(ctx context.Context, autoExitCode int, versionFile string) {
	if autoExitCode == -1 || versionFile == "" {
		log.Logger.Infow("auto update is disabled, skipping version file check", "autoExitCode", autoExitCode, "versionFile", versionFile)
		return
	}

	log.Logger.Infow("auto update is enabled, checking version file", "autoExitCode", autoExitCode, "versionFile", versionFile)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}

		if err := pkgupdate.UpdateTargetVersion(versionFile, autoExitCode); err != nil {
			log.Logger.Errorw("failed to update from version file", "error", err)
		}
	}
}
