// Package grpc implements the daemon side of the Switchboard contract over a Unix
// domain socket (R1). It wraps the sandbox.Manager and the option manifest, and
// exposes Serve to bind the socket.
package grpc

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"time"

	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/agent"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/escapehatch"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/kit"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/mcp"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/orchestrator"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/portforward"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/sandbox"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/sbxkit"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/secret"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/terminal"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/worker"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Server implements pb.SwitchboardServer.
type Server struct {
	pb.UnimplementedSwitchboardServer

	mgr           *sandbox.Manager
	hostID        string
	hostname      string
	daemonVersion string
	sbxVersion    string
	workspaceRoot string
	pidFile       string
	manifest      *pb.OptionManifest
	hub           *agent.Hub
	agents        *agent.Registry
	terms         *terminal.Registry
	kits          *kit.Materializer
	escapeHatch   *escapehatch.Service
	services      *portforward.Supervisor
	// mcpAvail is the host's runtime baseline + MCP gateway availability probed
	// at startup (feature 008); advertised in DaemonInfo and checked by every
	// gateway/kit RPC that depends on it.
	mcpAvail mcp.Availability
	// mcp is this daemon's MCP gateway manager (feature 008). MAY be nil (the
	// gateway RPCs then report FAILED_PRECONDITION and launches attach nothing).
	mcp *mcp.Manager
	// secrets is this daemon's `sbx secret` manager (feature 008, FR-104). MAY be
	// nil (the secret RPCs then report FAILED_PRECONDITION).
	secrets *secret.Manager
	// worker is the worker side every daemon runs for its own sandboxes
	// (feature 009, research R1/R3); orchestrator is the orchestrator side this
	// daemon hosts. Either MAY be nil: the corresponding RPCs then answer
	// UNAVAILABLE "orchestrator support not configured".
	worker       *worker.Service
	orchestrator *orchestrator.Service

	// reconcile throttles the registry-vs-runtime check ListSandboxes runs (SWI-13).
	reconcile reconcileGate

	grpc *grpc.Server
}

// Config wires a Server.
type Config struct {
	Manager       *sandbox.Manager
	HostID        string
	DaemonVersion string
	SbxVersion    string
	WorkspaceRoot string
	// KitRoot is where client-authored kits are materialized for `sbx --kit`
	// (feature 004).
	KitRoot string
	// PidFile is cleared before the daemon re-execs during UpdateDaemon so the
	// re-exec'd `serve` is not blocked by its own (still-live) pid entry.
	PidFile string
	// Manifest is the host's full sbx option surface (FR-014). MAY be nil when
	// introspection was unavailable, in which case launch-time validation is a
	// no-op and the editor renders no options.
	Manifest *pb.OptionManifest
	// Hub fans out live events + buffers notifications (US4). When set, manager
	// changes are published to it. Agents is the per-sandbox PTY registry.
	Hub    *agent.Hub
	Agents *agent.Registry
	// EscapeHatch owns escape-hatch run lifecycle + observability (feature 005). MAY
	// be nil (the RPCs then report unimplemented and no runs are cancelled on stop).
	EscapeHatch *escapehatch.Service
	// Services owns the port-forwarding service lifecycle (feature 006). MAY be nil
	// (the RPCs then report unimplemented and no services are stopped on teardown).
	Services *portforward.Supervisor
	// McpAvailability is the startup probe of the host's sandbox CLI: version,
	// runtime baseline (sbxkit.MinSbxVersion) and whether `sbx mcp` is usable
	// (feature 008, FR-079/FR-096).
	McpAvailability mcp.Availability
	// Mcp is the gateway manager; nil disables the gateway RPCs (FR-079).
	Mcp *mcp.Manager
	// Secrets is the `sbx secret` manager; nil disables the secret RPCs (FR-104).
	Secrets *secret.Manager
	// Worker is the worker-side service (feature 009); nil disables the five
	// worker-side RPCs. Orchestrator is the orchestrator-side service this
	// daemon hosts; nil disables the nineteen orchestrator-side RPCs.
	Worker       *worker.Service
	Orchestrator *orchestrator.Service
	// Debug, when true, logs every RPC action and error to stderr (serve --debug).
	Debug bool
}

// NewServer constructs a Server.
func NewServer(cfg Config) *Server {
	hn, _ := os.Hostname()
	sbxVersion := cfg.SbxVersion
	if sbxVersion == "" && cfg.Manifest != nil {
		sbxVersion = cfg.Manifest.GetSbxVersion()
	}
	s := &Server{
		mgr:           cfg.Manager,
		hostID:        cfg.HostID,
		hostname:      hn,
		daemonVersion: cfg.DaemonVersion,
		sbxVersion:    sbxVersion,
		workspaceRoot: cfg.WorkspaceRoot,
		pidFile:       cfg.PidFile,
		manifest:      cfg.Manifest,
		hub:           cfg.Hub,
		agents:        cfg.Agents,
		kits:          &kit.Materializer{Root: cfg.KitRoot},
		escapeHatch:   cfg.EscapeHatch,
		services:      cfg.Services,
		mcpAvail:      cfg.McpAvailability,
		mcp:           cfg.Mcp,
		secrets:       cfg.Secrets,
		worker:        cfg.Worker,
		orchestrator:  cfg.Orchestrator,
	}
	// Persistent terminal sessions (feature 003): one Broadcaster per sandbox,
	// created on first attach from the agent PTY, kept alive across client detach.
	if cfg.Agents != nil {
		s.terms = terminal.NewRegistry(
			func(sandboxID string) (terminal.PTY, error) {
				return s.agents.Session(sandboxID, s.agentSpecFor(sandboxID))
			},
			0,
			func(sandboxID string) { s.publishTerminalCounts(sandboxID) },
		)
		// SWI-17 (research R2): the step path creates a broadcaster only over a
		// live agent, and a worker's broadcaster keeps the agent screen.
		s.terms.SetExisting(func(sandboxID string) (terminal.PTY, error) {
			return s.agents.Existing(sandboxID)
		})
		if cfg.Manager != nil {
			s.terms.SetScreenFor(func(sandboxID string) bool {
				sb, err := cfg.Manager.Get(sandboxID)
				return err == nil && sb.GetController() != nil
			})
		}
	}
	// Publish manager sandbox-changes onto the event hub (US4 live updates), and
	// end a sandbox's terminal session when it leaves the running state (FR-006).
	if cfg.Manager != nil {
		cfg.Manager.SetOnChange(func(sb *pb.Sandbox) {
			if sb.GetState() != pb.SandboxState_SANDBOX_STATE_RUNNING {
				// Closing the broadcaster kills the shared agent PTY (FR-006). The
				// agent registry must drop its cached session too, otherwise the
				// next attach after a restart is handed the dead PTY and the client
				// sees an immediate EOF instead of a fresh terminal.
				if s.terms != nil {
					s.terms.Close(sb.GetId())
				}
				if s.agents != nil {
					// The agent can outlive its exec client: closing a live one on
					// CREATING or ERROR (the container may still be up) leaves the
					// sandbox unknown until a probe says (SWI-17, research R14).
					if s.agents.Live(sb.GetId()) && (sb.GetState() == pb.SandboxState_SANDBOX_STATE_CREATING || sb.GetState() == pb.SandboxState_SANDBOX_STATE_ERROR) {
						cfg.Manager.MarkAgentUnknown(sb.GetId())
					}
					s.agents.Close(sb.GetId())
					// A confirmed stop or destroy leaves no agent running: its
					// hook tokens are retired (SWI-17, research R13/R14). Not on
					// CREATING or ERROR, which may leave the container up.
					switch sb.GetState() {
					case pb.SandboxState_SANDBOX_STATE_STOPPED:
						s.agents.RetireTokens(sb.GetId(), false)
					case pb.SandboxState_SANDBOX_STATE_DESTROYING:
						s.agents.RetireTokens(sb.GetId(), true)
					}
				}
				// Cancel any in-flight escape-hatch runs for this sandbox — a stop /
				// destroy / refresh must leave no orphaned host process (FR-041).
				if s.escapeHatch != nil {
					s.escapeHatch.Cancel(sb.GetId())
				}
				// Same for port-forwarded services (feature 006, FR-048): every one
				// of this sandbox's services stops, releasing its ports, so a stop or
				// destroy never leaves an orphan holding a port. Only STOPPED and
				// DESTROYING mean the container is down; CREATING (a kit being
				// attached) and ERROR leave it up, so its services are signalled.
				if s.services != nil {
					down := sb.GetState() == pb.SandboxState_SANDBOX_STATE_STOPPED || sb.GetState() == pb.SandboxState_SANDBOX_STATE_DESTROYING
					s.services.StopAll(sb.GetId(), down)
				}
			}
			if cfg.Hub != nil {
				cfg.Hub.PublishSandbox(s.withTerminalCounts(sb))
			}
		})
		cfg.Manager.SetStopDrain(s.drainForStop)
	}
	var opts []grpc.ServerOption
	if cfg.Debug {
		dbg := log.New(os.Stderr, "sxbd debug ", log.LstdFlags|log.Lmsgprefix)
		unary, stream := newDebugInterceptors(dbg.Printf)
		opts = append(opts, grpc.ChainUnaryInterceptor(unary), grpc.ChainStreamInterceptor(stream))
	}
	s.grpc = grpc.NewServer(opts...)
	pb.RegisterSwitchboardServer(s.grpc, s)
	return s
}

// drainForStop is a stop's best-effort drain of the sandbox's exec clients
// before `sbx stop` (SWI-17, research R14), run under its runtime lock: `sbx
// exec` starts a stopped sandbox in place and a client reaches the runtime
// with unbounded lag, so the agent's client and the still-starting services'
// are quieted first. TERM to all (the agent session is closed with closing
// set: no EXITED, no probe), one wait of at most wait for the agent client,
// then KILL to all; the terminal goes last. Waiting happens outside every
// registry lock (CloseForStop has released them; onExit takes the agent
// registry's). RUNNING services are left alone. Anything still pending after
// the bound is logged and abandoned. It reports whether a live agent was
// closed.
func (s *Server) drainForStop(sb *pb.Sandbox, wait time.Duration) bool {
	id := sb.GetId()
	var done <-chan struct{}
	finish := func() {}
	if s.agents != nil {
		done, finish = s.agents.CloseForStop(id)
	}
	var groups []portforward.Group
	if s.services != nil {
		groups = s.services.InterruptStarting(id)
	}
	if done != nil || len(groups) > 0 {
		t := time.NewTimer(wait)
		select {
		case <-done: // nil (no agent): waits out the bound for the groups
		case <-t.C:
			if done != nil {
				log.Printf("[warn] stop %s: agent client still running after %s; killing it", id, wait)
			}
		}
		t.Stop()
	}
	finish()
	if s.services != nil {
		s.services.KillGroups(groups)
	}
	if s.terms != nil {
		s.terms.Close(id)
	}
	return done != nil
}

// Terminals exposes the persistent terminal registry (feature 009: the worker
// side ensures a PTY is drained before delivering a prompt).
func (s *Server) Terminals() *terminal.Registry { return s.terms }

// SetWorker wires the worker side after construction (it needs the terminal
// registry this server owns).
func (s *Server) SetWorker(w *worker.Service) { s.worker = w }

// Serve binds a Unix socket at socketPath and serves until ctx is cancelled. Any
// stale socket file is removed first; the parent dir is created if needed.
func (s *Server) Serve(ctx context.Context, socketPath string) error {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return err
	}
	if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale socket: %w", err)
	}
	lis, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", socketPath, err)
	}

	go func() {
		<-ctx.Done()
		s.grpc.GracefulStop()
		_ = os.Remove(socketPath)
	}()

	return s.grpc.Serve(lis)
}

// ServeListener serves on an existing listener (used by tests with an in-process
// socket and by `dial-stdio`/pipe transports).
func (s *Server) ServeListener(lis net.Listener) error { return s.grpc.Serve(lis) }

// Stop gracefully stops the gRPC server.
func (s *Server) Stop() { s.grpc.GracefulStop() }

// GetDaemonInfo returns identity/capability metadata (FR-006).
func (s *Server) GetDaemonInfo(_ context.Context, _ *pb.GetDaemonInfoRequest) (*pb.DaemonInfo, error) {
	return &pb.DaemonInfo{
		HostId:        s.hostID,
		Hostname:      s.hostname,
		DaemonVersion: s.daemonVersion,
		SbxVersion:    s.sbxVersion,
		WorkspaceRoot: s.workspaceRoot,
		// feature 008 (FR-096 / FR-079)
		SbxMinVersion:       sbxkit.MinSbxVersion,
		RuntimeBaselineMet:  s.mcpAvail.BaselineMet,
		McpGatewayAvailable: s.mcpAvail.Available,
		McpGatewayReason:    s.mcpAvail.Reason,
		// SWI-18 (FR-318a); SWI-21 (research R15)
		Capabilities: []string{orchestrator.CapabilityLanes, orchestrator.CapabilitySteps, CapabilityMcpEdit, CapabilityReplaceDetached, orchestrator.CapabilityModelID},
	}, nil
}

// ListSandboxes returns every sandbox known to this daemon (FR-017), each
// enriched with its live terminal-attachment count (feature 003, FR-008).
func (s *Server) ListSandboxes(ctx context.Context, _ *pb.ListSandboxesRequest) (*pb.ListSandboxesResponse, error) {
	s.reconcileSandboxes(ctx)
	all, err := s.mgr.List()
	if err != nil {
		return nil, err
	}
	for i, sb := range all {
		all[i] = s.withTerminalCounts(sb)
	}
	return &pb.ListSandboxesResponse{Sandboxes: all}, nil
}

// withTerminalCounts returns a copy of sb with attached_terminals/external_attached
// filled from the live terminal registry (feature 003). The stored proto is never
// mutated. Returns sb unchanged when no terminal registry is configured.
func (s *Server) withTerminalCounts(sb *pb.Sandbox) *pb.Sandbox {
	if s.terms == nil || sb == nil {
		return sb
	}
	n, ext := s.terms.Counts(sb.GetId())
	out := proto.Clone(sb).(*pb.Sandbox)
	out.AttachedTerminals = int32(n)
	out.ExternalAttached = ext
	return out
}

// publishTerminalCounts republishes a sandbox with refreshed attachment counts so
// the list page reflects attach/detach within one refresh (FR-008, SC-005).
func (s *Server) publishTerminalCounts(sandboxID string) {
	if s.hub == nil || s.mgr == nil {
		return
	}
	sb, err := s.mgr.Get(sandboxID)
	if err != nil || sb == nil {
		return
	}
	s.hub.PublishSandbox(s.withTerminalCounts(sb))
}
