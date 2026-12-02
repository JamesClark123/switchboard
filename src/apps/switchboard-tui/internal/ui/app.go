// Package ui is the Bubble Tea client. It presents a sandbox list and the
// launch/config/hosts/groups/notification flows driving the local daemon. The
// daemon is reached through the Daemon interface so the UI is testable with a
// fake (teatest). Rendering is built on Charm's bubbles (list, textinput,
// textarea, spinner, help), lipgloss (styling), and huh (forms).
package ui

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/help"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/list"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/jamesclark123/switchboard/apps/switchboard-tui/internal/client"
	"github.com/jamesclark123/switchboard/apps/switchboard-tui/internal/editor"
	"github.com/jamesclark123/switchboard/apps/switchboard-tui/internal/forward"
	"github.com/jamesclark123/switchboard/apps/switchboard-tui/internal/notify"
	"github.com/jamesclark123/switchboard/apps/switchboard-tui/internal/store"
	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
)

// Daemon is the subset of daemon operations the UI needs. *client.Conn
// implements it; tests inject a fake.
type Daemon interface {
	HostID() string
	List(ctx context.Context) ([]*pb.Sandbox, error)
	Launch(ctx context.Context, req *pb.LaunchSandboxRequest, onUpdate func(client.LaunchUpdate)) (*pb.Sandbox, *pb.ResourceReport, error)
	Stop(ctx context.Context, id string) (*pb.Sandbox, error)
	Restart(ctx context.Context, id string) (*pb.Sandbox, error)
	Destroy(ctx context.Context, id string) (bool, error)
	Rename(ctx context.Context, id, name string) (*pb.Sandbox, error)
	// Refresh re-seeds a sandbox's workspace from its recorded sources and
	// restarts it (feature 004, FR-030). DESTRUCTIVE — gate it behind a
	// confirmation.
	Refresh(ctx context.Context, id string, onUpdate func(client.LaunchUpdate)) (*pb.Sandbox, error)
	// AddKit attaches a kit to an existing sandbox (`sbx kit add`, FR-033); sbx
	// restarts it to apply. ValidateKit checks a kit against the host sbx (FR-034).
	AddKit(ctx context.Context, id string, ref *pb.KitRef, onUpdate func(client.LaunchUpdate)) (*pb.Sandbox, error)
	ValidateKit(ctx context.Context, spec *pb.KitSpec) (*pb.ValidateKitResponse, error)
	// SetTag sets/clears a sandbox's mutable purpose tag (US5, FR-021..024).
	SetTag(ctx context.Context, id, tag string) (*pb.Sandbox, error)
	// AttachTerminal attaches to a sandbox's persistent session, streaming
	// snapshot + live PTY bytes into sink (US2, feature 003).
	AttachTerminal(ctx context.Context, sandboxID string, kind client.AttachKind, cols, rows uint32, sink io.Writer) (client.TermSession, error)
	// AttachTerminalReplacing attaches in place with AttachInfo.replace_orphan:
	// `t` → Replace on an agent detached by a daemon restart (SWI-17, R14).
	AttachTerminalReplacing(ctx context.Context, sandboxID string, cols, rows uint32, sink io.Writer) (client.TermSession, error)
	// ReplaceDetachedAgents is the bulk Replace (SWI-25 A1, `R` on the Workers
	// view): the daemon stops each named sandbox's detached agent and starts a
	// fresh one, reporting an outcome per sandbox.
	ReplaceDetachedAgents(ctx context.Context, sandboxIDs []string) ([]*pb.ReplaceDetachedAgentResponse_Outcome, error)
	ListSources(ctx context.Context, root string, reposOnly bool) ([]*pb.SourceRef, error)
	OptionManifest(ctx context.Context) (*pb.OptionManifest, error)
	// US4: agent prompting + live event subscription.
	PromptAgent(ctx context.Context, id, prompt string) error
	Subscribe(ctx context.Context, replay bool) (client.EventStream, error)
	AckNotifications(ctx context.Context, ids []string) error
	// Escape hatch (feature 005): approve/deny a pending run (FR-039) and list the
	// session's runs for review (FR-042).
	DecideEscapeHatchRun(ctx context.Context, runID string, approved bool) (pb.EscapeHatchRunStatus, error)
	ListEscapeHatchRuns(ctx context.Context, sandboxID string) ([]*pb.EscapeHatchRun, error)
	// Port forwarding (feature 006): the declared service set for a sandbox, and
	// the developer-driven start/stop of one service by name (FR-045).
	ListServices(ctx context.Context, sandboxID string) ([]*pb.SandboxService, error)
	StartService(ctx context.Context, sandboxID, name string) (*pb.ServiceInstance, error)
	StopService(ctx context.Context, sandboxID, name string) (*pb.ServiceInstance, error)
	// US5: VS Code open target.
	VSCodeTarget(ctx context.Context, id string) (*pb.VSCodeTarget, error)
	// Distribution/self-update: the daemon's advertised version, and a request
	// to self-update it to a target release (empty = latest).
	DaemonVersion() string
	UpdateDaemon(ctx context.Context, target string, onProgress func(stage, message string)) error
	// WorkspaceRoot is the daemon's controlled folder on ITS host (FR-006); the
	// launch browser uses it as the starting directory when targeting a remote
	// host, whose filesystem the client cannot read directly.
	WorkspaceRoot() string
	// Feature 008: the host's sandbox CLI version, the daemon's declared runtime
	// baseline and whether the host meets it (FR-096), and whether the MCP
	// gateway can be managed there with the reason when not (FR-079).
	SbxVersion() string
	SbxMinVersion() string
	RuntimeBaselineMet() bool
	McpGateway() (available bool, reason string)
	// HasCapability reports a capability the daemon advertised at handshake
	// (SWI-18: "lanes" gates the lane UI, FR-318a).
	HasCapability(name string) bool
	// MCP gateway (feature 008, FR-072..FR-100): the host's registrations with
	// switchboard's marks; register/remove/authorize; marks and attach mode.
	ListMcpServers(ctx context.Context) ([]*pb.McpServer, *pb.McpGatewaySettings, error)
	// ListMcpGateway is the whole list response, with the pending replaces (SWI-21).
	ListMcpGateway(ctx context.Context) (*pb.ListMcpServersResponse, error)
	AddMcpServer(ctx context.Context, req *pb.AddMcpServerRequest) (*pb.McpServer, error)
	RemoveMcpServer(ctx context.Context, name string) ([]string, error)
	// AuthorizeMcpServer takes one-time scopes or no scope (SWI-21 FR-418);
	// neither keeps the recorded defaults.
	AuthorizeMcpServer(ctx context.Context, name string, scopes []string, noScope bool, onUpdate func(client.McpAuthUpdate)) (pb.McpAuthState, error)
	// SWI-21 (only with the "mcp-edit" capability): the edit form's definition
	// read, the one-call save, the pending replace's cancel and the FR-413
	// removal. Refusals are *client.SaveRefusal.
	GetMcpServerDefinition(ctx context.Context, name string, forAdd bool) (*pb.McpDefinitionView, error)
	SaveMcpServer(ctx context.Context, req *pb.SaveMcpServerRequest) (*pb.McpSaveOutcome, error)
	CancelMcpPendingReplace(ctx context.Context, name string, revision uint64) (*pb.CancelMcpPendingReplaceResponse, error)
	RemoveMcpServerSecrets(ctx context.Context, name string, secrets []string) (*pb.RemoveMcpServerSecretsResponse, error)
	// CompleteMcpAuthCallback replays a pasted browser redirect on the daemon's host
	// (paste-back fallback for a remote authorization).
	CompleteMcpAuthCallback(ctx context.Context, name, callbackURL string) error
	SetMcpServerDefault(ctx context.Context, name string, on bool) (*pb.McpServer, error)
	SetMcpAttachMode(ctx context.Context, mode pb.McpAttachMode) (*pb.McpGatewaySettings, error)
	// Attaches a registered server to an existing sandbox on this daemon (FR-102).
	AttachMcpServer(ctx context.Context, sandboxID, name string) (*pb.Sandbox, error)
	// Detaches a server from an existing sandbox on this daemon (SWI-3); it stays registered.
	DetachMcpServer(ctx context.Context, sandboxID, name string) (*pb.Sandbox, error)
	// Secrets (feature 008, FR-104): the host's `sbx secret` store, managed per daemon.
	SecretsAvailable() (available bool, reason string)
	ListSecrets(ctx context.Context) ([]*pb.Secret, error)
	SetSecret(ctx context.Context, req *pb.SetSecretRequest) (*pb.Secret, error)
	RemoveSecret(ctx context.Context, req *pb.RemoveSecretRequest) error
	// Edit sandbox sources (feature 007): add folders to an existing sandbox in
	// place (streaming, with the launch-style low-resource override round-trip)
	// and remove seeded folders (DESTRUCTIVE — gate it behind a confirmation).
	AddSources(ctx context.Context, id string, sources []*pb.SourceRef, override bool, onUpdate func(client.LaunchUpdate)) (*pb.Sandbox, *pb.ResourceReport, error)
	RemoveSources(ctx context.Context, id string, paths []string) (*pb.Sandbox, error)
	// Orchestrator (feature 009, FR-105..FR-157): the nineteen orchestrator-side
	// calls act on the daemon hosting the orchestrator; DetachController is the
	// one worker-side call the TUI makes directly, on the sandbox's own daemon,
	// when the orchestrator is unreachable (FR-112).
	ListOrchestrators(ctx context.Context) ([]*pb.OrchestratorSummary, error)
	GetOrchestrator(ctx context.Context, id string) (*pb.OrchestratorDetail, error)
	CreateOrchestrator(ctx context.Context, name string) (*pb.Orchestrator, error)
	RenameOrchestrator(ctx context.Context, id, name string) (*pb.Orchestrator, error)
	RemoveOrchestrator(ctx context.Context, id string) (*pb.RemoveOrchestratorResponse, error)
	SetOrchestratorHosts(ctx context.Context, id string, hosts []*pb.OrchestratorHost) (*pb.Orchestrator, error)
	GetWorkerBundle(ctx context.Context, id, hostID string, laneIDs []string) (*pb.WorkerBundle, error)
	AttachWorker(ctx context.Context, id, hostID, sandboxID string, laneIDs []string) (*pb.WorkerView, error)
	DetachWorker(ctx context.Context, id, sandboxID string, guard *pb.LaneGuardConfirm) error
	DetachController(ctx context.Context, sandboxID, orchestratorID string, force bool) (*pb.Sandbox, error)
	MarkWorkerFree(ctx context.Context, id, sandboxID string, failed bool, note string) (*pb.Run, error)
	SetWorkerPaused(ctx context.Context, id, sandboxID string, paused bool) (*pb.WorkerView, error)
	PutAction(ctx context.Context, id string, a *pb.Action, guard *pb.LaneGuardConfirm) (*pb.Action, error)
	DeleteAction(ctx context.Context, id, name string) ([]string, error)
	PutTimedEvent(ctx context.Context, id string, ev *pb.TimedEvent) (*pb.TimedEvent, error)
	DeleteTimedEvent(ctx context.Context, id, eventID string) error
	// FireTimedEvent enqueues one run of a timed event now, as that event (SWI-4).
	FireTimedEvent(ctx context.Context, id, eventID string) (*pb.Run, error)
	CallAction(ctx context.Context, id, action string, args map[string]string) (*pb.Run, error)
	ListRuns(ctx context.Context, id string) (*pb.ListRunsResponse, error)
	GetRun(ctx context.Context, id, runID string) (*pb.Run, error)
	CancelRun(ctx context.Context, id, runID string) (*pb.Run, error)
	// ResolveRunStep retries, skips or fails a run's halted step (SWI-17, FR-222).
	ResolveRunStep(ctx context.Context, id, runID string, step int32, res pb.StepResolution) (*pb.Run, error)
	RebuildReasoningSandbox(ctx context.Context, id string, setup *pb.ReasoningSetup, onUpdate func(client.LaunchUpdate)) (*pb.Sandbox, error)
	// Lanes (SWI-18): only against a daemon with the "lanes" capability.
	PutLane(ctx context.Context, id, laneID, name, description string) (*pb.Lane, error)
	DeleteLane(ctx context.Context, id, laneID string, guard *pb.LaneGuardConfirm) (*pb.LaneChangeImpact, error)
	SetWorkerLanes(ctx context.Context, req *pb.SetWorkerLanesRequest) (*pb.WorkerView, error)
	SetLaneMembers(ctx context.Context, req *pb.SetLaneMembersRequest) (*pb.Lane, error)
	CheckLaneChange(ctx context.Context, req *pb.CheckLaneChangeRequest) (*pb.LaneChangeImpact, error)
	DismissDroppedWorkerTags(ctx context.Context, id string) (*pb.Orchestrator, error)
}

type screen int

const (
	screenList screen = iota
	screenLaunch
	screenConfirm
	screenRename
	screenTag
	screenTerminal
	screenConfigEditor
	screenConfigPicker
	screenKitPicker
	screenKitEditor
	screenHosts
	screenNotifications
	screenGroups
	screenUpdate
	screenApproval
	screenRuns
	screenServices
	screenSources
	screenSandboxMcp
	screenOpLog
	screenDaemons
	screenMcp
	screenSecrets
	screenSettings
	// feature 009: the per-orchestrator detail (Workers, Reasoning, Hosts since
	// feature 010), opened from Daemons › <daemon> › Orchestrators.
	screenOrchDetail
	// the `o` attach picker over the sandbox list (orchestrator_attach.go)
	screenAttachPick
	screenDetachedPick // SWI-25 A2: the start-up notice's orchestrator picker
	// feature 010: the Jobs screen, third in the shift+←/→ cycle (jobs.go), and a
	// daemon's Orchestrators section under the Daemons screen
	// (daemon_orchestrators.go).
	screenJobs
	screenDaemonOrchs
)

// Model is the root Bubble Tea model.
type Model struct {
	daemon   Daemon
	srcRoot  string
	sbxBin   string // host sandbox CLI used to open a sandbox's interactive terminal
	terminal string // external terminal command prefix for the popout terminal (T)

	screen    screen
	sandboxes []*pb.Sandbox
	list      list.Model
	status    string
	err       error
	width     int
	height    int

	// group tab bar on the sandbox list: "All Sandboxes", one per connected
	// remote daemon, and one per user-defined group. Switched with ←/→.
	tabs       []sandboxTab
	tabIndex   int
	hostAgg    []client.HostSandboxes // per-host sandboxes across connected hosts
	userGroups []store.Group
	// showOrchTab keeps the Orchestrator Sandboxes tab in the bar (feature 009,
	// FR-115) until another tab is chosen.
	showOrchTab bool

	// loading feedback on the sandbox list while awaiting the daemon: busy maps a
	// sandbox id to the in-flight verb (its row shows a spinner); listLoading is a
	// list-wide refresh in flight (a spinner shows above the list).
	busy        map[string]string
	listLoading bool

	// launching holds optimistic placeholders for launches still copying/booting,
	// keyed by a client-generated temp id. They render as CREATING rows (allRows
	// appends them) and are kept separate from sandboxes/hostAgg so a list reload
	// never wipes them. launchSeq stamps a stable order onto concurrent launches.
	launching map[string]*launchInFlight
	// rebuilds are the in-flight reasoning-sandbox rebuilds by orchestrator id
	// (feature 009, FR-146).
	rebuilds  map[string]*reasoningRebuild
	launchSeq int

	// shared chrome components.
	keys    keyMap
	help    help.Model
	spinner spinner.Model

	// launch wizard state (launch.go)
	launch launchState
	// rename input; renameInitial is the trimmed name it opened with, for the
	// unsaved-changes guard (SWI-9).
	rename        textinput.Model
	renameID      string
	renameHost    string
	renameInitial string

	// US5: tag editor (mirrors rename).
	tagInput   textinput.Model
	tagID      string
	tagHost    string
	tagInitial string

	// confirm backs the modal yes/no gate in front of destructive actions
	// (feature 004); valid only while screen == screenConfirm.
	confirm confirmState

	// Agent kits (feature 004): the client-side store plus the picker/editor state.
	kits      *store.KitStore
	kitPicker kitPickerState
	kitEditor kitEditorState

	// US2/US3: in-place persistent terminal view + tracking of external terminals.
	term    termState
	termSeq uint64                  // numbers in-place attaches; only the latest may open (SWI-14)
	extTerm map[string]*extTerminal // extTermKey(host, sandbox id) -> spawned external terminal

	// US2: saved configurations + sbx option manifest.
	configs *store.ConfigStore
	editor  editorState
	picker  pickerState

	// US3: multi-host over SSH.
	manager    *client.Manager
	hostStore  *store.HostStore
	activeHost string
	hosts      hostsState

	// US4: notifications + live event stream. sub is the active daemon's stream;
	// feature 009 (research R13) subscribes to EVERY connected host: subs maps a
	// host entry id to its open stream, subscribed marks hosts with a
	// subscription in flight or open, and inboxHosts remembers which host entry
	// a notification came from so it is acked on the originating daemon.
	notifier   notify.Notifier
	inbox      []*pb.NotificationEvent
	inboxHosts map[string]string
	notifyList list.Model
	unread     int
	sub        client.EventStream
	subs       map[string]client.EventStream
	subscribed map[string]bool
	subErr     error

	// US5: groups. SWI-24: the editor launcher and the override variables
	// (editor ID -> raw value) the `v` key uses.
	groupStore *store.GroupStore
	groups     groupsState
	launcher   editor.Launcher
	editorBins map[string]string

	// --- SWI-24: the status line's hold and the size check (status.go) ---
	// vFail is the last `v` failure or refusal (error style while shown);
	// vHold a message held through an in-place attach; termFail the attach,
	// terminal or daemon-drop message a release joins instead of replacing;
	// sizeKey what the size check last read; formHeights the last height
	// applied to each open huh form (huh has no getter).
	vFail       vFailState
	vHold       vHoldState
	termFail    string
	sizeKey     sizeKey
	formHeights formHeights

	// self-update: the running client version, the latest release seen, a
	// dismissable banner when an update is available, the in-flight update
	// screen state, and a flag telling main to re-exec the new sxb on exit.
	clientVersion string
	latestVersion string
	updateBanner  string
	update        updateState
	reexec        bool

	// Escape hatch (feature 005): the approval modal state, the run-review screen
	// state, and the set of runs currently awaiting approval (for row badges).
	approval    approvalState
	runsView    runsState
	pendingRuns map[string]*pb.EscapeHatchRun // runID -> pending-approval run

	// --- feature 006: port forwarding ---
	servicesView servicesState
	// serviceInstances is the live view of every service instance this client knows
	// about, keyed by instance id. It backs the sandbox-list running indicator and
	// the per-sandbox screen, and is fed by Event.service_instance.
	serviceInstances map[string]*pb.ServiceInstance
	// forwards owns the listeners on THIS machine (research R1). The client is the
	// sole allocator of those ports.
	forwards *forward.Manager

	// --- feature 007: edit sandbox sources ---
	// sourcesView backs the `S` overlay; sourceAdds tracks in-flight adds by
	// sandbox id so the row (and the overlay) can badge live copy progress while
	// the sandbox itself stays RUNNING/STOPPED (FR-054/FR-055).
	sourcesView sourcesState
	sourceAdds  map[string]*sourceAddInFlight

	// --- feature 008 (FR-102): per-sandbox MCP servers ---
	// sandboxMcpView backs the `M` overlay.
	sandboxMcpView sandboxMcpState
	// sandboxMcpOps are the attach/detach calls in flight, by sandbox id. Kept on
	// the model (a shared map) rather than on the overlay so closing and reopening
	// the overlay mid-call still shows it busy.
	sandboxMcpOps map[string]sandboxMcpOp

	// sbx output: the lines the daemon streams while a launch, kit attach,
	// refresh or source add runs, kept per sandbox for the `l` overlay. It is the
	// only place a kit's install-command output survives (see oplog.go).
	opLogs      map[string]*opLog
	lastOpLogID string
	opLogView   opLogState

	// --- feature 008: daemon screen, MCP gateway view, settings, startup sign-in ---
	daemons daemonsState
	mcpView mcpState
	// secretsView backs the daemon screen's Secrets option (FR-104).
	secretsView   secretsState
	settingsStore *store.SettingsStore
	prefs         store.Settings
	settingsView  settingsState
	signIn        signInState

	// --- feature 009: the orchestrator rows and the open detail ---
	orch       orchState
	orchDetail orchDetailState
	// bulkReplace is the Workers view's bulk Replace in flight (n == 0: none),
	// on the model so it outlives the detail it was sent from (SWI-25 A1).
	bulkReplace bulkReplaceFlight
	// orchFires are the Enqueue now calls in flight, by orchestrator (target key) ->
	// the call's token. On the model (a shared map) so the guard holds across every
	// tab and surface, and across leaving and re-entering the screen (research R9).
	orchFires map[string]uint64
	// opCalls are the op-form calls in flight, by opCallKey -> the call's token:
	// a form left mid-save and opened again cannot send the same call twice.
	opCalls map[string]uint64
	attach  attachState
	// detachedPick is the orchestrator picker a start-up "agents detached"
	// notice opens (SWI-25 A2, detached_review.go).
	detachedPick detachedPickState
	// markFreeFromList is set while the mark-free dialog was opened from the
	// sandbox list (it returns there instead of the detail).
	markFreeFromList bool
	// laneSaves numbers every lane form save, model-wide: a panel is rebuilt
	// when its dialog or detail reopens, so its own count would restart.
	laneSaves int

	// --- feature 010: the Jobs screen and Daemons › Orchestrators ---
	jobs        jobsState
	daemonOrchs daemonOrchsState

	// --- SWI-9: the unsaved-changes dialog, a layer over a changed surface ---
	unsaved unsavedState
	// --- SWI-9: the enlarged view of a form's multi-line field ---
	enlarge enlargeState
	// pendingOverrides are low-resource add confirms waiting to open (R7 C2).
	pendingOverrides []parkedOverride

	quitting bool
}

// New constructs the root model. srcRoot is the directory whose children are
// offered as launch sources.
func New(daemon Daemon, srcRoot string) Model {
	ti := textinput.New()
	ti.Prompt = "› "
	ti.PromptStyle = selectedStyle
	ti.Cursor.Style = cursorBarStyle

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(colAccent)

	tagTi := textinput.New()
	tagTi.Prompt = "› "
	tagTi.PromptStyle = selectedStyle
	tagTi.Cursor.Style = cursorBarStyle
	tagTi.CharLimit = 64 // matches the daemon's tag cap (research.md R6)

	m := Model{
		daemon:   daemon,
		srcRoot:  srcRoot,
		screen:   screenList,
		notifier: notify.NoopNotifier{},
		keys:     newKeyMap(),
		help:     newHelp(),
		spinner:  sp,
		rename:   ti,
		tagInput: tagTi,
		extTerm:  map[string]*extTerminal{},
		width:    80,
		height:   24,
		busy:     map[string]string{},
		// feature 006: the client owns every listener on this machine.
		serviceInstances: map[string]*pb.ServiceInstance{},
		forwards:         forward.NewManager(),
		sandboxMcpOps:    map[string]sandboxMcpOp{},
		orchFires:        map[string]uint64{},
		opCalls:          map[string]uint64{},
		launching:        map[string]*launchInFlight{},
		sourceAdds:       map[string]*sourceAddInFlight{},
		opLogs:           map[string]*opLog{},
		prefs:            store.DefaultSettings(),
		settingsView:     settingsState{notSaved: map[string]bool{}},
		listLoading:      true, // the first list load is in flight until it arrives
		inboxHosts:       map[string]string{},
		subs:             map[string]client.EventStream{},
		subscribed:       map[string]bool{},
	}
	m.help.Width = m.width
	m.list = newSandboxList(m.bodyWidth(), m.mainListHeight())
	return m
}

// WithNotifier attaches the OS desktop notifier (US4). Returns the updated model.
func (m Model) WithNotifier(n notify.Notifier) Model {
	m.notifier = n
	return m
}

// WithSbx sets the host sandbox CLI used to open a sandbox's interactive agent
// terminal (`t` on the list). Defaults to "sbx" when empty.
func (m Model) WithSbx(bin string) Model {
	m.sbxBin = bin
	return m
}

// WithVersion records the running client's build version so the TUI can detect
// a newer release and warn about client/daemon version skew.
func (m Model) WithVersion(v string) Model {
	m.clientVersion = v
	return m
}

// ShouldReexec reports whether main should replace the process with the freshly
// installed sxb binary after the TUI exits (set by a completed self-update).
func (m Model) ShouldReexec() bool { return m.reexec }

// WithTerminal sets the external terminal command prefix used by the popout
// terminal (`T` on the list). Empty disables the popout with a hint.
func (m Model) WithTerminal(cmd string) Model {
	m.terminal = cmd
	return m
}

// WithGroups attaches the group store (US5).
func (m Model) WithGroups(gs *store.GroupStore) Model {
	m.groupStore = gs
	return m
}

// WithEditor attaches the editor launcher and the override variables' raw
// values by editor ID (SWI-24, FR-502), so `v` can open a sandbox's workspace
// folder in the editor chosen on the settings screen.
func (m Model) WithEditor(l editor.Launcher, bins map[string]string) Model {
	m.launcher = l
	m.editorBins = bins
	return m
}

// WithKits attaches the client-side agent-kit store (feature 004). Kits are owned
// client-side, so one kit is usable against every connected host.
func (m Model) WithKits(ks *store.KitStore) Model {
	m.kits = ks
	return m
}

// WithConfigs attaches a client-side configuration store, enabling the config
// editor and the launch-from-saved-config flow (US2). Returns the updated model.
func (m Model) WithConfigs(cs *store.ConfigStore) Model {
	m.configs = cs
	return m
}

// WithHosts attaches the multi-host connection manager, known-host store, and the
// id of the initially-active host (US3). Returns the updated model.
func (m Model) WithHosts(mgr *client.Manager, hs *store.HostStore, activeHost string) Model {
	m.manager = mgr
	m.hostStore = hs
	m.activeHost = activeHost
	return m
}

// --- messages ---

type sandboxesMsg []*pb.Sandbox
type statusMsg string
type errMsg struct{ err error }
type manifestMsg struct{ manifest *pb.OptionManifest }
type configsMsg []*store.Configuration
type hostsMsg []client.HostSandboxes
type subOpenedMsg struct {
	hostID string // host entry id the stream belongs to ("" = the active daemon)
	stream client.EventStream
}
type eventMsg struct {
	hostID string // host entry id the event arrived from ("" = the active daemon)
	ev     *pb.Event
}
type eventErrMsg struct {
	hostID string
	err    error
}
type groupsMsg []store.Group

// browseMsg carries one directory listing fetched from a REMOTE target host's
// daemon for the launch source browser (the local host is browsed synchronously).
type browseMsg struct {
	host    string
	dir     string
	entries []fsEntry
	err     string
}
type listDataMsg struct {
	hosts  []client.HostSandboxes
	groups []store.Group
}

// launchProgressMsg carries one streamed progress frame for the launch identified
// by its optimistic placeholder id.
type launchProgressMsg struct {
	id     string
	update client.LaunchUpdate
}
type launchResultMsg struct {
	id      string
	sb      *pb.Sandbox
	blocked *pb.ResourceReport
	err     error
}

func (e errMsg) Error() string { return e.err.Error() }

// --- commands ---

func ctxTimeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 60*time.Second)
}

func (m Model) refreshCmd() tea.Cmd {
	d := m.daemon
	return func() tea.Msg {
		ctx, cancel := ctxTimeout()
		defer cancel()
		list, err := d.List(ctx)
		if err != nil {
			return errMsg{err}
		}
		return sandboxesMsg(list)
	}
}

func (m Model) stopCmd(d Daemon, id string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := ctxTimeout()
		defer cancel()
		if _, err := d.Stop(ctx, id); err != nil {
			return errMsg{err}
		}
		return statusMsg("stopped " + short(id))
	}
}

func (m Model) restartCmd(d Daemon, id string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := ctxTimeout()
		defer cancel()
		if _, err := d.Restart(ctx, id); err != nil {
			return errMsg{err}
		}
		return statusMsg("restarted " + short(id))
	}
}

func (m Model) destroyCmd(d Daemon, id string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := ctxTimeout()
		defer cancel()
		if _, err := d.Destroy(ctx, id); err != nil {
			return errMsg{err}
		}
		return statusMsg("destroyed " + short(id))
	}
}

func (m Model) renameCmd(d Daemon, id, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := ctxTimeout()
		defer cancel()
		if _, err := d.Rename(ctx, id, name); err != nil {
			return errMsg{err}
		}
		return statusMsg("renamed " + short(id))
	}
}

// listDataCmd loads the data backing the group tab bar: the per-host sandbox
// aggregate (for remote-daemon tabs) and the user-defined groups.
func (m Model) listDataCmd() tea.Cmd {
	mgr := m.manager
	gs := m.groupStore
	if mgr == nil && gs == nil {
		return nil
	}
	return func() tea.Msg {
		var hosts []client.HostSandboxes
		if mgr != nil {
			ctx, cancel := ctxTimeout()
			defer cancel()
			hosts = mgr.AggregateSandboxes(ctx)
		}
		var groups []store.Group
		if gs != nil {
			groups, _ = gs.List()
		}
		return listDataMsg{hosts: hosts, groups: groups}
	}
}

// reloadCmd refreshes the active daemon's list and, when multi-host or grouping
// is available, the tab-bar data too.
func (m Model) reloadCmd() tea.Cmd {
	if c := m.listDataCmd(); c != nil {
		return tea.Batch(m.refreshCmd(), c)
	}
	return m.refreshCmd()
}

// Init kicks off the first sandbox list load, opens the event subscription,
// loads the tab-bar data, runs the first release check (and arms the periodic
// one), and starts the shared spinner.
func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.refreshCmd(), m.subscribeCmd(), m.listDataCmd(), checkUpdateCmd(), scheduleUpdateCheck(), m.spinner.Tick}
	// Feature 008: sign into saved remote hosts as the TUI starts (FR-087).
	if m.prefs.AutoConnectHosts && m.manager != nil {
		cmds = append(cmds, signInKickoffCmd())
	}
	return tea.Batch(cmds...)
}

// Update routes messages by screen.
// Update handles one message, then reconciles the guard's layers with whatever
// surface the message left open (SWI-9: the lifetime invariant), opens a
// parked confirm or follow-up, releases a held `v` message and resizes the
// active surface to the status line (SWI-24), in that order: the two open…
// steps can set the status, and the size check must see the final one.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.handleMsg(msg)
	if nm, ok := next.(Model); ok {
		nm.reconcileGuardLayers()
		nm, ocmd := nm.openParkedOverride(msg)
		nm, fcmd := nm.openDeferredMcpFollowups(msg)
		nm.releaseHeld()
		scmd := nm.checkSizes()
		return nm, tea.Batch(cmd, ocmd, fcmd, scmd)
	}
	return next, cmd
}

func (m Model) handleMsg(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.help.Width = msg.Width
		m.list.SetSize(m.bodyWidth(), m.mainListHeight())
		if m.screen == screenTerminal {
			m.resizeTerminal()
		}
		m.fitRunResults()
		if m.enlarge.open {
			m.enlarge.resize(m.width, m.height)
		}
		m.resizeEditorInput()
		return m, nil

	case editorOutcomeMsg:
		return m.handleEditorOutcome(msg)
	case vHoldLimitMsg:
		return m.handleVHoldLimit(msg)
	case editorExitMsg:
		return m.handleEditorExit(msg)

	case termOpenedMsg:
		return m.handleTermOpened(msg)
	case termUpdateMsg:
		// New PTY output arrived; re-render and keep listening while attached.
		if m.screen == screenTerminal && m.term.session != nil {
			return m, m.waitTermUpdateCmd()
		}
		return m, nil
	case termClosedMsg:
		return m.handleTermClosed(msg)
	case replaceOrphanMsg:
		return m.startReplaceOrphan(msg)
	case orphanReplacedMsg:
		return m.handleOrphanReplaced(msg)
	case extTermClosedMsg:
		// The external terminal window was closed; forget it so a later `T` opens
		// a fresh one rather than treating the dead process as still attached. Match
		// on the exact process so a terminal reopened for the same sandbox survives.
		if et, ok := m.extTerm[msg.key]; ok && et.proc == msg.proc {
			delete(m.extTerm, msg.key)
		}
		return m, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		// Re-render the list so spinners advance each frame (item strings are
		// static, so they must be rebuilt to animate): both busy-action rows and
		// any row whose agent is currently working.
		if m.screen == screenList && m.list.FilterState() != list.Filtering && (len(m.busy) > 0 || len(m.launching) > 0 || len(m.sourceAdds) > 0 || m.anyAgentWorking()) {
			m.refreshListItems()
		}
		return m, cmd

	case sandboxesMsg:
		m.sandboxes = []*pb.Sandbox(msg)
		if m.manager == nil {
			// Single-host: this list is the whole truth (its errors arrive as errMsg).
			m.sandboxGone(func(id, _ string) bool { return !hasSandbox(m.sandboxes, id) })
		}
		m.listLoading = false
		m.rebuildTabs()
		m.refreshListItems()
		return m, nil

	case listDataMsg:
		m.hostAgg = msg.hosts
		// A connected host that listed without error and lacks the sandbox has
		// removed it; a failed or disconnected host proves nothing.
		m.sandboxGone(func(id, host string) bool {
			for _, row := range msg.hosts {
				if row.Host.Entry.ID == host {
					return row.Host.State == client.HostConnected && row.Host.Err == nil && row.Err == nil && !hasSandbox(row.Sandboxes, id)
				}
			}
			return false
		})
		m.userGroups = msg.groups
		m.listLoading = false
		m.rebuildTabs()
		m.refreshListItems()
		sync := m.jobsSyncHosts()
		return m, tea.Batch(m.subscribeHostsCmd(msg.hosts), sync)

	case statusMsg:
		m.status = string(msg)
		m.err = nil
		// The action finished; clear its per-row spinner and show the list-wide
		// spinner while the follow-up refresh is in flight.
		m.busy = map[string]string{}
		m.listLoading = true
		m.refreshListItems()
		return m, m.reloadCmd()

	case errMsg:
		m.err = msg.err
		m.status = "error: " + msg.err.Error()
		m.busy = map[string]string{}
		m.listLoading = false
		m.refreshListItems()
		return m, nil

	case manifestMsg:
		return m.applyManifest(msg.manifest)

	case configsMsg:
		return m.applyConfigs(msg)

	case kitsMsg:
		return m.applyKits(msg)

	case kitValidatedMsg:
		return m.applyKitValidation(msg)

	case runsLoadedMsg:
		return m.applyRuns(msg)

	case servicesLoadedMsg:
		return m.applyServices(msg)

	case servicesRefreshMsg:
		if m.screen != screenServices || m.servicesView.sandboxID != msg.sandboxID {
			return m, nil
		}
		return m, m.listServicesCmd(m.daemonForHost(m.servicesView.host), msg.sandboxID)

	case orchRowsMsg:
		return m.applyOrchRows(msg)
	case orchDetailMsg:
		return m.applyOrchDetail(msg)
	case orchFireStartMsg:
		return m.startOrchFire(msg)
	case orchHintExpiredMsg:
		if op := m.opState(msg.sink); op.hintKey == msg.orch && op.status == msg.text {
			op.status = ""
		}
		return m, nil
	case jobsHostMsg:
		return m.applyJobsHost(msg)
	case orchGoneMsg:
		m.closeOrchGuard(msg.host, msg.id)
		return m, nil
	case jobsOrchMsg:
		return m.applyJobsOrch(msg)
	case orchDoneMsg:
		return m.applyOrchDone(msg)
	case detachedReplacedMsg:
		return m.applyDetachedReplaced(msg)
	case reasoningRebuildMsg:
		return m.startReasoningRebuild(msg)
	case reasoningProgressMsg:
		return m.handleReasoningProgress(msg)
	case reasoningDoneMsg:
		return m.handleReasoningDone(msg)
	case orchFormErrMsg:
		return m.applyOrchFormErr(msg)
	case laneFormMsg:
		return m.applyLaneForm(msg)
	case laneResultMsg:
		return m.applyLaneResult(msg)
	case manageDetailMsg:
		return m.applyManageDetail(msg)
	case actionLanesMsg:
		return m.applyActionLanes(msg)
	case launchOpenLaneMsg:
		return m.applyLaunchOpenLane(msg)
	case launchBundleMsg:
		return m.applyLaunchBundle(msg)
	case attachOpenLaneMsg:
		return m.applyAttachOpenLane(msg)
	case attachLaneErrMsg:
		return m.applyAttachLaneErr(msg)
	case runPromptMsg:
		return m.applyRunPrompt(msg)

	case hostsMsg:
		out, cmd := m.applyHosts(msg)
		m = out.(Model)
		sync := m.jobsSyncHosts()
		return m, tea.Batch(cmd, m.subscribeHostsCmd([]client.HostSandboxes(msg)), sync)

	case browseMsg:
		return m.applyBrowse(msg)

	case subOpenedMsg:
		host := m.subHostKey(msg.hostID)
		m.subs[host] = msg.stream
		m.subscribed[host] = true
		if msg.hostID == "" || msg.hostID == m.activeHost || m.sub == nil {
			m.sub = msg.stream
		}
		return m, tea.Batch(m.recvCmd(msg.stream), m.jobsResubscribed(host))

	case eventMsg:
		return m.handleEvent(msg.hostID, msg.ev)

	case eventErrMsg:
		// A subscription dropped: forget it so the next host snapshot (a reload,
		// a reconnect) re-subscribes that host; the error is surfaced quietly.
		m.subErr = msg.err
		host := m.subHostKey(msg.hostID)
		if m.subs[host] == m.sub {
			m.sub = nil
		}
		delete(m.subs, host)
		delete(m.subscribed, host)
		// Jobs treats a connected host whose stream ended as lost (R3).
		m.jobsStreamEnded(host, msg.err)
		return m, nil

	case groupsMsg:
		return m.applyGroups(msg)

	case launchProgressMsg:
		return m.handleLaunchProgress(msg)

	case launchResultMsg:
		return m.handleLaunchResult(msg)

	case sourcesProgressMsg:
		return m.handleSourcesProgress(msg)
	case sourcesAddResultMsg:
		return m.handleSourcesAddResult(msg)
	case sourcesOverrideMsg:
		return m.dispatchAddSources(msg.id, msg.host, msg.sources, true)
	case sourcesRemovedMsg:
		return m.handleSourcesRemoved(msg)
	case sandboxMcpListMsg:
		return m.handleSandboxMcpList(msg)
	case sandboxMcpDetachStartMsg:
		return m.startSandboxMcpDetach(msg)
	case sandboxMcpDetachedMsg:
		return m.handleSandboxMcpDetached(msg)
	case sandboxMcpAttachedMsg:
		return m.handleSandboxMcpAttached(msg)

	case signInStartMsg:
		return m.startSignIn()
	case signInResultMsg:
		return m.applySignInResult(msg)
	case secretsLoadedMsg:
		return m.applySecretsLoaded(msg)
	case secretsDoneMsg:
		return m.applySecretsDone(msg)
	case mcpLoadedMsg:
		return m.applyMcpLoaded(msg)
	case mcpDoneMsg:
		return m.applyMcpDone(msg)
	case mcpAuthMsg:
		return m.applyMcpAuth(msg)
	case mcpAuthEndMsg:
		return m.applyMcpAuthEnd(msg)
	case mcpPasteMsg:
		return m.applyMcpPaste(msg)
	case mcpDefMsg:
		return m.applyMcpDef(msg)
	case mcpSaveMsg:
		return m.applyMcpSave(msg)
	case opStartedMsg:
		return m.handleOpStarted(msg)
	case opProgressMsg:
		return m.handleOpProgress(msg)
	case opResultMsg:
		return m.handleOpResult(msg)
	case updateAvailableMsg:
		return m.applyUpdateAvailable(msg)
	case updateCheckTickMsg:
		return m.handleUpdateCheckTick()

	case updateResultMsg:
		return m.applyUpdateResult(msg)

	case tea.MouseMsg:
		// The terminal view consumes the wheel to scroll its own history; other
		// screens forward it (e.g. the sandbox list scrolls with the wheel).
		if m.screen == screenTerminal {
			return m.updateTerminalMouse(msg)
		}
		return m.forward(msg)

	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	// Non-key follow-up messages (huh field navigation, cursor blink, list
	// filter/spinner ticks) must reach the active screen's component.
	return m.forward(msg)
}

// forward routes an unhandled (non-key) message to the component backing the
// current screen so its internal async work (blink, field advance) completes.
func (m Model) forward(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	if m.enlarge.open {
		// Only the view's own cursor blink runs. The form under it takes no keys
		// meanwhile, so its blink loop is let lapse (one full render per frame,
		// not two); writeBack refreshes the field on close.
		m.enlarge.ta, cmd = m.enlarge.ta.Update(msg)
		return m, cmd
	}
	return m.forwardScreen(msg)
}

// forwardScreen is forward for the current screen's component.
func (m Model) forwardScreen(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch m.screen {
	case screenLaunch:
		// The browser is synchronous; only the name field (when editing) has
		// async work (cursor blink) to forward.
		if m.launch.naming {
			m.launch.name, cmd = m.launch.name.Update(msg)
		}
		return m, cmd
	case screenConfigEditor:
		return m.advanceEditorForm(msg)
	case screenRename:
		m.rename, cmd = m.rename.Update(msg)
	case screenTag:
		m.tagInput, cmd = m.tagInput.Update(msg)
	case screenConfigPicker:
		m.picker.list, cmd = m.picker.list.Update(msg)
	case screenKitPicker:
		m.kitPicker.list, cmd = m.kitPicker.list.Update(msg)
	case screenKitEditor:
		// Only forward once a form is open; the section/item lists are rendered
		// directly and have no async work of their own.
		if m.kitEditor.form != nil {
			return m.advanceKitForm(msg)
		}
		return m, nil
	case screenHosts:
		switch {
		case m.hosts.adding:
			m.hosts.input, cmd = m.hosts.input.Update(msg)
		case m.hosts.connecting:
			m.hosts.pwInput, cmd = m.hosts.pwInput.Update(msg)
		default:
			m.hosts.list, cmd = m.hosts.list.Update(msg)
		}
	case screenGroups:
		if m.groups.adding {
			m.groups.input, cmd = m.groups.input.Update(msg)
		} else {
			m.groups.list, cmd = m.groups.list.Update(msg)
		}
	case screenNotifications:
		m.notifyList, cmd = m.notifyList.Update(msg)
	case screenSettings:
		// The Custom command input is focused: a paste's command (a non-key
		// message) and the cursor blink must reach it (SWI-24, research R11).
		if m.settingsView.mode == settingsInput {
			m.settingsView.input, cmd = m.settingsView.input.Update(msg)
			return m, cmd
		}
		m.list, cmd = m.list.Update(msg)
	case screenMcp:
		if m.mcpView.form != nil {
			return m.advanceMcpForm(msg)
		}
		return m, nil
	case screenSecrets:
		if m.secretsView.form != nil {
			return m.advanceSecretsForm(msg)
		}
		return m, nil
	case screenDaemonOrchs, screenOrchDetail, screenJobs:
		return m.forwardOrchestrators(msg)
	case screenDaemons, screenList:
		if m.hosts.connecting && m.hosts.pwMode != pwHostsScreen {
			m.hosts.pwInput, cmd = m.hosts.pwInput.Update(msg)
			return m, cmd
		}
		if m.screen == screenDaemons {
			return m, nil
		}
		m.list, cmd = m.list.Update(msg)
	case screenUpdate:
		// The update screen has no interactive component; advance the spinner.
		m.spinner, cmd = m.spinner.Update(msg)
	default:
		m.list, cmd = m.list.Update(msg)
	}
	return m, cmd
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Feature 008: a modal password prompt (daemon screen / startup sign-in) or
	// the sign-in failure card owns the keyboard while it is showing.
	if m.hosts.connecting && m.hosts.pwMode != pwHostsScreen {
		return m.updateHostPasswordKey(msg)
	}
	if m.signIn.active && m.signIn.phase == signInFailed {
		return m.updateSignInKey(msg)
	}
	// SWI-9: the unsaved-changes dialog owns the keyboard over its surface.
	if m.unsaved.open {
		return m.updateUnsavedKey(msg)
	}
	// SWI-9: the enlarged view owns the keyboard over its form.
	if m.enlarge.open {
		return m.updateEnlargeKey(msg)
	}
	switch m.screen {
	case screenLaunch:
		return m.updateLaunchKey(msg)
	case screenConfirm:
		return m.updateConfirmKey(msg)
	case screenRename:
		return m.updateRenameKey(msg)
	case screenTag:
		return m.updateTagKey(msg)
	case screenTerminal:
		return m.updateTerminalKey(msg)
	case screenConfigEditor:
		return m.updateEditorKey(msg)
	case screenConfigPicker:
		return m.updatePickerKey(msg)
	case screenKitPicker:
		return m.updateKitPickerKey(msg)
	case screenKitEditor:
		return m.updateKitEditorKey(msg)
	case screenHosts:
		return m.updateHostsKey(msg)
	case screenNotifications:
		return m.updateNotificationsKey(msg)
	case screenGroups:
		return m.updateGroupsKey(msg)
	case screenUpdate:
		return m.updateUpdateKey(msg)
	case screenApproval:
		return m.updateApprovalKey(msg)
	case screenRuns:
		return m.updateRunsKey(msg)
	case screenServices:
		return m.updateServicesKey(msg)
	case screenSources:
		return m.updateSourcesKey(msg)
	case screenSandboxMcp:
		return m.updateSandboxMcpKey(msg)
	case screenOpLog:
		return m.updateOpLogKey(msg)
	case screenDaemons:
		return m.updateDaemonsKey(msg)
	case screenMcp:
		return m.updateMcpKey(msg)
	case screenSecrets:
		return m.updateSecretsKey(msg)
	case screenSettings:
		return m.updateSettingsKey(msg)
	case screenDaemonOrchs:
		return m.updateDaemonOrchsKey(msg)
	case screenJobs:
		return m.updateJobsKey(msg)
	case screenOrchDetail:
		return m.updateOrchDetailKey(msg)
	case screenAttachPick:
		return m.updateAttachPickKey(msg)
	case screenDetachedPick:
		return m.updateDetachedPickKey(msg)
	default:
		return m.updateListKey(msg)
	}
}

// View renders the active screen wrapped in the shared chrome, then the layers
// above it. The credential prompts are applied last, over every screen: the
// password modal owns the keyboard whenever it is up (handleKey), so it must
// never be hidden under a screen that draws itself without the chrome (SWI-9
// R5) — typing would otherwise go into an invisible SSH password field.
func (m Model) View() string {
	if m.quitting {
		return ""
	}
	var out string
	if m.enlarge.open {
		out = m.enlargeView() // drawn instead of the screen chrome (R2)
	} else {
		out = m.viewScreen()
	}
	if m.unsaved.open {
		out = overlayCenter(out, m.unsavedModal(), m.width, m.height)
	}
	// Feature 008: the shared password prompt (daemon screen / startup sign-in)
	// and the sign-in failure card float centered over whatever is showing.
	switch {
	case m.hosts.connecting && m.hosts.pwMode != pwHostsScreen:
		return overlayCenter(out, m.hostPasswordModal(), m.width, m.height)
	case m.signIn.active && m.signIn.phase == signInFailed:
		return overlayCenter(out, m.signInModal(), m.width, m.height)
	}
	return out
}

// activeHelp is the help footer the current screen renders: the one screen →
// help map, which viewScreen passes to chrome and the status limit reads
// (SWI-24, research R9), so the two can't drift.
func (m Model) activeHelp() helpBindings {
	switch m.screen {
	case screenLaunch:
		return m.launchHelp()
	case screenConfirm:
		return m.confirmHelp()
	case screenApproval:
		return m.approvalHelp()
	case screenSources:
		return m.sourcesHelp()
	case screenSandboxMcp:
		return m.sandboxMcpHelp()
	case screenAttachPick:
		return m.attachPickHelp()
	case screenDetachedPick:
		return m.detachedPickHelp()
	case screenOpLog:
		return m.opLogHelp()
	case screenTerminal:
		return m.terminalHelp()
	case screenJobs:
		if m.jobs.results != nil {
			return m.runResultsHelp()
		}
	case screenMcp:
		if m.mcpView.mcpModalOpen() {
			return m.mcpHelp() // the overlay has focus: no enlarge hint
		}
	}
	var hb helpBindings
	switch m.screen {
	case screenRename:
		hb = m.renameHelp()
	case screenTag:
		hb = m.tagHelp()
	case screenConfigEditor:
		hb = m.editorHelp()
	case screenConfigPicker:
		hb = m.pickerHelp()
	case screenKitPicker:
		hb = m.kitPickerHelp()
	case screenKitEditor:
		hb = m.kitEditorHelp()
	case screenHosts:
		hb = m.hostsHelp()
	case screenNotifications:
		hb = m.notificationsHelp()
	case screenGroups:
		hb = m.groupsHelp()
	case screenUpdate:
		hb = m.updateHelpBindings()
	case screenRuns:
		hb = m.runsHelp()
	case screenServices:
		hb = m.servicesHelp()
	case screenDaemons:
		hb = m.daemonsHelp()
	case screenMcp:
		hb = m.mcpHelp()
	case screenSecrets:
		hb = m.secretsHelp()
	case screenSettings:
		hb = m.settingsHelp()
	case screenDaemonOrchs:
		hb = m.daemonOrchsHelp()
	case screenJobs:
		hb = m.jobsHelp()
	case screenOrchDetail:
		hb = m.orchDetailHelp()
	default:
		hb = m.listHelp()
	}
	return m.withEnlargeHint(hb)
}

// viewScreen renders the current screen and the overlays that belong to it.
func (m Model) viewScreen() string {
	hb := m.activeHelp()
	// The launch flow is a modal layer floating over the list page.
	if m.screen == screenLaunch {
		bg := m.chrome(m.viewList(), hb)
		return overlayCenter(bg, m.launchModal(), m.width, m.height)
	}

	// The destructive-action gate floats over the screen it refers to, so the user
	// can still see the row they are about to act on (feature 004; feature 009's
	// orchestrator screens use the same gate).
	if m.screen == screenConfirm {
		var bg string
		switch m.confirm.returnTo {
		case screenDaemonOrchs:
			bg = m.chrome(m.viewDaemonOrchs(), hb)
		case screenJobs:
			bg = m.chrome(m.viewJobs(), hb)
		case screenOrchDetail:
			bg = m.chrome(m.viewOrchDetail(), hb)
		case screenLaunch:
			// the reasoning setup's Rebuild confirm keeps the setup in view
			bg = overlayCenter(m.chrome(m.viewList(), hb), m.launchModal(), m.width, m.height)
		default:
			bg = m.chrome(m.viewList(), hb)
		}
		return overlayCenter(bg, m.confirmModal(), m.width, m.height)
	}

	// The escape-hatch approval gate floats over the list (feature 005), same path
	// as the destructive-action confirm.
	if m.screen == screenApproval {
		bg := m.chrome(m.viewList(), hb)
		return overlayCenter(bg, m.approvalModal(), m.width, m.height)
	}

	// The sources editor floats over the list too (feature 007), so the row it
	// edits stays visible while folders are added or marked for removal.
	if m.screen == screenSources {
		bg := m.chrome(m.viewList(), hb)
		return overlayCenter(bg, m.sourcesModal(), m.width, m.height)
	}

	// The per-sandbox MCP overlay floats over the list as well (feature 008,
	// FR-102): the row whose servers it shows stays visible.
	if m.screen == screenSandboxMcp {
		bg := m.chrome(m.viewList(), hb)
		return overlayCenter(bg, m.sandboxMcpModal(), m.width, m.height)
	}

	// The attach picker (feature 009, `o`) floats over the list like the launch
	// modal: the row being attached stays in view.
	if m.screen == screenAttachPick {
		bg := m.chrome(m.viewList(), hb)
		return overlayCenter(bg, m.attachModal(), m.width, m.height)
	}
	// The start-up notice's orchestrator picker floats over the inbox (SWI-25 A2).
	if m.screen == screenDetachedPick {
		bg := m.chrome(m.viewNotifications(), hb)
		return overlayCenter(bg, m.detachedPickModal(), m.width, m.height)
	}

	// The sbx output viewer floats over the list for the same reason: the row
	// whose launch/attach/refresh it shows stays in view.
	if m.screen == screenOpLog {
		bg := m.chrome(m.viewList(), hb)
		return overlayCenter(bg, m.opLogModal(), m.width, m.height)
	}

	// The gateway view's authorization wait and host-command warning float over it
	// (feature 008).
	if m.screen == screenMcp && m.mcpView.mcpModalOpen() {
		bg := m.chrome(m.viewMcp(), hb)
		return overlayCenter(bg, m.mcpModal(), m.width, m.height)
	}

	// Open results (feature 010) floats over the Jobs screen.
	if m.screen == screenJobs && m.jobs.results != nil {
		bg := m.chrome(m.viewJobs(), hb)
		return overlayCenter(bg, m.runResultsModal(), m.width, m.height)
	}

	// The in-place terminal view takes the full body (US2).
	if m.screen == screenTerminal {
		return m.chrome(m.viewTerminal(), hb)
	}

	var body string
	switch m.screen {
	case screenRename:
		body = m.viewRename()
	case screenTag:
		body = m.viewTag()
	case screenConfigEditor:
		body = m.viewEditor()
	case screenConfigPicker:
		body = m.viewPicker()
	case screenKitPicker:
		body = m.kitPicker.list.View()
	case screenKitEditor:
		body = m.viewKitEditor()
	case screenHosts:
		body = m.viewHosts()
	case screenNotifications:
		body = m.viewNotifications()
	case screenGroups:
		body = m.viewGroups()
	case screenUpdate:
		body = m.viewUpdate()
	case screenRuns:
		body = m.viewRuns()
	case screenServices:
		body = m.viewServices()
	case screenDaemons:
		body = m.viewDaemons()
	case screenMcp:
		body = m.viewMcp()
	case screenSecrets:
		body = m.viewSecrets()
	case screenSettings:
		body = m.viewSettings()
	case screenDaemonOrchs:
		body = m.viewDaemonOrchs()
	case screenJobs:
		body = m.viewJobs()
	case screenOrchDetail:
		body = m.viewOrchDetail()
	default:
		body = m.viewList()
	}
	return m.chrome(body, hb)
}

// --- chrome (header + body + footer) ---

func (m Model) bodyWidth() int {
	if m.width < 20 {
		return 20
	}
	return m.width
}

// bodyHeight is the room for the body: header (title + blank line) + footer
// (one status line + help) ≈ 5 lines, less the extra lines a wrapped status
// takes (SWI-24, FR-533). It never renders a view: statusLineCount computes
// the limit from the active help and the surface's smallest body.
func (m Model) bodyHeight() int {
	h := m.height - 6 - (m.statusLineCount() - 1)
	if h < 3 {
		return 3
	}
	return h
}

// mainListHeight leaves room above the sandbox list for the group tab bar and
// below it for the (possibly wrapped) help footer, so nothing is pushed off a
// narrow terminal.
func (m Model) mainListHeight() int {
	extraHelp := m.helpLineCount(m.listHelp()) - 1
	if extraHelp < 0 {
		extraHelp = 0
	}
	banner := 0
	if m.updateBanner != "" {
		banner = 1 // the update banner occupies one line above the list
	}
	if h := m.bodyHeight() - 2 - extraHelp - banner; h >= 3 {
		return h
	}
	return 3
}

// helpLineCount is how many lines the help footer wraps to at the current width.
func (m Model) helpLineCount(hb helpBindings) int {
	return strings.Count(m.renderHelp(hb), "\n") + 1
}

// daemonForHost returns the daemon connection owning a host, so per-sandbox
// actions taken from a remote-daemon or group tab target the right host. Falls
// back to the active daemon when the host is unknown or single-host.
func (m Model) daemonForHost(hostID string) Daemon {
	if m.manager != nil && hostID != "" {
		if hc, ok := m.manager.Get(hostID); ok && hc.State == client.HostConnected && hc.Conn != nil {
			return hc.Conn
		}
	}
	return m.daemon
}

// connOf is the daemon of one host snapshot, read from that snapshot only (no
// second look at the manager, which another goroutine may be redialing): its
// connection while connected, or the active daemon when it is the active host
// (adopted without a connection object); nil otherwise — never another
// daemon (R12, FR-030).
func (m Model) connOf(hc *client.HostConn) Daemon {
	if hc == nil || hc.State != client.HostConnected {
		return nil
	}
	if hc.Conn != nil {
		return hc.Conn
	}
	if hc.Entry.ID == m.activeHost {
		return m.daemon
	}
	return nil
}

// currentHostID is the host owning the list-selected sandbox.
func (m Model) currentHostID() string {
	if it, ok := m.list.SelectedItem().(listItem); ok && it.host != "" {
		return it.host
	}
	return m.activeHost
}

func (m Model) header() string {
	title := appTitleStyle.Render("⚡ Switchboard")
	right := hostBadgeStyle.Render("host " + m.daemon.HostID())
	if m.unread > 0 {
		right = lipgloss.JoinHorizontal(lipgloss.Top, right, " ", unreadBadgeStyle.Render(fmt.Sprintf("🔔 %d", m.unread)))
	}
	// Feature 009 (FR-143): the three top-level screens are named on the header
	// line itself, the current one highlighted, so the cycle is discoverable
	// without costing a body line (Jobs replaced Orchestrators in feature 010).
	strip := "   " + m.screenStrip()
	gap := m.width - lipgloss.Width(title) - lipgloss.Width(strip) - lipgloss.Width(right)
	if gap < 2 {
		strip = ""
		gap = m.width - lipgloss.Width(title) - lipgloss.Width(right)
		if gap < 2 {
			gap = 2
		}
	}
	return headerBarStyle.Render(title + strip + strings.Repeat(" ", gap) + right)
}

// topLevel maps the current screen onto the top-level screen it belongs to.
func (m Model) topLevel() screen { return m.topLevelOf(m.screen) }

func (m Model) topLevelOf(sc screen) screen {
	switch sc {
	case screenDaemons, screenMcp, screenSecrets, screenDaemonOrchs, screenOrchDetail:
		return screenDaemons
	case screenJobs:
		return screenJobs
	case screenSettings:
		return m.topLevelOf(m.settingsView.returnTo)
	case screenConfirm:
		return m.topLevelOf(m.confirm.returnTo)
	}
	return screenList
}

// screenStrip renders `Sandboxes · Daemons · Jobs  (shift+←/→)` with the current
// top-level screen highlighted.
func (m Model) screenStrip() string {
	cur := m.topLevel()
	name := func(sc screen, label string) string {
		if sc == cur {
			return selectedStyle.Render(label)
		}
		return dimStyle.Render(label)
	}
	return name(screenList, "Sandboxes") + dimStyle.Render(" · ") + name(screenDaemons, "Daemons") +
		dimStyle.Render(" · ") + name(screenJobs, "Jobs") + dimStyle.Render("  (shift+←/→)")
}

// screenNextLabel / screenPrevLabel name the screen shift+→ / shift+← reaches
// from the current top-level screen; the cycle wraps (FR-001).
func (m Model) screenNextLabel() string {
	switch m.topLevel() {
	case screenDaemons:
		return "jobs"
	case screenJobs:
		return "sandboxes"
	}
	return "daemons"
}

func (m Model) screenPrevLabel() string {
	switch m.topLevel() {
	case screenDaemons:
		return "sandboxes"
	case screenJobs:
		return "daemons"
	}
	return "jobs"
}

// screenNextKey / screenPrevKey are the shift-arrow bindings with the label of
// the screen they reach, for the help footer.
func (m Model) screenNextKey() key.Binding {
	return key.NewBinding(key.WithKeys("shift+right"), key.WithHelp("shift+→", m.screenNextLabel()))
}

func (m Model) screenPrevKey() key.Binding {
	return key.NewBinding(key.WithKeys("shift+left"), key.WithHelp("shift+←", m.screenPrevLabel()))
}

// footer renders the status, wrapped at the width and cut to limit lines
// (FR-533), then the already-rendered help. The error style applies to an
// error, a status starting with "error" and a `v` failure or refusal (FR-529).
func (m Model) footer(help string, limit int) string {
	var parts []string
	if m.status != "" {
		style := statusOKStyle
		if m.statusIsErr() {
			style = statusErrStyle
		}
		for _, l := range statusLines(m.status, m.bodyWidth(), limit) {
			parts = append(parts, style.Render(l))
		}
	}
	parts = append(parts, help)
	return "\n" + strings.Join(parts, "\n")
}

// statusIsErr reports the error style: an error, a status starting with
// "error", or a `v` failure or refusal while it shows (FR-529).
func (m Model) statusIsErr() bool {
	return m.err != nil || strings.HasPrefix(m.status, "error") || (m.status != "" && m.status == m.vFail.text)
}

// renderHelp lays out the key/desc hints, wrapping onto multiple lines when the
// terminal is too narrow to fit them on one — bubbles' help.View truncates
// instead, which hides commands. Styling matches the help component.
func (m Model) renderHelp(hb helpBindings) string {
	helpRenders++
	width := m.width
	if width < 20 {
		width = 20
	}
	st := m.help.Styles
	sep := st.ShortSeparator.Render(" • ")
	sepW := lipgloss.Width(sep)

	var lines []string
	var cur strings.Builder
	curW := 0
	for _, b := range hb {
		if !b.Enabled() {
			continue
		}
		h := b.Help()
		if h.Key == "" && h.Desc == "" {
			continue
		}
		seg := st.ShortKey.Render(h.Key) + " " + st.ShortDesc.Render(h.Desc)
		segW := lipgloss.Width(seg)
		switch {
		case curW == 0:
			cur.WriteString(seg)
			curW = segW
		case curW+sepW+segW <= width:
			cur.WriteString(sep)
			cur.WriteString(seg)
			curW += sepW + segW
		default:
			lines = append(lines, cur.String())
			cur.Reset()
			cur.WriteString(seg)
			curW = segW
		}
	}
	if cur.Len() > 0 {
		lines = append(lines, cur.String())
	}
	return strings.Join(lines, "\n")
}

// chromeRenders counts chrome's renders and helpRenders the help renders;
// chromeHook sees the help chrome was given. All for tests.
var (
	chromeRenders int
	helpRenders   int
	chromeHook    func(helpBindings)
)

// chrome frames a body with the header and footer. The help is rendered once
// here; only a status wider than one line computes its limit, and the room
// the rendered body really left caps it, so a view that can't shrink (Daemons
// with many rows) cuts the message to keep the header on screen. chrome never
// drops lines from the bottom of the body.
func (m Model) chrome(body string, hb helpBindings) string {
	chromeRenders++
	if chromeHook != nil {
		chromeHook(hb)
	}
	help := m.renderHelp(hb)
	limit := 1
	if !m.statusFitsOneLine() {
		helpLines := strings.Count(help, "\n") + 1
		limit = m.statusLimitFor(helpLines)
		if room := m.height - 2 - lipgloss.Height(body) - 1 - helpLines; room < limit {
			limit = max(room, 1)
		}
	}
	return lipgloss.JoinVertical(lipgloss.Left, m.header(), body, m.footer(help, limit))
}

// --- rename screen (textinput) ---

func (m Model) enterRename(sb *pb.Sandbox, host string) (tea.Model, tea.Cmd) {
	m.screen = screenRename
	m.renameID = sb.GetId()
	m.renameHost = host
	m.rename.SetValue(sb.GetDisplayName())
	m.rename.CursorEnd()
	m.renameInitial = strings.TrimSpace(m.rename.Value()) // as the input cleaned it
	return m, m.rename.Focus()
}

func (m Model) renameHelp() helpBindings {
	return helpBindings{m.keys.Confirm, m.keys.Cancel}
}

func (m Model) updateRenameKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc:
		return m.requestExit(gRename)
	case tea.KeyEnter:
		return m.submitRename()
	}
	var cmd tea.Cmd
	m.rename, cmd = m.rename.Update(msg)
	return m, cmd
}

// submitRename is enter: rename to the trimmed value (an empty one renames
// nothing) and return to the list.
func (m Model) submitRename() (Model, tea.Cmd) {
	id, name := m.renameID, strings.TrimSpace(m.rename.Value())
	host := m.renameHost
	m = m.leaveRename()
	if name == "" {
		return m, nil
	}
	m.busy[id] = "renaming"
	m.refreshListItems()
	return m, m.renameCmd(m.daemonForHost(host), id, name)
}

// leaveRename closes the input without renaming.
func (m Model) leaveRename() Model {
	m.rename.Blur()
	m.screen = screenList
	return m
}

func (m Model) viewRename() string {
	return lipgloss.JoinVertical(lipgloss.Left,
		sectionStyle.Render("Rename sandbox ")+dimStyle.Render(short(m.renameID)),
		"",
		panelStyle.Width(m.bodyWidth()-2).Render(m.rename.View()),
	)
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// keyIs reports whether a key message matches a binding (thin wrapper kept for
// readability at call sites).
func keyIs(msg tea.KeyMsg, b key.Binding) bool { return key.Matches(msg, b) }
