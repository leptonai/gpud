package imex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/leptonai/gpud/api/v1"
	"github.com/leptonai/gpud/components"
	"github.com/leptonai/gpud/pkg/config/common"
)

const Name = "accelerator-nvidia-imex"

type component struct {
	ctx      context.Context
	cancel   context.CancelFunc
	config   common.IMEXConfig
	required bool
	run      func(context.Context, []string) (string, error)
	checkMu  sync.Mutex
	mu       sync.RWMutex
	last     *result
}

func New(instance *components.GPUdInstance) (components.Component, error) {
	ctx, cancel := context.WithCancel(instance.RootCtx)
	c := &component{ctx: ctx, cancel: cancel, config: instance.NVIDIAToolOverwrites.IMEX, run: runCommand}
	if c.config.Required != nil {
		c.required = *c.config.Required
	}
	if len(c.config.Command) == 0 {
		c.config.Command = []string{"nvidia-imex-ctl"}
	}
	if len(c.config.ServiceCommand) == 0 {
		c.config.ServiceCommand = []string{"systemctl", "is-active", "nvidia-imex"}
	}
	if c.config.ConfigFile == "" {
		c.config.ConfigFile = "/etc/nvidia-imex/config.cfg"
	}
	return c, nil
}
func (*component) Name() string        { return Name }
func (*component) Tags() []string      { return []string{"accelerator", "gpu", "nvidia", Name} }
func (c *component) IsSupported() bool { return c.required }
func (c *component) Start() error {
	go func() {
		for {
			c.Check()
			// Avoid every tray querying the whole domain simultaneously.
			timer := time.NewTimer(2*time.Minute + time.Duration(rand.IntN(30))*time.Second)
			select {
			case <-c.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return nil
}
func (c *component) Close() error                                          { c.cancel(); return nil }
func (*component) Events(context.Context, time.Time) (apiv1.Events, error) { return nil, nil }
func (c *component) LastHealthStates() apiv1.HealthStates {
	c.mu.RLock()
	r := c.last
	c.mu.RUnlock()
	return r.HealthStates()
}

func (c *component) Check() components.CheckResult {
	c.checkMu.Lock()
	defer c.checkMu.Unlock()
	r := &result{state: apiv1.HealthState{Time: metav1.Now(), Component: Name, Name: Name, Health: apiv1.HealthStateTypeHealthy, Evaluation: apiv1.Evaluated(), FaultScope: apiv1.FaultScopeIMEXDomain}}
	defer func() { c.mu.Lock(); c.last = r; c.mu.Unlock() }()
	if !c.required {
		r.state.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedUnsupported)
		r.state.Reason = "IMEX is not required by this deployment"
		return r
	}
	ctx, cancel := context.WithTimeout(c.ctx, 20*time.Second)
	defer cancel()
	service, serviceErr := c.run(ctx, c.config.ServiceCommand)
	args := append(append([]string{}, c.config.Command...), "-c", c.config.ConfigFile, "-N")
	output, err := c.run(ctx, args)
	if err == nil {
		r.snapshot, err = ParseSnapshot(output)
	}
	if err != nil {
		r.state.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedCollection)
		r.state.Health = apiv1.HealthStateTypeDegraded
		r.state.Reason = "IMEX connectivity evidence unavailable"
		r.state.Error = err.Error()
	}
	var failures, transitions []string
	// A missing command service does not prove the daemon has stopped.
	if serviceErr != nil && (strings.TrimSpace(service) == "inactive" || strings.TrimSpace(service) == "failed") {
		failures = append(failures, "local IMEX daemon is "+strings.TrimSpace(service))
	}
	if s := r.snapshot; s != nil {
		// NVIDIA DCGM documents the IMEX daemon lifecycle in DCGM_FI_IMEX_DAEMON_STATUS.
		recordDaemon := func(label, daemon string) {
			reason := label + " reports " + daemon
			switch daemon {
			case "READY":
			case "INITIALIZING", "STARTING_AUTH_SERVER", "WAITING_FOR_PEERS", "WAITING_FOR_RECOVERY", "INIT_GPU":
				transitions = append(transitions, reason)
			case "SHUTTING_DOWN":
				failures = append(failures, reason)
			default:
				r.state.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedPartial)
			}
		}
		recordDaemon("local IMEX daemon", s.Daemon)
		peerAddresses := make(map[int]string, len(s.Peers))
		for _, p := range s.Peers {
			recordDaemon(fmt.Sprintf("peer %d (%s) daemon", p.NodeID, p.Address), p.Daemon)
			peerAddresses[p.NodeID] = p.Address
		}
		for observer, row := range s.Matrix {
			for peer, status := range row {
				if status == "connected" {
					continue
				}
				if status == "unavailable" || observer == peer {
					r.state.Evaluation = apiv1.NotEvaluated(apiv1.NotEvaluatedPartial)
					continue
				}
				reason := fmt.Sprintf("observer %d to peer %d: %s", observer, peer, status)
				if observer == s.NodeID {
					reason = fmt.Sprintf("peer %d (%s): %s", peer, peerAddresses[peer], status)
				}
				if status == "authenticating" {
					transitions = append(transitions, reason)
				} else {
					failures = append(failures, reason)
				}
			}
		}
		// Retain remote-only failures too; never infer a physical culprit here.
		// The CLI synthesizes DOWN/DEGRADED when observers are unreachable.
		if s.DomainState != "UP" && *r.state.Evaluated && len(failures) == 0 && len(transitions) == 0 {
			failures = append(failures, "IMEX domain reports "+s.DomainState)
		}
		if len(c.config.ExpectedAddresses) > 0 {
			observed := map[string]bool{s.localAddress: true}
			for _, p := range s.Peers {
				observed[p.Address] = true
			}
			if len(observed) != len(c.config.ExpectedAddresses) {
				failures = append(failures, "IMEX domain membership count differs from inventory")
			}
			for _, address := range c.config.ExpectedAddresses {
				if !observed[address] {
					failures = append(failures, "configured peer missing: "+address)
				}
			}
		}
	}
	if len(failures) > 0 {
		sort.Strings(failures)
		r.state.Health = apiv1.HealthStateTypeUnhealthy
		r.state.Reason = strings.Join(failures, "; ")
		r.state.SuggestedActions = &apiv1.SuggestedActions{RepairActions: []apiv1.RepairActionType{apiv1.RepairActionTypeCheckSharedFabric}}
	} else if r.state.NotEvaluatedReason == apiv1.NotEvaluatedPartial {
		r.state.Health = apiv1.HealthStateTypeDegraded
		r.state.Reason = "IMEX connectivity evidence incomplete; see daemon and path observations"
	} else if len(transitions) > 0 {
		sort.Strings(transitions)
		r.state.Health = apiv1.HealthStateTypeDegraded
		r.state.Reason = strings.Join(transitions, "; ")
	} else if err == nil {
		r.state.Reason = "IMEX daemon ready and all configured peers connected"
	}
	return r
}

type result struct {
	state    apiv1.HealthState
	snapshot *Snapshot
}

func (*result) ComponentName() string { return Name }
func (r *result) String() string      { return r.Summary() }
func (r *result) Summary() string {
	if r == nil {
		return "no data yet"
	}
	return r.state.Reason
}
func (r *result) HealthStateType() apiv1.HealthStateType {
	if r == nil {
		return apiv1.HealthStateTypeHealthy
	}
	return r.state.Health
}
func (r *result) HealthStates() apiv1.HealthStates {
	if r == nil {
		return apiv1.HealthStates{{Component: Name, Name: Name, Health: apiv1.HealthStateTypeHealthy, Reason: "no data yet", Evaluation: apiv1.NotEvaluated(apiv1.NotEvaluatedNoData)}}
	}
	s := r.state
	if r.snapshot != nil {
		b, _ := json.Marshal(r.snapshot)
		s.ExtraInfo = map[string]string{"imex": string(b)}
	}
	return apiv1.HealthStates{s}
}

type boundedOutput struct{ buffer bytes.Buffer }

func (b *boundedOutput) String() string { return b.buffer.String() }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if b.buffer.Len()+len(p) > 2<<20 {
		return 0, fmt.Errorf("IMEX output exceeds 2 MiB")
	}
	return b.buffer.Write(p)
}
func runCommand(ctx context.Context, args []string) (string, error) {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var output boundedOutput
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	return output.String(), err
}
