package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// SWI-17 (research R14, contracts/jobs-ui.md): `t`/`T` on a sandbox whose agent
// was detached by a daemon restart, on a worker or a plain sandbox.

// detachedSandbox is a running sandbox whose detached agent was last seen in
// state last; worker adds a controller holding an ACTION run.
func detachedSandbox(id string, last pb.AgentStatus, worker bool) *pb.Sandbox {
	sb := &pb.Sandbox{Id: id, DisplayName: "sb-" + id, State: pb.SandboxState_SANDBOX_STATE_RUNNING,
		Agent: &pb.AgentSession{AgentCheck: &pb.AgentCheck{State: pb.AgentCheck_STATE_DETACHED, LastStatus: last,
			LastSeenAt: timestamppb.New(time.Date(2026, 10, 28, 10, 42, 0, 0, time.Local))}}}
	if worker {
		sb.Controller = &pb.SandboxController{OrchestratorId: "o-a", Name: "alpha-bot", Run: &pb.WorkerRun{Id: "run-9", Action: "review-pr", StepRole: pb.StepRole_STEP_ROLE_ACTION}}
	}
	return sb
}

// orphanList is the sandbox list on one fake daemon showing sb.
func orphanList(t testing.TB, sb *pb.Sandbox) (Model, *fakeDaemon) {
	t.Helper()
	d := &fakeDaemon{sandboxes: []*pb.Sandbox{sb}}
	m := withSandboxes(sized(New(d, "/work")), []*pb.Sandbox{sb})
	if m.actionable() == nil {
		// A worker is listed on the Orchestrator Sandboxes tab.
		m, _ = update(m, press("O"))
	}
	if m.actionable().GetId() != sb.GetId() {
		t.Fatalf("selected %q", m.actionable().GetId())
	}
	return m, d
}

func TestDetachedAgentReplaceOnPlainSandbox(t *testing.T) {
	m, d := orphanList(t, detachedSandbox("p1", pb.AgentStatus_AGENT_STATUS_IDLE, false))
	m, cmd := update(m, press("t"))
	if cmd != nil || m.screen != screenConfirm {
		t.Fatalf("t should open the dialog: %v", m.screen)
	}
	v := ansi.Strip(m.View())
	for _, want := range []string{"sb-p1's agent was detached by a daemon restart", "Last seen idle Oct 28 10:42.", "It can't be shown or typed into. Replace it?", "Replacing stops it.", "replace", "wait"} {
		if !strings.Contains(v, want) {
			t.Errorf("dialog missing %q:\n%s", want, v)
		}
	}
	// Idle: Replace is the default, so enter replaces.
	m, cmd = update(m, tea.KeyMsg{Type: tea.KeyEnter})
	m, cmd = update(m, runCmd(cmd))
	if m.status != replacingText {
		t.Errorf("status %q", m.status)
	}
	m, _ = update(m, runCmd(cmd))
	if m.screen != screenTerminal || d.replacedID != "p1" {
		t.Errorf("screen %v replaced %q", m.screen, d.replacedID)
	}
}

func TestDetachedAgentWaitIsDefaultWhenBusy(t *testing.T) {
	for _, last := range []pb.AgentStatus{pb.AgentStatus_AGENT_STATUS_WORKING, pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT} {
		m, d := orphanList(t, detachedSandbox("w1", last, true))
		m, _ = update(m, press("t"))
		v := ansi.Strip(m.View())
		if !strings.Contains(v, "on run-9") || !strings.Contains(v, "Replacing stops it and fails run-9.") {
			t.Errorf("%v: dialog:\n%s", last, v)
		}
		// enter is Wait: nothing is attached.
		mm, cmd := update(m, tea.KeyMsg{Type: tea.KeyEnter})
		if cmd != nil || mm.screen != screenList || d.replacedID != "" || d.attachedID != "" {
			t.Errorf("%v: enter should wait (screen %v)", last, mm.screen)
		}
		// n is Wait too; y replaces.
		if mm, _ := update(m, press("n")); mm.screen != screenList {
			t.Error("n waits")
		}
		mm, cmd = update(m, press("y"))
		mm, cmd = update(mm, runCmd(cmd))
		mm, _ = update(mm, runCmd(cmd))
		if mm.screen != screenTerminal || d.replacedID != "w1" {
			t.Errorf("%v: y should replace", last)
		}
	}
	if s := lastSeenText(&pb.AgentCheck{}); s != "in an unknown state" {
		t.Errorf("unknown last state = %q", s)
	}
	// A setup or cleanup run is not failed by a Replace.
	if failsOnReplace(&pb.WorkerRun{StepRole: pb.StepRole_STEP_ROLE_SETUP}) || !failsOnReplace(&pb.WorkerRun{}) {
		t.Error("failsOnReplace")
	}
}

func TestDetachedAgentReplaceRefusedAndExternal(t *testing.T) {
	m, d := orphanList(t, detachedSandbox("p1", pb.AgentStatus_AGENT_STATUS_IDLE, false))
	d.replaceErr = status.Error(codes.FailedPrecondition, "sandbox is busy; try again")
	m, _ = update(m, press("t"))
	m, cmd := update(m, press("y"))
	m, cmd = update(m, runCmd(cmd))
	m, _ = update(m, runCmd(cmd))
	if m.screen != screenList || m.status != "terminal: sandbox is busy; try again" {
		t.Errorf("busy replace: screen %v status %q", m.screen, m.status)
	}
	// T: the dialog too; Replace stops the orphan, then opens the window.
	d.replaceErr = nil
	m, _ = update(m, press("T"))
	if m.screen != screenConfirm {
		t.Fatalf("T should open the dialog: %v", m.screen)
	}
	m, cmd = update(m, press("y"))
	m, cmd = update(m, runCmd(cmd))
	if m.status != replacingText {
		t.Errorf("status %q", m.status)
	}
	m, _ = update(m, runCmd(cmd))
	if d.replacedID != "p1" || !d.termClosed || !strings.Contains(m.status, "no terminal configured") {
		t.Errorf("external replace: replaced %q closed %v status %q", d.replacedID, d.termClosed, m.status)
	}
	m, _ = update(m, orphanReplacedMsg{sb: m.actionable(), err: errors.New("boom")})
	if m.status != "replace: boom" {
		t.Errorf("failed external replace: %q", m.status)
	}
}

// The record was stale: the daemon refuses beside an orphan and the dialog opens.
func TestDetachedAgentRefusalOpensDialog(t *testing.T) {
	sb := &pb.Sandbox{Id: "p2", DisplayName: "sb-p2", State: pb.SandboxState_SANDBOX_STATE_RUNNING}
	m, d := orphanList(t, sb)
	d.attachErr = status.Error(codes.FailedPrecondition, "agent detached by a daemon restart")
	m, cmd := update(m, press("t"))
	m, _ = update(m, runCmd(cmd))
	if m.screen != screenConfirm || !strings.Contains(ansi.Strip(m.View()), "in an unknown state") || !m.confirm.enterCancels || !m.confirm.yOnly {
		t.Errorf("refusal: screen %v\n%s", m.screen, ansi.Strip(m.View()))
	}
	// Any other refusal shows the daemon's text.
	m, _ = update(m, press("n"))
	d.attachErr = status.Error(codes.FailedPrecondition, "sandbox is busy; try again")
	m, cmd = update(m, press("t"))
	m, _ = update(m, runCmd(cmd))
	if m.status != "terminal: sandbox is busy; try again" {
		t.Errorf("busy: %q", m.status)
	}
	if !isDetachedRefusal(status.Error(codes.FailedPrecondition, detachedRefusal+"; last seen working 10:42")) || isDetachedRefusal(errors.New(detachedRefusal)) {
		t.Error("isDetachedRefusal")
	}
	if c := refusalCheck(detachedSandbox("x", pb.AgentStatus_AGENT_STATUS_IDLE, false)); c.GetLastStatus() != pb.AgentStatus_AGENT_STATUS_IDLE {
		t.Error("refusalCheck keeps the record's check")
	}
}

func TestDetachedAgentCheckingAndCheckFailed(t *testing.T) {
	checking := &pb.Sandbox{Id: "c1", DisplayName: "sb-c1", State: pb.SandboxState_SANDBOX_STATE_RUNNING,
		Agent: &pb.AgentSession{AgentCheck: &pb.AgentCheck{State: pb.AgentCheck_STATE_UNKNOWN}}}
	m, d := orphanList(t, checking)
	m, cmd := update(m, press("t"))
	if cmd != nil || m.screen != screenList || !strings.Contains(m.status, "checking for a detached agent") || d.attachedID != "" {
		t.Errorf("checking: %v %q", m.screen, m.status)
	}
	failed := detachedSandbox("f1", pb.AgentStatus_AGENT_STATUS_IDLE, true)
	failed.Agent.AgentCheck = &pb.AgentCheck{State: pb.AgentCheck_STATE_CHECK_FAILED, Error: "exec timed out"}
	m, d = orphanList(t, failed)
	m, _ = update(m, press("t"))
	v := ansi.Strip(m.View())
	for _, want := range []string{"Can't check sb-f1 for a detached agent", "can't check for a detached agent: exec timed out", "fails run-9", "restart sandbox", "wait"} {
		if !strings.Contains(v, want) {
			t.Errorf("dialog missing %q:\n%s", want, v)
		}
	}
	// Wait is the default; there is no Replace.
	if mm, cmd := update(m, tea.KeyMsg{Type: tea.KeyEnter}); cmd != nil || mm.screen != screenList || strings.Contains(v, "replace") {
		t.Error("enter waits")
	}
	m, cmd = update(m, press("y"))
	if m.busy["f1"] != "restarting" {
		t.Errorf("restart spinner: %v", m.busy)
	}
	m, _ = update(m, runCmd(cmd))
	if strings.Join(d.lifecycle, ",") != "Stop f1,Restart f1" || !strings.Contains(m.status, "restarted sb-f1") {
		t.Errorf("restart: %v status %q", d.lifecycle, m.status)
	}
	// A plain sandbox names no run.
	plain := &pb.Sandbox{Id: "f2", DisplayName: "sb-f2", State: pb.SandboxState_SANDBOX_STATE_RUNNING,
		Agent: &pb.AgentSession{AgentCheck: &pb.AgentCheck{State: pb.AgentCheck_STATE_CHECK_FAILED, Error: "x"}}}
	m, _ = orphanList(t, plain)
	m, _ = update(m, press("T"))
	if v := ansi.Strip(m.View()); !strings.Contains(v, "Restarting ends every process in it.") {
		t.Errorf("plain restart dialog:\n%s", v)
	}
	// A run held for cleanup is not failed by a restart.
	cleaning := detachedSandbox("f3", pb.AgentStatus_AGENT_STATUS_IDLE, true)
	cleaning.Controller.Run.StepRole = pb.StepRole_STEP_ROLE_CLEANUP
	cleaning.Agent.AgentCheck = &pb.AgentCheck{State: pb.AgentCheck_STATE_CHECK_FAILED, Error: "x"}
	m, _ = orphanList(t, cleaning)
	m, _ = update(m, press("t"))
	if v := ansi.Strip(m.View()); !strings.Contains(v, "Restarting ends every process in it.") || strings.Contains(v, "fails run-9") {
		t.Errorf("cleanup restart dialog:\n%s", v)
	}
}

// An idle agent whose run a Replace fails still defaults to Wait: enter never
// fails a finished run.
func TestDetachedAgentWaitIsDefaultWhenReplaceFailsRun(t *testing.T) {
	m, d := orphanList(t, detachedSandbox("w2", pb.AgentStatus_AGENT_STATUS_IDLE, true))
	m, _ = update(m, press("t"))
	if v := ansi.Strip(m.View()); !strings.Contains(v, "Replacing stops it and fails run-9.") {
		t.Fatalf("dialog:\n%s", v)
	}
	if mm, cmd := update(m, tea.KeyMsg{Type: tea.KeyEnter}); cmd != nil || mm.screen != screenList || d.replacedID != "" {
		t.Errorf("enter should wait (screen %v)", mm.screen)
	}
}

// A failed stop or start is reported, and nothing more is done.
func TestRestartSandboxErrors(t *testing.T) {
	failed := &pb.Sandbox{Id: "f3", DisplayName: "sb-f3", State: pb.SandboxState_SANDBOX_STATE_RUNNING,
		Agent: &pb.AgentSession{AgentCheck: &pb.AgentCheck{State: pb.AgentCheck_STATE_CHECK_FAILED}}}
	m, _ := orphanList(t, failed)
	stopErr := &erroringDaemon{fakeDaemon: &fakeDaemon{}, stopErr: errors.New("stop failed")}
	mm, _ := m.confirmRestartUnchecked(failed, stopErr, screenList, failed.GetAgent().GetAgentCheck())
	if msg, ok := mm.(Model).confirm.onConfirm().(errMsg); !ok || !strings.Contains(msg.err.Error(), "stop failed") {
		t.Errorf("stop error: %v", msg)
	}
	startErr := &erroringDaemon{fakeDaemon: &fakeDaemon{}, restartErr: errors.New("start failed")}
	mm, _ = m.confirmRestartUnchecked(failed, startErr, screenList, failed.GetAgent().GetAgentCheck())
	if msg, ok := mm.(Model).confirm.onConfirm().(errMsg); !ok || !strings.Contains(msg.err.Error(), "start failed") {
		t.Errorf("restart error: %v", msg)
	}
}

// erroringDaemon fails Stop or Restart.
type erroringDaemon struct {
	*fakeDaemon
	stopErr, restartErr error
}

func (e *erroringDaemon) Stop(ctx context.Context, id string) (*pb.Sandbox, error) {
	if e.stopErr != nil {
		return nil, e.stopErr
	}
	return e.fakeDaemon.Stop(ctx, id)
}

func (e *erroringDaemon) Restart(ctx context.Context, id string) (*pb.Sandbox, error) {
	if e.restartErr != nil {
		return nil, e.restartErr
	}
	return e.fakeDaemon.Restart(ctx, id)
}

// t on a Jobs run whose worker has a detached agent opens the same dialog and
// returns to Jobs.
func TestDetachedAgentFromJobs(t *testing.T) {
	m, d := stepJobs(t, seqRun("run-x", pb.RunState_RUN_STATE_RUNNING, 3, pb.StepStatus_STEP_STATUS_TURN))
	m.sandboxes[0].Agent = &pb.AgentSession{AgentCheck: &pb.AgentCheck{State: pb.AgentCheck_STATE_DETACHED, LastStatus: pb.AgentStatus_AGENT_STATUS_WORKING}}
	m = overviewAt(t, m, "run-x")
	m, _ = update(m, press("t"))
	if m.screen != screenConfirm || m.confirm.returnTo != screenJobs {
		t.Fatalf("screen %v", m.screen)
	}
	m, cmd := update(m, press("y"))
	m, cmd = update(m, runCmd(cmd))
	m, _ = update(m, runCmd(cmd))
	if m.screen != screenTerminal || d.replacedID != "w-run" || m.term.returnTo != screenJobs {
		t.Errorf("screen %v replaced %q", m.screen, d.replacedID)
	}
}

// The row note carries the detached agent's last state, time and process
// count after the prefix the restart-halt matcher relies on (SWI-25 A6).
func TestOrphanNoteDetail(t *testing.T) {
	sb := detachedSandbox("p1", pb.AgentStatus_AGENT_STATUS_WORKING, false)
	sb.Agent.AgentCheck.Processes = 4
	note, surfaced := orphanNote(sb)
	if !surfaced || note != detachedRefusal+" — t to Replace or Wait (last: working, Oct 28 10:42, 4 procs)" {
		t.Errorf("row note = %q (surfaced %v)", note, surfaced)
	}
	if !isRestartHalt(&pb.Run{Steps: []*pb.RunStep{{}}, StepStatus: pb.StepStatus_STEP_STATUS_HALTED, StepNote: note}) {
		t.Error("the prefix matcher must still match a detailed note")
	}
	sb.Agent.AgentCheck.LastSeenAt = nil
	sb.Agent.AgentCheck.Processes = 0
	if note, _ := orphanNote(sb); note != detachedRefusal+" — t to Replace or Wait (last: working)" {
		t.Errorf("bare row note = %q", note)
	}
}

// `R` on the Workers view (SWI-25 A1) names every idle detached worker, asks,
// and replaces them with one call to their daemon; workers with a run are
// left to `t`; the outcomes are summarised on the view's line.
func TestWorkersViewBulkReplace(t *testing.T) {
	a := &fakeDaemon{orchestrators: []*pb.OrchestratorSummary{orchSummary("o-a", "alpha-bot")}}
	a.orchDetail = &pb.OrchestratorDetail{Summary: a.orchestrators[0], Workers: []*pb.WorkerView{
		{SandboxId: "w-run", HostId: "test-host", DisplayName: "sb-w-run", Availability: pb.WorkerAvailability_WORKER_AVAILABILITY_BUSY, RunId: "run-9", HostReachable: true},
		{SandboxId: "w-idle", HostId: "test-host", DisplayName: "sb-w-idle", Availability: pb.WorkerAvailability_WORKER_AVAILABILITY_FREE, HostReachable: true},
		{SandboxId: "w-busy", HostId: "test-host", DisplayName: "sb-w-busy", Availability: pb.WorkerAvailability_WORKER_AVAILABILITY_FREE, HostReachable: true},
		{SandboxId: "w-clear", HostId: "test-host", DisplayName: "sb-w-clear", Availability: pb.WorkerAvailability_WORKER_AVAILABILITY_FREE, HostReachable: true},
	}}
	m := withSandboxes(sized(New(a, "/work")), []*pb.Sandbox{
		detachedSandbox("w-run", pb.AgentStatus_AGENT_STATUS_WORKING, true),
		detachedSandbox("w-idle", pb.AgentStatus_AGENT_STATUS_IDLE, false),
		detachedSandbox("w-busy", pb.AgentStatus_AGENT_STATUS_WORKING, false),
		runningWorker("w-clear"),
	})
	m, _ = update(m, tea.WindowSizeMsg{Width: 200, Height: 50})
	m = openDetail(t, m)
	if v := m.View(); !strings.Contains(v, "R replace detached") {
		t.Errorf("help line:\n%s", v)
	}
	m, cmd := update(m, press("R"))
	if cmd != nil || m.screen != screenConfirm {
		t.Fatalf("R should ask: screen %v status %q", m.screen, m.orchDetail.status)
	}
	v := ansi.Strip(m.View())
	for _, want := range []string{"Replace 2 detached agents of alpha-bot?", "sb-w-idle, sb-w-busy", "Workers with a run are left alone.", "replace", "wait"} {
		if !strings.Contains(v, want) {
			t.Errorf("confirm missing %q:\n%s", want, v)
		}
	}
	if !m.confirm.enterCancels {
		t.Error("one agent was last seen working: enter waits")
	}
	// Wait leaves everything alone.
	m, _ = update(m, press("n"))
	if m.screen != screenOrchDetail || len(a.bulkReplaced) != 0 {
		t.Fatalf("wait: screen %v calls %v", m.screen, a.bulkReplaced)
	}
	a.bulkOutcomes = []*pb.ReplaceDetachedAgentResponse_Outcome{
		{SandboxId: "w-idle", DisplayName: "sb-w-idle", Result: pb.ReplaceDetachedAgentResponse_RESULT_REPLACED},
		{SandboxId: "w-busy", DisplayName: "sb-w-busy", Result: pb.ReplaceDetachedAgentResponse_RESULT_SKIPPED_BUSY, Error: "sandbox is stopping; try again"},
	}
	m, _ = update(m, press("R"))
	m, cmd = update(m, press("y"))
	// While it runs the view says so, and a second R sends nothing.
	const running = "replacing 2 detached agents…"
	if m.orchDetailStatus() != running || m.bulkReplace.n != 2 || !strings.Contains(ansi.Strip(m.View()), running) {
		t.Errorf("running: status %q flight %+v", m.orchDetailStatus(), m.bulkReplace)
	}
	m2, again := update(m, press("R"))
	if again != nil || m2.screen != screenOrchDetail || !strings.Contains(m2.orchDetail.status, "wait for its summary") {
		t.Errorf("R while running: screen %v status %q", m2.screen, m2.orchDetail.status)
	}
	// The running line is derived, so it outlives esc, re-entry and another
	// status write until the summary lands.
	m2, _ = update(m2, press("esc"))
	if m2.screen == screenOrchDetail {
		t.Fatal("esc should leave the Workers view")
	}
	m2 = openDetail(t, m2)
	if got := m2.orchDetailStatus(); got != running || !strings.Contains(ansi.Strip(m2.View()), running) {
		t.Errorf("re-entered: status %q", got)
	}
	m2.orchDetail.status = "something else"
	if got := m2.orchDetailStatus(); got != "something else" {
		t.Errorf("a status write shows first: %q", got)
	}
	m2.orchDetail.status = ""
	if got := m2.orchDetailStatus(); got != running {
		t.Errorf("cleared status falls back to the running line: %q", got)
	}
	other := m2
	other.orchDetail.id = "o-b"
	if got := other.orchDetailStatus(); got != "" {
		t.Errorf("another orchestrator's view shows no running line: %q", got)
	}
	m, cmd = update(m, runCmd(cmd))
	if m.bulkReplace.n != 0 {
		t.Errorf("the summary ends the flight: %+v", m.bulkReplace)
	}
	if len(a.bulkReplaced) != 1 || strings.Join(a.bulkReplaced[0], ",") != "w-idle,w-busy" {
		t.Fatalf("calls = %v", a.bulkReplaced)
	}
	if m.orchDetail.status != "replaced 1 · skipped 1 (sb-w-busy: busy)" || cmd == nil {
		t.Errorf("summary %q (reload %v)", m.orchDetail.status, cmd != nil)
	}
	// A daemon that can't be reached is named; failures are listed.
	a.bulkErr = errors.New("boom")
	m, _ = update(m, press("R"))
	m, cmd = update(m, press("y"))
	m, _ = update(m, runCmd(cmd))
	if !strings.Contains(m.orchDetail.status, "replaced 0 · not reached: ") || !strings.Contains(m.orchDetail.status, "boom") {
		t.Errorf("unreached summary %q", m.orchDetail.status)
	}
	// A summary for another orchestrator than the open detail's goes on the
	// status line, named, and leaves this view's line alone.
	before := m.orchDetail.status
	m, cmd = update(m, detachedReplacedMsg{orch: bulkReplaceFlight{host: m.orchDetail.host, id: "o-b", name: "beta-bot", n: 1},
		outcomes: []*pb.ReplaceDetachedAgentResponse_Outcome{{DisplayName: "x", Result: pb.ReplaceDetachedAgentResponse_RESULT_REPLACED}}})
	if m.status != "bulk Replace on beta-bot: replaced 1" || m.orchDetail.status != before || cmd != nil {
		t.Errorf("other orchestrator: status %q, detail %q (reload %v)", m.status, m.orchDetail.status, cmd != nil)
	}
	// An R refused on this view while another orchestrator's bulk Replace
	// runs leaves no "replacing…" line once that one's summary lands.
	beta := bulkReplaceFlight{host: m.orchDetail.host, id: "o-b", name: "beta-bot", n: 2}
	m.bulkReplace = beta
	m, cmd = update(m, press("R"))
	if cmd != nil || m.orchDetailStatus() != "replacing 2 detached agents… (beta-bot) — wait for its summary" {
		t.Errorf("R during beta's flight: status %q", m.orchDetailStatus())
	}
	m, _ = update(m, detachedReplacedMsg{orch: beta,
		outcomes: []*pb.ReplaceDetachedAgentResponse_Outcome{{DisplayName: "x", Result: pb.ReplaceDetachedAgentResponse_RESULT_REPLACED}}})
	if got := m.orchDetailStatus(); strings.Contains(got, "replacing") || m.status != "bulk Replace on beta-bot: replaced 1" {
		t.Errorf("after beta's summary: detail %q, status %q", got, m.status)
	}
	if got := replaceSummary(detachedReplacedMsg{outcomes: []*pb.ReplaceDetachedAgentResponse_Outcome{
		{SandboxId: "abcdefghijkl", Result: pb.ReplaceDetachedAgentResponse_RESULT_ERROR, Error: "stop the detached agent: exit 1"},
		{DisplayName: "w2", Result: pb.ReplaceDetachedAgentResponse_RESULT_SKIPPED_RUN}, {DisplayName: "w3", Result: pb.ReplaceDetachedAgentResponse_RESULT_SKIPPED_LIVE_SESSION},
		{DisplayName: "w4", Result: pb.ReplaceDetachedAgentResponse_RESULT_SKIPPED_NOT_DETACHED}, {DisplayName: "w5", Result: pb.ReplaceDetachedAgentResponse_RESULT_UNSPECIFIED, Error: "odd"},
	}}); got != "replaced 0 · skipped 4 (w2: has a run; w3: its agent is live; w4: not detached; w5: odd) · failed 1 (abcdefgh: stop the detached agent: exit 1)" {
		t.Errorf("summary = %q", got)
	}
	// A daemon without the RPC: R is not offered and says why.
	a.noReplace = true
	m = openDetail(t, m)
	if v := m.View(); strings.Contains(v, "R replace detached") {
		t.Error("R is offered against a daemon without bulk Replace")
	}
	m, _ = update(m, press("R"))
	if m.screen != screenOrchDetail || !strings.Contains(m.orchDetail.status, "predates bulk Replace") {
		t.Errorf("old daemon: screen %v status %q", m.screen, m.orchDetail.status)
	}
	a.noReplace = false
	// Nothing idle and detached: R says so.
	a.orchDetail.Workers = a.orchDetail.Workers[:1]
	m = openDetail(t, m)
	m, _ = update(m, press("R"))
	if m.screen != screenOrchDetail || !strings.Contains(m.orchDetail.status, "no idle detached worker") {
		t.Errorf("nothing to replace: screen %v status %q", m.screen, m.orchDetail.status)
	}
}

// SWI-35: the check-failed dialog shows the whole error. A decode failure's
// useful part (the field and type that changed) is at the end, which the old
// 60-column cut hid; the modal wraps the full text instead.
func TestDetachedAgentCheckFailedDialogShowsFullError(t *testing.T) {
	long := "list sandboxes: parse sbx ls --json: json: cannot unmarshal array into Go value of type map[string]json.RawMessage"
	m, _ := orphanList(t, checkFailedSandbox("f9", long))
	m, _ = update(m, press("t"))
	v := ansi.Strip(m.View())
	for _, want := range []string{"can't check for a detached agent: list sandboxes:", "json.RawMessage", "Restart the sandbox, or wait for the check?"} {
		if !strings.Contains(v, want) {
			t.Errorf("dialog missing %q:\n%s", want, v)
		}
	}
	if strings.Contains(modalText(v), "…") {
		t.Errorf("an error that fits was cut:\n%s", v)
	}
}

// SWI-35 review: an error far longer than the screen (a probe's whole stderr)
// is fitted to the rows the terminal leaves and cut in the middle, so on a
// small terminal the warning and the key help stay on screen and the error's
// end is still shown — at the size the dialog opened at and after a resize.
func TestDetachedAgentCheckFailedDialogFitsSmallTerminal(t *testing.T) {
	long := "probe: exit status 1: " + strings.Repeat("bash: line 1: noisy stderr output ", 20) + "THE-TAIL-END"
	if len(long) <= 500 {
		t.Fatalf("error is %d chars, want > 500", len(long))
	}
	// cut: the error is too long for the screen. On a tall one it shows whole:
	// the room, not a constant, bounds it.
	sizes := []struct {
		w, h int
		cut  bool
	}{{60, 24, true}, {80, 20, true}, {40, 20, true}, {100, 40, false}}
	for _, sz := range sizes {
		m, _ := orphanList(t, checkFailedSandbox("f8", long))
		m, _ = update(m, tea.WindowSizeMsg{Width: sz.w, Height: sz.h})
		m, _ = update(m, press("t"))
		check := func(when string, m Model, h int) {
			t.Helper()
			v := ansi.Strip(m.View())
			if n := len(strings.Split(v, "\n")); n > h {
				t.Errorf("%dx%d %s: view is %d rows", sz.w, h, when, n)
			}
			for _, want := range []string{"Restarting ends every process in it.", "y restart sandbox · n/enter/esc wait"} {
				if !strings.Contains(v, want) {
					t.Errorf("%dx%d %s: dialog missing %q:\n%s", sz.w, h, when, want, v)
				}
			}
			// The cut error is hard-wrapped, so its words can span rows.
			for _, want := range []string{"can't check for a detached agent: probe: exit", "THE-TAIL-END"} {
				if !strings.Contains(modalText(v), want) {
					t.Errorf("%dx%d %s: error missing %q:\n%s", sz.w, h, when, want, v)
				}
			}
			if strings.Contains(modalText(v), "…") != sz.cut {
				t.Errorf("%dx%d %s: error cut = %v, want %v:\n%s", sz.w, h, when, !sz.cut, sz.cut, v)
			}
		}
		check("at open", m, sz.h)
		// Shrinking the terminal under the open dialog refits the error.
		m, _ = update(m, tea.WindowSizeMsg{Width: sz.w, Height: sz.h - 4})
		check("after a resize", m, sz.h-4)
	}
}

// modalText is a rendered modal's rows inside its border and padding, joined
// without separators: text hard-wrapped across rows reads as one string.
func modalText(view string) string {
	var b strings.Builder
	for _, l := range strings.Split(view, "\n") {
		i, j := strings.Index(l, "│"), strings.LastIndex(l, "│")
		if i < 0 || j <= i {
			continue
		}
		b.WriteString(strings.TrimRight(strings.TrimPrefix(l[i+len("│"):j], "  "), " "))
	}
	return b.String()
}

func checkFailedSandbox(id, errText string) *pb.Sandbox {
	return &pb.Sandbox{Id: id, DisplayName: "sb-" + id, State: pb.SandboxState_SANDBOX_STATE_RUNNING,
		Agent: &pb.AgentSession{AgentCheck: &pb.AgentCheck{State: pb.AgentCheck_STATE_CHECK_FAILED, Error: errText}}}
}

func TestFitDetail(t *testing.T) {
	if got := fitDetail("p: ", "short", 20, 1); len(got) != 1 || got[0] != "p: short" {
		t.Errorf("fits: %q", got)
	}
	got := fitDetail("p: ", strings.Repeat("x", 100)+"END", 20, 3)
	if len(got) != 3 || !strings.HasPrefix(got[0], "p: x") || !strings.Contains(strings.Join(got, ""), "…") || !strings.HasSuffix(got[2], "END") {
		t.Errorf("cut: %q", got)
	}
	for _, l := range got {
		if ansi.StringWidth(l) > 20 {
			t.Errorf("line wider than 20: %q", l)
		}
	}
	// A prefix that alone is taller than the room shows what fits of it.
	if got := fitDetail(strings.Repeat("prefix ", 10), "text", 10, 2); len(got) != 2 {
		t.Errorf("prefix too tall: %q", got)
	}
	// SWI-35 review: text that word-wraps one row too tall but fits once
	// hard-wrapped is shown whole, not cut with a "…" that removes nothing (or
	// one character). Word wrap needs 5 rows at these widths, hard wrap 4.
	const prefix = "can't check for a detached agent: "
	const decode = "list sandboxes: can't read this sandbox's entry: json: cannot unmarshal number into Go struct field .status of type string"
	for _, width := range []int{40, 39} {
		got := fitDetail(prefix, decode, width, 4)
		if len(got) != 4 || strings.Join(got, "") != prefix+decode {
			t.Errorf("width %d: hard-wrap fit not whole: %q", width, got)
		}
	}
}

// SWI-35 review: a "…" from fitDetail always marks text left out — the whole
// text didn't fit even hard-wrapped — and every result stays within the width
// and the rows.
func TestFitDetailCutsOnlyWhatDoesNotFit(t *testing.T) {
	const prefix = "can't check for a detached agent: "
	texts := []string{
		"list sandboxes: can't read this sandbox's entry: json: cannot unmarshal number into Go struct field .status of type string",
		"probe: exit status 1: " + strings.Repeat("bash: line 1: noisy stderr output ", 8) + "THE-TAIL-END",
		"wide 日本語のエラー " + strings.Repeat("寿司 sushi ", 20) + "end",
	}
	for _, text := range texts {
		for width := 36; width <= 75; width++ {
			for rows := 1; rows <= 8; rows++ {
				got := fitDetail(prefix, text, width, rows)
				if len(got) > rows {
					t.Fatalf("%dx%d: %d rows: %q", width, rows, len(got), got)
				}
				for _, l := range got {
					if ansi.StringWidth(l) > width {
						t.Fatalf("%dx%d: row wider than %d: %q", width, rows, width, l)
					}
				}
				whole := len(strings.Split(ansi.Hardwrap(prefix+text, width, true), "\n")) <= rows
				if cut := strings.Contains(strings.Join(got, ""), "…"); cut == whole {
					t.Errorf("%dx%d: cut = %v though the whole text fits hard-wrapped = %v: %q", width, rows, cut, whole, got)
				}
			}
		}
	}
}

// SWI-35 review: a huge error (a probe's whole stderr, up to ~64 KB) is
// bounded once when the dialog opens, keeping its start and end, so each
// frame fits a few KB rather than all of it.
func TestBoundDetail(t *testing.T) {
	short := strings.Repeat("x", maxDetailWidth)
	if got := boundDetail(short); got != short {
		t.Errorf("text at the bound was cut")
	}
	huge := "probe: exit status 1: START " + strings.Repeat("stderr noise ", 64<<10/13) + "THE-TAIL-END"
	got := boundDetail(huge)
	if w := ansi.StringWidth(got); w != maxDetailWidth+1 {
		t.Errorf("bounded width %d, want %d", w, maxDetailWidth+1)
	}
	if !strings.HasPrefix(got, "probe: exit status 1: START ") || !strings.HasSuffix(got, "THE-TAIL-END") || strings.Count(got, "…") != 1 {
		t.Errorf("bounded text lost its ends or has more than one cut: %q…%q", got[:40], got[len(got)-40:])
	}
	// No later fit's cut reaches the bound's "…": at most one shows.
	for rows := 1; rows <= 100; rows++ {
		if n := strings.Count(strings.Join(fitDetail("p: ", got, 68, rows), ""), "…"); n != 1 {
			t.Fatalf("%d rows: %d cuts shown", rows, n)
		}
	}

	m, _ := orphanList(t, checkFailedSandbox("f7", huge))
	m, _ = update(m, tea.WindowSizeMsg{Width: 100, Height: 40})
	m, _ = update(m, press("t"))
	if m.screen != screenConfirm || ansi.StringWidth(m.confirm.detail) != maxDetailWidth+1 {
		t.Fatalf("dialog detail not bounded at open: screen %v, %d columns", m.screen, ansi.StringWidth(m.confirm.detail))
	}
	v := ansi.Strip(m.View())
	for _, want := range []string{"can't check for a detached agent: probe: exit status 1: START", "THE-TAIL-END", "y restart sandbox · n/enter/esc wait"} {
		if !strings.Contains(modalText(v), want) && !strings.Contains(v, want) {
			t.Errorf("dialog missing %q:\n%s", want, v)
		}
	}
}

// BenchmarkConfirmModalHugeDetail is one frame of the check-failed dialog
// with a ~64 KB error (SWI-35 review: ~6.9 ms before the bound).
func BenchmarkConfirmModalHugeDetail(b *testing.B) {
	huge := "probe: exit status 1: " + strings.Repeat("stderr noise ", 64<<10/13) + "THE-TAIL-END"
	m, _ := orphanList(b, checkFailedSandbox("f6", huge))
	m, _ = update(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m, _ = update(m, press("t"))
	b.ResetTimer()
	for b.Loop() {
		_ = m.confirmModal()
	}
}
