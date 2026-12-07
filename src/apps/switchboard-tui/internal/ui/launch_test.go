package ui

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/exp/teatest"
	"github.com/jamesclark123/switchboard/apps/switchboard-tui/internal/client"
	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
	"google.golang.org/grpc/status"
)

// fakeDaemon implements the ui.Daemon interface for teatest, simulating a local
// daemon without any gRPC/Docker/sbx involvement.
type fakeDaemon struct {
	mu          sync.Mutex
	hostID      string // overrides the default "test-host" when set
	freedRunID  string // the run MarkWorkerFree reports closed, when set
	workspace   string // WorkspaceRoot() override
	sandboxes   []*pb.Sandbox
	candidates  []*pb.SourceRef
	manifest    *pb.OptionManifest
	lastConfig  *pb.ConfigSnapshot
	lastDisplay string
	// feature 009: the controller bundle the last launch carried (FR-110).
	lastController *pb.WorkerBundle
	events         chan *pb.Event
	promptedID     string
	promptText     string
	ackedIDs       []string
	subscribeErr   error
	vscodeErr      error
	// SWI-24: vscodePath overrides the workspace path VSCodeTarget returns;
	// vscodeCalls counts the calls; resizes counts SendResize on sessions.
	vscodePath  string
	vscodeCalls int
	resizes     int
	// SWI-32: repaints counts SendRepaint on sessions; repaintErr fails them.
	repaints     int
	repaintErr   error
	attachRows   uint32 // the rows of the last attach
	daemonVer    string
	updateErr    error
	updateTarget string

	// feature 008 fakes: runtime baseline + gateway availability + gateway ops
	sbxVer      string
	sbxMin      string
	baselineMet bool
	mcpAvail    bool
	mcpReason   string
	// SWI-18: the fake advertises "lanes" unless noLanes is set; SWI-29:
	// "steps" unless noSteps is set; SWI-25: "replace-detached" unless noReplace
	// is set.
	noLanes   bool
	noSteps   bool
	noReplace bool
	// SWI-34: "model-id" unless noModelID is set.
	noModelID bool
	// SWI-21 fakes: mcpEdit advertises "mcp-edit"; mcpPendings ride on the
	// list; mcpViews answers GetMcpServerDefinition by name (mcpDefErr fails
	// it); mcpSaveResults are popped one per SaveMcpServer (an empty queue
	// answers REGISTERED); the calls are recorded.
	mcpEdit        bool
	mcpPendings    []*pb.McpPendingReplace
	mcpViews       map[string]*pb.McpDefinitionView
	mcpDefErr      error
	mcpDefReads    []string
	mcpSaves       []*pb.SaveMcpServerRequest
	mcpSaveResults []mcpSaveResult
	mcpSaveBlock   bool // SaveMcpServer waits for its context to end
	mcpCancels     []string
	mcpCancelResp  *pb.CancelMcpPendingReplaceResponse
	mcpCancelErr   error
	mcpRmSecrets   [][]string
	mcpRmResp      *pb.RemoveMcpServerSecretsResponse
	mcpRmErr       error
	mcpAuthScopes  [][]string
	mcpAuthNoScope []bool
	mcpDefaults    []string // SetMcpServerDefault calls
	mcpServers     []*pb.McpServer
	mcpSettings    *pb.McpGatewaySettings
	mcpListErr     error
	mcpErr         error // returned by add/remove/set/authorize
	addedMcp       []*pb.AddMcpServerRequest
	removedMcp     []string
	mcpNotes       []string
	mcpAuthed      []string
	mcpPasted      []string
	mcpPasteErr    error
	// mcpAuthFrames are replayed to AuthorizeMcpServer's callback; mcpAuthState is
	// the terminal state it returns; mcpAuthGate, when set, blocks the authorize
	// call until closed (so a test can cancel a wait in flight).
	mcpAuthFrames []client.McpAuthUpdate
	mcpAuthState  pb.McpAuthState
	mcpAuthGate   chan struct{}
	// attachedMcp records AttachMcpServer calls per sandbox id; attachMcpErr
	// fails them (FR-102).
	attachedMcp  map[string][]string
	attachMcpErr error
	detachedMcp  map[string][]string // SWI-3: DetachMcpServer calls per sandbox id
	detachMcpErr error
	// secrets fakes (FR-104)
	secrets        []*pb.Secret
	secretsErr     error
	secretsReason  string
	setSecrets     []*pb.SetSecretRequest
	removedSecrets []*pb.RemoveSecretRequest

	// feature 006 fakes
	services        []*pb.SandboxService
	listServicesErr error
	serviceErr      error
	startedServices []string
	stoppedServices []string

	// feature 003 fakes
	tagErr     error
	lastTagID  string
	lastTag    string
	attachErr  error
	attachedID string
	termClosed bool
	// SWI-17: replacedID records an AttachTerminalReplacing; replaceErr fails it.
	replacedID string
	replaceErr error
	// SWI-25 A1: bulkReplaced records each ReplaceDetachedAgents call's ids;
	// bulkOutcomes answers it (nil: every id REPLACED); bulkErr fails it.
	bulkReplaced [][]string
	bulkOutcomes []*pb.ReplaceDetachedAgentResponse_Outcome
	bulkErr      error
	lifecycle    []string // Stop/Restart calls, in order

	// feature 004 fakes: refresh + kits. streamLines stands in for the sbx
	// output the daemon streams as LaunchProgress.log_line during Refresh/AddKit.
	streamLines   []string
	refreshErr    error
	refreshedID   string
	addKitErr     error
	addKitID      string
	addKitRef     *pb.KitRef
	validateResp  *pb.ValidateKitResponse
	validateErr   error
	validatedSpec *pb.KitSpec

	// feature 005 fakes: escape-hatch runs + approval decisions
	runs        []*pb.EscapeHatchRun
	decidedRuns []decidedRun
	decideErr   error
	listRunsErr error

	// feature 009 fakes: the orchestrator surface (see orchestrator_fake_test.go)
	orchestrators  []*pb.OrchestratorSummary
	orchDetail     *pb.OrchestratorDetail
	orchRuns       *pb.ListRunsResponse
	orchRunsByID   map[string]*pb.ListRunsResponse // per orchestrator; falls back to orchRuns
	orchRun        *pb.Run
	orchBundle     *pb.WorkerBundle
	orchErr        error
	orchCalls      []string
	putActions     []*pb.Action
	putEvents      []*pb.TimedEvent
	disabledEvents []string
	// SWI-18 lane fakes: laneErrs queues errors per method (popped one per
	// call), laneCheck is what CheckLaneChange answers, laneApplied what
	// DeleteLane returns.
	laneErrs    map[string][]error
	laneCheck   *pb.LaneChangeImpact
	laneApplied *pb.LaneChangeImpact
	laneSeq     int

	// feature 007 fakes: source edits (see sources_test.go)
	addedSources     map[string][]*pb.SourceRef
	addSourcesErr    error
	addBlocked       *pb.ResourceReport // returned while override is false
	addGate          chan struct{}      // when set, AddSources blocks until it closes
	lastAddOverride  bool
	removedSources   map[string][]string
	removeSourcesErr error
}

type decidedRun struct {
	runID    string
	approved bool
}

// stream replays streamLines to onLog (nil-safe), as the daemon would.
func (f *fakeDaemon) stream(onLog func(client.LaunchUpdate)) {
	if onLog == nil {
		return
	}
	for _, l := range f.streamLines {
		onLog(client.LaunchUpdate{LogLine: l})
	}
}

func (f *fakeDaemon) Refresh(_ context.Context, id string, onLog func(client.LaunchUpdate)) (*pb.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshedID = id
	f.stream(onLog)
	if f.refreshErr != nil {
		return nil, f.refreshErr
	}
	return &pb.Sandbox{Id: id, DisplayName: "sb-" + id, State: pb.SandboxState_SANDBOX_STATE_RUNNING}, nil
}

func (f *fakeDaemon) AddKit(_ context.Context, id string, ref *pb.KitRef, onLog func(client.LaunchUpdate)) (*pb.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addKitID, f.addKitRef = id, ref
	f.stream(onLog)
	if f.addKitErr != nil {
		return nil, f.addKitErr
	}
	return &pb.Sandbox{Id: id, State: pb.SandboxState_SANDBOX_STATE_RUNNING}, nil
}

func (f *fakeDaemon) ValidateKit(_ context.Context, spec *pb.KitSpec) (*pb.ValidateKitResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.validatedSpec = spec
	if f.validateErr != nil {
		return nil, f.validateErr
	}
	if f.validateResp != nil {
		return f.validateResp, nil
	}
	return &pb.ValidateKitResponse{Ok: true}, nil
}

func (f *fakeDaemon) PromptAgent(_ context.Context, id, prompt string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.promptedID, f.promptText = id, prompt
	return nil
}

func (f *fakeDaemon) AckNotifications(_ context.Context, ids []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ackedIDs = append(f.ackedIDs, ids...)
	return nil
}

func (f *fakeDaemon) Subscribe(ctx context.Context, _ bool) (client.EventStream, error) {
	if f.subscribeErr != nil {
		return nil, f.subscribeErr
	}
	return &fakeStream{ctx: ctx, ch: f.events}, nil
}

func (f *fakeDaemon) DecideEscapeHatchRun(_ context.Context, runID string, approved bool) (pb.EscapeHatchRunStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.decideErr != nil {
		return pb.EscapeHatchRunStatus_ESCAPE_HATCH_RUN_STATUS_UNSPECIFIED, f.decideErr
	}
	f.decidedRuns = append(f.decidedRuns, decidedRun{runID: runID, approved: approved})
	if approved {
		return pb.EscapeHatchRunStatus_ESCAPE_HATCH_RUN_STATUS_RUNNING, nil
	}
	return pb.EscapeHatchRunStatus_ESCAPE_HATCH_RUN_STATUS_DENIED, nil
}

func (f *fakeDaemon) ListEscapeHatchRuns(_ context.Context, sandboxID string) ([]*pb.EscapeHatchRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listRunsErr != nil {
		return nil, f.listRunsErr
	}
	return f.runs, nil
}

// --- feature 006: port forwarding ---

func (f *fakeDaemon) ListServices(_ context.Context, sandboxID string) ([]*pb.SandboxService, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listServicesErr != nil {
		return nil, f.listServicesErr
	}
	return f.services, nil
}

func (f *fakeDaemon) StartService(_ context.Context, sandboxID, name string) (*pb.ServiceInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.serviceErr != nil {
		return nil, f.serviceErr
	}
	f.startedServices = append(f.startedServices, sandboxID+"/"+name)
	return &pb.ServiceInstance{Id: "svc-1", SandboxId: sandboxID, ServiceName: name, State: pb.ServiceState_SERVICE_STATE_STARTING}, nil
}

func (f *fakeDaemon) StopService(_ context.Context, sandboxID, name string) (*pb.ServiceInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.serviceErr != nil {
		return nil, f.serviceErr
	}
	f.stoppedServices = append(f.stoppedServices, sandboxID+"/"+name)
	return &pb.ServiceInstance{Id: "svc-1", SandboxId: sandboxID, ServiceName: name, State: pb.ServiceState_SERVICE_STATE_STOPPED}, nil
}

func (f *fakeDaemon) VSCodeTarget(_ context.Context, id string) (*pb.VSCodeTarget, error) {
	f.mu.Lock()
	f.vscodeCalls++
	path := f.vscodePath
	f.mu.Unlock()
	if f.vscodeErr != nil {
		return nil, f.vscodeErr
	}
	if path == "" {
		path = "/workspace"
	}
	return &pb.VSCodeTarget{ContainerName: "/" + id, WorkspacePath: path}, nil
}

// SetTag records/clears the tag on the matching sandbox and returns it (US5).
func (f *fakeDaemon) SetTag(_ context.Context, id, tag string) (*pb.Sandbox, error) {
	if f.tagErr != nil {
		return nil, f.tagErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastTagID, f.lastTag = id, tag
	for _, sb := range f.sandboxes {
		if sb.GetId() == id {
			sb.Tag = tag
			return sb, nil
		}
	}
	return &pb.Sandbox{Id: id, Tag: tag}, nil
}

// AttachTerminal returns a fake session that writes a canned snapshot to sink and
// echoes subsequent input, so the in-place terminal view (US2) is testable
// without a real PTY. attachErr, when set, simulates a rejected attach.
func (f *fakeDaemon) AttachTerminal(_ context.Context, sandboxID string, _ client.AttachKind, _, rows uint32, sink io.Writer) (client.TermSession, error) {
	if f.attachErr != nil {
		return nil, f.attachErr
	}
	f.mu.Lock()
	f.attachedID = sandboxID
	f.attachRows = rows
	f.mu.Unlock()
	_, _ = sink.Write([]byte("SNAPSHOT:" + sandboxID))
	return &fakeTermSession{sink: sink, d: f}, nil
}

// AttachTerminalReplacing is `t` → Replace (SWI-17): recorded, then the same
// canned session as AttachTerminal.
func (f *fakeDaemon) AttachTerminalReplacing(_ context.Context, sandboxID string, _, _ uint32, sink io.Writer) (client.TermSession, error) {
	if f.replaceErr != nil {
		return nil, f.replaceErr
	}
	f.mu.Lock()
	f.replacedID, f.attachedID = sandboxID, sandboxID
	f.mu.Unlock()
	_, _ = sink.Write([]byte("SNAPSHOT:" + sandboxID))
	return &fakeTermSession{sink: sink, d: f}, nil
}

// ReplaceDetachedAgents is the bulk Replace (SWI-25 A1): recorded and answered
// from bulkOutcomes, or every id REPLACED.
func (f *fakeDaemon) ReplaceDetachedAgents(_ context.Context, ids []string) ([]*pb.ReplaceDetachedAgentResponse_Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bulkReplaced = append(f.bulkReplaced, append([]string(nil), ids...))
	if f.bulkErr != nil {
		return nil, f.bulkErr
	}
	if f.bulkOutcomes != nil {
		return f.bulkOutcomes, nil
	}
	var out []*pb.ReplaceDetachedAgentResponse_Outcome
	for _, id := range ids {
		out = append(out, &pb.ReplaceDetachedAgentResponse_Outcome{SandboxId: id, DisplayName: "sb-" + id, Result: pb.ReplaceDetachedAgentResponse_RESULT_REPLACED})
	}
	return out, nil
}

type fakeTermSession struct {
	sink   io.Writer
	d      *fakeDaemon
	closed bool
}

func (s *fakeTermSession) SendData(p []byte) error {
	_, err := s.sink.Write(p) // echo, like a shell
	return err
}
func (s *fakeTermSession) SendResize(uint32, uint32) error {
	if s.d != nil {
		s.d.mu.Lock()
		s.d.resizes++
		s.d.mu.Unlock()
	}
	return nil
}

// SendRepaint counts the redraw requests (SWI-32) and fails with repaintErr.
func (s *fakeTermSession) SendRepaint() error {
	if s.d != nil {
		s.d.mu.Lock()
		s.d.repaints++
		s.d.mu.Unlock()
		if s.d.repaintErr != nil {
			return s.d.repaintErr
		}
	}
	return nil
}
func (s *fakeTermSession) Close() error {
	s.closed = true
	if s.d != nil {
		s.d.mu.Lock()
		s.d.termClosed = true
		s.d.mu.Unlock()
	}
	return nil
}

// fakeStream feeds queued events (or blocks until ctx is done when ch is nil).
type fakeStream struct {
	ctx context.Context
	ch  chan *pb.Event
}

func (s *fakeStream) Recv() (*pb.Event, error) {
	select {
	case <-s.ctx.Done():
		return nil, io.EOF
	case ev, ok := <-s.ch:
		if !ok {
			return nil, io.EOF
		}
		return ev, nil
	}
}

func (f *fakeDaemon) HostID() string {
	if f.hostID != "" {
		return f.hostID
	}
	return "test-host"
}

func (f *fakeDaemon) WorkspaceRoot() string { return f.workspace }

func (f *fakeDaemon) DaemonVersion() string { return f.daemonVer }

func (f *fakeDaemon) SbxVersion() string         { return f.sbxVer }
func (f *fakeDaemon) SbxMinVersion() string      { return f.sbxMin }
func (f *fakeDaemon) RuntimeBaselineMet() bool   { return f.baselineMet }
func (f *fakeDaemon) McpGateway() (bool, string) { return f.mcpAvail, f.mcpReason }

func (f *fakeDaemon) HasCapability(name string) bool {
	return name == "lanes" && !f.noLanes || name == "steps" && !f.noSteps || name == "mcp-edit" && f.mcpEdit || name == "replace-detached" && !f.noReplace || name == "model-id" && !f.noModelID
}

func (f *fakeDaemon) UpdateDaemon(_ context.Context, target string, onProgress func(stage, message string)) error {
	f.mu.Lock()
	f.updateTarget = target
	f.mu.Unlock()
	if onProgress != nil {
		onProgress("applying", "installing "+target)
	}
	return f.updateErr
}

func (f *fakeDaemon) List(context.Context) ([]*pb.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*pb.Sandbox, len(f.sandboxes))
	copy(out, f.sandboxes)
	return out, nil
}

func (f *fakeDaemon) ListSources(context.Context, string, bool) ([]*pb.SourceRef, error) {
	return f.candidates, nil
}

func (f *fakeDaemon) OptionManifest(context.Context) (*pb.OptionManifest, error) {
	return f.manifest, nil
}

func (f *fakeDaemon) Launch(_ context.Context, req *pb.LaunchSandboxRequest, onUpdate func(client.LaunchUpdate)) (*pb.Sandbox, *pb.ResourceReport, error) {
	if onUpdate != nil {
		onUpdate(client.LaunchUpdate{Copy: &pb.LaunchProgress_CopyProgress{BytesCopied: 50, BytesTotal: 100, CurrentPath: "proj/main.go"}})
	}
	name := req.GetDisplayName()
	if name == "" {
		name = "sandbox-abcd1234"
	}
	sb := &pb.Sandbox{
		Id:          "abcd1234ef",
		DisplayName: name,
		State:       pb.SandboxState_SANDBOX_STATE_RUNNING,
		Sources:     req.GetSources(),
		SeedingMode: req.GetConfig().GetSeedingMode(),
	}
	f.mu.Lock()
	f.sandboxes = append(f.sandboxes, sb)
	f.lastConfig = req.GetConfig()
	f.lastDisplay = req.GetDisplayName()
	f.lastController = req.GetController()
	f.mu.Unlock()
	return sb, nil, nil
}

func (f *fakeDaemon) Stop(_ context.Context, id string) (*pb.Sandbox, error) {
	f.recordLifecycle("Stop " + id)
	return f.setState(id, pb.SandboxState_SANDBOX_STATE_STOPPED)
}
func (f *fakeDaemon) Restart(_ context.Context, id string) (*pb.Sandbox, error) {
	f.recordLifecycle("Restart " + id)
	return f.setState(id, pb.SandboxState_SANDBOX_STATE_RUNNING)
}

// recordLifecycle notes a Stop/Restart call (SWI-17's Restart sandbox).
func (f *fakeDaemon) recordLifecycle(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lifecycle = append(f.lifecycle, call)
}
func (f *fakeDaemon) Destroy(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, s := range f.sandboxes {
		if s.GetId() == id {
			f.sandboxes = append(f.sandboxes[:i], f.sandboxes[i+1:]...)
			return true, nil
		}
	}
	return false, nil
}
func (f *fakeDaemon) Rename(_ context.Context, id, name string) (*pb.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.GetId() == id {
			s.DisplayName = name
			return s, nil
		}
	}
	return nil, nil
}
func (f *fakeDaemon) setState(id string, st pb.SandboxState) (*pb.Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.GetId() == id {
			s.State = st
			return s, nil
		}
	}
	return nil, nil
}

// step gives async tea.Cmds (gRPC/launch goroutines) time to land before the
// next keystroke, keeping the interaction deterministic.
func step() { time.Sleep(80 * time.Millisecond) }

// fullOutput reads the entire cumulative program output after it has finished.
func fullOutput(t *testing.T, tm *teatest.TestModel) string {
	t.Helper()
	// Esc returns to the list from any sub-screen (no-op on the list itself),
	// where 'q' quits.
	tm.Send(tea.KeyMsg{Type: tea.KeyEsc})
	step()
	tm.Send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	tm.WaitFinished(t, teatest.WithFinalTimeout(3*time.Second))
	b, err := io.ReadAll(tm.Output())
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	return string(b)
}

func assertContains(t *testing.T, out string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if !strings.Contains(out, s) {
			t.Errorf("output missing %q", s)
		}
	}
}

func TestLaunchWizardFanOut(t *testing.T) {
	// Real directories the browser lists; "proj" and "lib" are the sources to seed.
	root := t.TempDir()
	for _, d := range []string{"lib", "proj"} { // sorted order in the browser
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d := &fakeDaemon{}
	tm := teatest.NewTestModel(t, New(d, root), teatest.WithInitialTermSize(100, 32))
	step()

	// Open the launch overlay, select BOTH directories (space), then launch (enter).
	tm.Send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	step()
	tm.Send(tea.KeyMsg{Type: tea.KeySpace}) // select "lib"
	step()
	tm.Send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")}) // -> proj
	step()
	tm.Send(tea.KeyMsg{Type: tea.KeySpace}) // select "proj"
	step()
	tm.Send(tea.KeyMsg{Type: tea.KeyEnter}) // launch
	step()
	step()

	out := fullOutput(t, tm)
	assertContains(t, out, "Switchboard", "Launch sandbox", "proj", "lib", "sandbox-abcd1234", "RUNNING")

	// The fake daemon recorded one launched sandbox seeded from BOTH directories.
	list, _ := d.List(context.Background())
	if len(list) != 1 {
		t.Fatalf("expected 1 sandbox, got %d", len(list))
	}
	bases := map[string]bool{}
	for _, s := range list[0].GetSources() {
		bases[filepath.Base(s.GetPath())] = true
	}
	if !bases["lib"] || !bases["proj"] {
		t.Errorf("launched sandbox should seed both lib and proj, got %+v", list[0].GetSources())
	}
}

func TestLaunchRequiresSelection(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &fakeDaemon{}
	tm := teatest.NewTestModel(t, New(d, root), teatest.WithInitialTermSize(100, 32))
	step()

	tm.Send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	step()
	tm.Send(tea.KeyMsg{Type: tea.KeyEnter}) // enter with nothing selected -> prompt to select
	step()

	out := fullOutput(t, tm)
	assertContains(t, out, "Launch sandbox", "select at least one directory")
	if list, _ := d.List(context.Background()); len(list) != 0 {
		t.Fatalf("expected no sandboxes, got %d", len(list))
	}
}

// --- feature 008 fakes: MCP gateway ---

func (f *fakeDaemon) ListMcpServers(context.Context) ([]*pb.McpServer, *pb.McpGatewaySettings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mcpListErr != nil {
		return nil, nil, f.mcpListErr
	}
	settings := f.mcpSettings
	if settings == nil {
		settings = &pb.McpGatewaySettings{DefaultAttachMode: pb.McpAttachMode_MCP_ATTACH_MODE_ADDITIVE}
	}
	return f.mcpServers, settings, nil
}

func (f *fakeDaemon) ListMcpGateway(ctx context.Context) (*pb.ListMcpServersResponse, error) {
	servers, settings, err := f.ListMcpServers(ctx)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &pb.ListMcpServersResponse{Servers: servers, Settings: settings, PendingReplaces: f.mcpPendings}, nil
}

// mcpSaveResult is one canned SaveMcpServer answer.
type mcpSaveResult struct {
	out *pb.McpSaveOutcome
	err error
}

func (f *fakeDaemon) GetMcpServerDefinition(_ context.Context, name string, forAdd bool) (*pb.McpDefinitionView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mcpDefReads = append(f.mcpDefReads, fmt.Sprintf("%s/%v", name, forAdd))
	if f.mcpDefErr != nil {
		return nil, f.mcpDefErr
	}
	if v, ok := f.mcpViews[name]; ok {
		return v, nil
	}
	return &pb.McpDefinitionView{Name: name, SecretsAvailable: true}, nil
}

func (f *fakeDaemon) SaveMcpServer(ctx context.Context, req *pb.SaveMcpServerRequest) (*pb.McpSaveOutcome, error) {
	f.mu.Lock()
	if f.mcpSaveBlock {
		f.mcpSaves = append(f.mcpSaves, req)
		f.mu.Unlock()
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	defer f.mu.Unlock()
	f.mcpSaves = append(f.mcpSaves, req)
	if len(f.mcpSaveResults) > 0 {
		r := f.mcpSaveResults[0]
		f.mcpSaveResults = f.mcpSaveResults[1:]
		return r.out, r.err
	}
	return &pb.McpSaveOutcome{Name: req.GetName(), State: pb.McpSaveOutcome_REGISTERED, Replaced: !req.GetIsNew()}, nil
}

func (f *fakeDaemon) CancelMcpPendingReplace(_ context.Context, name string, revision uint64) (*pb.CancelMcpPendingReplaceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mcpCancels = append(f.mcpCancels, fmt.Sprintf("%s@%d", name, revision))
	if f.mcpCancelErr != nil {
		return nil, f.mcpCancelErr
	}
	if f.mcpCancelResp != nil {
		return f.mcpCancelResp, nil
	}
	return &pb.CancelMcpPendingReplaceResponse{}, nil
}

func (f *fakeDaemon) RemoveMcpServerSecrets(_ context.Context, name string, secrets []string) (*pb.RemoveMcpServerSecretsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mcpRmSecrets = append(f.mcpRmSecrets, append([]string{name}, secrets...))
	if f.mcpRmErr != nil {
		return nil, f.mcpRmErr
	}
	if f.mcpRmResp != nil {
		return f.mcpRmResp, nil
	}
	return &pb.RemoveMcpServerSecretsResponse{Removed: secrets}, nil
}

func (f *fakeDaemon) AddMcpServer(_ context.Context, req *pb.AddMcpServerRequest) (*pb.McpServer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mcpErr != nil {
		return nil, f.mcpErr
	}
	f.addedMcp = append(f.addedMcp, req)
	srv := &pb.McpServer{Name: req.GetName(), Kind: pb.McpServerKind_MCP_SERVER_KIND_REMOTE, Target: req.GetUrl(), AttachByDefault: req.GetAttachByDefault(), AuthState: pb.McpAuthState_MCP_AUTH_STATE_UNAUTHORIZED}
	if req.GetCommand() != nil {
		srv.Kind, srv.Target, srv.AuthState = pb.McpServerKind_MCP_SERVER_KIND_LOCAL, req.GetCommand().GetCommand(), pb.McpAuthState_MCP_AUTH_STATE_NOT_APPLICABLE
	}
	f.mcpServers = append(f.mcpServers, srv)
	return srv, nil
}

func (f *fakeDaemon) RemoveMcpServer(_ context.Context, name string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mcpErr != nil {
		return nil, f.mcpErr
	}
	f.removedMcp = append(f.removedMcp, name)
	kept := f.mcpServers[:0]
	for _, s := range f.mcpServers {
		if s.GetName() != name {
			kept = append(kept, s)
		}
	}
	f.mcpServers = kept
	return f.mcpNotes, nil
}

func (f *fakeDaemon) CompleteMcpAuthCallback(ctx context.Context, name, callbackURL string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mcpPasted = append(f.mcpPasted, callbackURL)
	return f.mcpPasteErr
}

func (f *fakeDaemon) AuthorizeMcpServer(ctx context.Context, name string, scopes []string, noScope bool, onUpdate func(client.McpAuthUpdate)) (pb.McpAuthState, error) {
	f.mu.Lock()
	f.mcpAuthScopes = append(f.mcpAuthScopes, scopes)
	f.mcpAuthNoScope = append(f.mcpAuthNoScope, noScope)
	frames, gate, state, err := f.mcpAuthFrames, f.mcpAuthGate, f.mcpAuthState, f.mcpErr
	f.mu.Unlock()
	if err != nil {
		return pb.McpAuthState_MCP_AUTH_STATE_UNSPECIFIED, err
	}
	for _, fr := range frames {
		if onUpdate != nil {
			onUpdate(fr)
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return pb.McpAuthState_MCP_AUTH_STATE_UNAUTHORIZED, nil
		}
	}
	f.mu.Lock()
	f.mcpAuthed = append(f.mcpAuthed, name)
	f.mu.Unlock()
	return state, nil
}

func (f *fakeDaemon) SetMcpServerDefault(_ context.Context, name string, on bool) (*pb.McpServer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mcpDefaults = append(f.mcpDefaults, name)
	if f.mcpErr != nil {
		return nil, f.mcpErr
	}
	for _, s := range f.mcpServers {
		if s.GetName() == name {
			s.AttachByDefault = on
			return s, nil
		}
	}
	return nil, errBoom{}
}

func (f *fakeDaemon) SetMcpAttachMode(_ context.Context, mode pb.McpAttachMode) (*pb.McpGatewaySettings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mcpErr != nil {
		return nil, f.mcpErr
	}
	if f.mcpSettings == nil {
		f.mcpSettings = &pb.McpGatewaySettings{}
	}
	f.mcpSettings.DefaultAttachMode = mode
	return f.mcpSettings, nil
}
