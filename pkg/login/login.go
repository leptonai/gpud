// SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package login

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"

	apiv1 "github.com/leptonai/gpud/api/v1"
	cmdcommon "github.com/leptonai/gpud/cmd/common"
	"github.com/leptonai/gpud/pkg/config"
	configcommon "github.com/leptonai/gpud/pkg/config/common"
	"github.com/leptonai/gpud/pkg/log"
	pkgmachineinfo "github.com/leptonai/gpud/pkg/machine-info"
	pkgmetadata "github.com/leptonai/gpud/pkg/metadata"
	nvidianvml "github.com/leptonai/gpud/pkg/nvidia/nvml"
	"github.com/leptonai/gpud/pkg/server"
	sessionstates "github.com/leptonai/gpud/pkg/session/states"
	"github.com/leptonai/gpud/pkg/sqlite"
	"github.com/leptonai/gpud/pkg/systemd"
)

// ErrEmptyToken reports a login attempt without a registration token.
var ErrEmptyToken = errors.New("token is empty")

// LoginConfig contains the configuration for the login operation.
//
//nolint:revive // Kept for CLI/package API stability.
type LoginConfig struct {
	Token     string
	Endpoint  string
	MachineID string // optional: can be empty
	NodeGroup string // optional

	// MachineIDOverwrite, when true, allows an explicitly-supplied MachineID that
	// differs from the locally-persisted one to replace it. The next login
	// checks in using the supplied MachineID and replaces the persisted identity
	// and session token after registration succeeds. Health/system
	// state (reboot history, events) in other tables is preserved.
	//
	// When false (the default), a differing MachineID is rejected with an error
	// instead of silently retargeting the node. This is the safe default for
	// host/systemd installs; the container/DaemonSet pattern sets it true so a
	// node re-enrolled with a new machine object checks in automatically.
	MachineIDOverwrite bool

	// RefreshSessionToken, when true, forces a fresh login on every start even
	// when a machine ID is already persisted -- instead of taking the "skip login"
	// fast path and reusing the persisted session token.
	//
	// The control plane looks up the current workspace-scoped session token on
	// every successful login, so re-login persists the token currently served by
	// the control plane. Re-login requires the caller-provided registration token,
	// which GPUd does not persist. Keep this false outside BYOK deployments that
	// inject a valid registration token on every start.
	RefreshSessionToken bool

	// StartingServer skips the live token handoff. The caller already owns the
	// listening socket and will load these credentials from persistent state.
	StartingServer bool

	DataDir string

	// GPUCount is the number of GPUs to be reported to the control plane.
	// If not specified, the control plane will use the detected number of GPUs.
	GPUCount string

	// NodeLabels contains Kubernetes label key/value pairs to attach during login.
	// Keys without the managed "user.node.lepton.ai/" prefix are normalized before validation and sending.
	// Nil means "leave labels unchanged"; an empty but non-nil map means "clear labels".
	NodeLabels map[string]string

	PublicIP  string // optional: overrides detected public IP
	PrivateIP string // optional: overrides detected private IP

	// InstanceID overrides the provider instance ID only for login and skips its discovery.
	InstanceID string

	// RecoveryTokenFile holds a rotating pod-bound token for proofless existing-machine login.
	RecoveryTokenFile string

	// Region overrides the login region and skips provider-region IMDS and DERP lookup.
	Region     string
	Containerd configcommon.ContainerdConfig
}

// reconcileMachineID decides whether login should reuse the stored identity.
// A requested replacement registers without the previous proof. The previous
// login stays usable until the replacement is accepted and committed.
func reconcileMachineID(prevMachineID, requestedMachineID string, overwrite bool) (string, error) {
	if prevMachineID == "" || requestedMachineID == "" || requestedMachineID == prevMachineID {
		return prevMachineID, nil
	}

	if !overwrite {
		return prevMachineID, fmt.Errorf(
			"persisted machine ID %q differs from requested machine ID %q; "+
				"pass --machine-id-overwrite to discard the persisted login identity and "+
				"check in with the requested machine (use this only if you intend to change the machine identity)",
			prevMachineID, requestedMachineID,
		)
	}

	log.Logger.Warnw("registering a replacement machine identity",
		"persistedMachineID", prevMachineID, "requestedMachineID", requestedMachineID)
	return "", nil
}

// Login performs the login operation with the control plane.
// This function extracts the core login logic from the original login command.
//
// It handles the following scenarios based on the Login API Specification:
//
// Success:
// - HTTP 200 OK: Returns Machine ID and Session Token.
//
// Failures:
// - Validation Errors (HTTP 400):
//   - Invalid JSON: "cannot parse json, ..."
//   - Missing Machine Info: "machine info cannot be nil"
//   - Missing Token: "token is required"
//   - Missing ID/NodeGroup: "must specify a machine id or a node group id"
//
// - Token Validation Errors:
//   - Invalid Token (HTTP 401): "invalid token"
//   - Token Validation Failed (HTTP 500): "failed to validate token"
//
// - Machine/Node Group Validation Errors:
//   - Machine Not Found (HTTP 404): "machine not found"
//   - Node Group Mismatch (HTTP 400): "node group does not match"
//   - Node Group Not Found (HTTP 404): "node group <name> not found"
//   - Forbidden Access (HTTP 403): "only allowed to check in machines your owned"
//   - Forbidden Node Group (HTTP 403): "node group is not owned by the workspace"
//
// - Internal Server Errors (HTTP 500):
//   - Session Token Error: "failed to find session token"
//   - Machine Retrieval Error: "failed to get machine"
//   - Update Status Error: "failed to update machine info"
//   - Node Group Error: "failed to find node group"
//   - ID Generation Error: "failed to generate id"
//   - Machine Creation Error: "failed to add machine"
//   - Login Finalization Error: "failed to login, please try again"
func Login(ctx context.Context, cfg LoginConfig) error {
	if cfg.Token == "" {
		return ErrEmptyToken
	}

	normalizedNodeLabels, err := normalizeNodeLabels(cfg.NodeLabels)
	if err != nil {
		return fmt.Errorf("invalid node labels: %w", err)
	}
	cfg.NodeLabels = normalizedNodeLabels

	desiredNodeLabelsJSON, err := canonicalNodeLabels(cfg.NodeLabels)
	if err != nil {
		return fmt.Errorf("invalid node labels: %w", err)
	}

	dataDir, err := config.ResolveDataDir(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("failed to resolve data dir: %w", err)
	}

	log.Logger.Debugw("getting state file")
	stateFile := config.StateFilePath(dataDir)
	log.Logger.Debugw("successfully got state file")

	log.Logger.Debugw("opening state file for writing")
	dbRW, err := sqlite.Open(stateFile)
	if err != nil {
		return fmt.Errorf("failed to open state file: %w", err)
	}
	defer func() {
		_ = dbRW.Close()
	}()
	log.Logger.Debugw("successfully opened state file for writing")

	log.Logger.Debugw("opening state file for reading")
	dbRO, err := sqlite.Open(stateFile, sqlite.WithReadOnly(true))
	if err != nil {
		return fmt.Errorf("failed to open state file: %w", err)
	}
	defer func() {
		_ = dbRO.Close()
	}()
	log.Logger.Debugw("successfully opened state file for reading")

	// in case the table has not been created
	log.Logger.Debugw("creating metadata table")
	if err := pkgmetadata.CreateTableMetadata(ctx, dbRW); err != nil {
		return fmt.Errorf("failed to create metadata table: %w", err)
	}
	log.Logger.Debugw("successfully created metadata table")

	log.Logger.Debugw("creating session states table")
	if err := sessionstates.CreateTable(ctx, dbRW); err != nil {
		return fmt.Errorf("failed to create session states table: %w", err)
	}
	log.Logger.Debugw("successfully created session states table")

	log.Logger.Debugw("reading machine ID")
	stored, err := pkgmetadata.ReadSessionCredentials(ctx, dbRO)
	if err != nil {
		return err
	}
	log.Logger.Debugw("successfully read machine ID")

	// Reconcile an explicitly-supplied machine ID against the persisted one
	// before deciding whether to skip login. See reconcileMachineID for the
	// container/DaemonSet rationale.
	prevMachineID, err := reconcileMachineID(stored.MachineID, cfg.MachineID, cfg.MachineIDOverwrite)
	if err != nil {
		return err
	}

	var machineProof string
	if prevMachineID != "" {
		shouldRefreshLogin, err := shouldRefreshLoginForNodeLabels(ctx, dbRO, desiredNodeLabelsJSON, cfg.NodeLabels != nil)
		if err != nil {
			return fmt.Errorf("failed to read previous node labels: %w", err)
		}
		refresh := shouldRefreshLogin || cfg.RefreshSessionToken
		machineProof = stored.MachineProof
		needsRecovery := cfg.RecoveryTokenFile != "" && machineProof == ""
		if stored.Complete() && !refresh && !needsRecovery {
			fmt.Printf("machine ID %s already assigned (skipping login)\n", prevMachineID)
			return nil
		}

		// reconcileMachineID has already matched the persisted identity.
		cfg.MachineID = prevMachineID
		log.Logger.Infow("re-running login for already-assigned machine",
			"machineID", prevMachineID,
			"nodeLabelsChanged", shouldRefreshLogin,
			"refreshSessionToken", cfg.RefreshSessionToken,
			"needsRecovery", needsRecovery,
		)
	}

	if prevMachineID != "" && cfg.NodeGroup == "" {
		// Existing machines relogin by machine ID; node group is only needed for new-machine login.
		log.Logger.Debugw("using existing machine login path", "machineID", cfg.MachineID)
	}

	if prevMachineID != "" && cfg.NodeLabels != nil {
		log.Logger.Debugw("node labels configured for relogin", "machineID", cfg.MachineID, "nodeLabels", cfg.NodeLabels)
	}

	log.Logger.Debugw("creating nvml instance")
	nvmlInstance, err := nvidianvml.New()
	if err != nil {
		return fmt.Errorf("failed to create nvml instance: %w", err)
	}
	log.Logger.Debugw("successfully created nvml instance")
	defer func() {
		log.Logger.Debugw("shutting down nvml instance")
		if err := nvmlInstance.Shutdown(); err != nil {
			log.Logger.Debugw("failed to shutdown nvml instance", "error", err)
		} else {
			log.Logger.Debugw("successfully shut down nvml instance")
		}
	}()

	// previous/existing machine ID is not found (can be empty)
	// if specified, the control plane will validate the machine ID
	// otherwise, the control plane will assign a new machine ID
	loginCreatedAt := time.Now()
	log.Logger.Debugw("creating login request")
	createRequest := pkgmachineinfo.CreateLoginRequestWithOverrides
	if !cfg.Containerd.IsZero() {
		createRequest = func(token, machineID, nodeGroup, gpuCount, region, instanceID string, instance nvidianvml.Instance) (*apiv1.LoginRequest, error) {
			return pkgmachineinfo.CreateLoginRequestWithContainerd(token, machineID, nodeGroup, gpuCount, region, instanceID, instance, cfg.Containerd)
		}
	}
	req, err := createRequest(cfg.Token, cfg.MachineID, cfg.NodeGroup, cfg.GPUCount, cfg.Region, cfg.InstanceID, nvmlInstance)
	if err != nil {
		return fmt.Errorf("failed to create login request: %w", err)
	}
	req.NodeLabels = cfg.NodeLabels
	log.Logger.Debugw("successfully created login request", "duration", time.Since(loginCreatedAt))

	if cfg.PublicIP != "" { // overwrite if not empty
		req.Network.PublicIP = cfg.PublicIP
	}

	if cfg.PrivateIP != "" { // overwrite if not empty
		req.Network.PrivateIP = cfg.PrivateIP
	}

	// machine ID has not been assigned yet
	// thus request one and blocks until the login request is processed
	loginSentAt := time.Now()
	log.Logger.Debugw("sending login request")
	loginResp, err := sendLoginRequest(ctx, cfg.Endpoint, *req, machineProof, cfg.RecoveryTokenFile)
	if err != nil {
		log.Logger.Debugw("failed to login", "error", err)
		if loginResp != nil {
			es := ""
			errorMessage := loginResp.Message
			if errorMessage == "" {
				// nolint:staticcheck // SA1019 This field is used for compatibility with older versions.
				errorMessage = loginResp.Error
			}
			if errorMessage != "" {
				es = fmt.Sprintf(", error: %s", errorMessage)
			}
			statusCode := loginResp.Code
			if statusCode == "" {
				// nolint:staticcheck // SA1019 This field is used for compatibility with older versions.
				statusCode = loginResp.Status
			}
			if statusCode == "" && errorMessage == "" {
				// Gateways may return JSON with no login error fields. Preserve the
				// safe HTTP-status error instead of emitting an empty reason.
				return fmt.Errorf("failed to login: %w", err)
			}
			return fmt.Errorf("failed to login (reason: %s%s)", statusCode, es)
		}
		return err
	}
	if loginResp.Token == "" {
		return errors.New("login response contains an empty session token")
	}
	log.Logger.Debugw("successfully sent login request", "duration", time.Since(loginSentAt))

	// A live daemon can reload credentials as soon as login commits. Publish
	// the token, endpoint, machine identity and proof in one transaction.
	values := map[string]string{
		pkgmetadata.MetadataKeyLoginID:                  uuid.NewString(),
		pkgmetadata.MetadataKeyEndpoint:                 cfg.Endpoint,
		pkgmetadata.MetadataKeyMachineID:                loginResp.MachineID,
		pkgmetadata.MetadataKeyToken:                    loginResp.Token,
		pkgmetadata.MetadataKeyPublicIP:                 req.Network.PublicIP,
		pkgmetadata.MetadataKeyPrivateIP:                req.Network.PrivateIP,
		pkgmetadata.MetadataKeyControlPlaneLoginSuccess: fmt.Sprint(time.Now().Unix()),
	}
	if loginResp.MachineProof != "" {
		values[pkgmetadata.MetadataKeyMachineProof] = loginResp.MachineProof
	}
	if cfg.NodeLabels != nil {
		values[pkgmetadata.MetadataKeyLastSentNodeLabels] = desiredNodeLabelsJSON
	}
	if err := pkgmetadata.SetMachineMetadata(ctx, dbRW, stored.MachineID, values); err != nil {
		return fmt.Errorf("failed to persist login: %w", err)
	}

	if !cfg.StartingServer {
		notifyRunningServer(loginResp.Token, config.FifoFilePath(dataDir))
	}

	if len(loginResp.ValidationResults) > 0 {
		fmt.Printf("validation results:\n")
		invalids := 0
		for _, result := range loginResp.ValidationResults {
			if result.Valid {
				continue // only print invalid results
			}
			invalids++
			fmt.Printf("%s %s: %s (%s)\n", cmdcommon.WarningSign, result.Name, result.Reason, result.Suggestion)
		}
		if invalids > 0 {
			fmt.Printf("please fix the above issues and try again\n")
		} else {
			fmt.Printf("all checks passed\n")
		}
	}

	fmt.Printf("%s successfully logged in and assigned machine id %s\n", cmdcommon.CheckMark, loginResp.MachineID)
	return nil
}

func shouldRefreshLoginForNodeLabels(ctx context.Context, dbRO *sql.DB, desiredNodeLabelsJSON string, nodeLabelsConfigured bool) (bool, error) {
	if !nodeLabelsConfigured {
		return false, nil
	}

	prevNodeLabelsJSON, err := pkgmetadata.ReadMetadata(ctx, dbRO, pkgmetadata.MetadataKeyLastSentNodeLabels)
	if err != nil {
		return false, err
	}

	return prevNodeLabelsJSON != desiredNodeLabelsJSON, nil
}

func notifyRunningServer(token, path string) {
	var err error
	if serverRunning() {
		// Allow an active service time to create its FIFO during startup.
		err = server.WriteToken(token, path)
	} else {
		err = server.TryWriteToken(token, path)
	}
	if err != nil && !os.IsNotExist(err) {
		log.Logger.Debugw("could not notify daemon of login", "error", err)
	}
}

func serverRunning() bool {
	if systemd.SystemctlExists() {
		log.Logger.Debugw("checking if gpud.service is active")
		active, err := systemd.IsActive("gpud.service")
		if err != nil {
			log.Logger.Debugw("failed to check if gpud.service is active", "error", err)
			return false
		}
		log.Logger.Debugw("successfully checked if gpud.service is active", "active", active)

		if active {
			return true
		}
	}
	return false
}
