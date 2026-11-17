package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	swb "github.com/jamesclark123/switchboard/libs/switchboard-proto"
	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
	termview "github.com/jamesclark123/switchboard/libs/switchboard-termview"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/agent"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/registry"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/sandbox"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/terminal"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Step delivery (SWI-17, contracts/worker-step.md): DeliverWorkerStep types one
// step of a run's sequence into the worker's agent and runs its submit check
// here, next to the hooks and the screen, then returns what it saw. The guard
// commits nothing unless every check passes, so a refused step is never taken
// for a typed one; the recorded send number (step_index) only grows, so no
// step is typed twice. The orchestrator owns the sequence (research R3).

// StepTap opens a sandbox's hook tap (agent.HookServer.Tap).
type StepTap interface {
	Tap(sandboxID string) (<-chan agent.HookEvent, func())
}

// StepScreen is the agent screen as the step path reads it (terminal.Registry):
// it never starts an agent.
type StepScreen interface {
	// Screen returns the sandbox's screen, whether it is stale, and ok = false
	// when there is none. It creates nothing.
	Screen(sandboxID string) (lines []termview.Line, stale, ok bool)
	// EnsureScreen gives a live agent a broadcaster with a screen, creating the
	// broadcaster only over the live session (BroadcasterExisting).
	EnsureScreen(sandboxID string) error
	// RequestRepaint asks for the lazy repaint nudge of a stale screen.
	RequestRepaint(sandboxID string) bool
}

// StepTyper types into a sandbox's live agent (agent.Registry).
type StepTyper interface {
	TypeStep(sandboxID string, spec *pb.AgentSpec, text string) (time.Time, error)
	RePress(sandboxID string, n int) error
}

// StepClock is the submit check's clock.
type StepClock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// stepTiming holds the submit check's bounds (constants.go); tests shorten them.
type stepTiming struct {
	window     time.Duration
	rePresses  int
	modalGrace time.Duration
	extension  time.Duration
	poll       time.Duration
}

var defaultStepTiming = stepTiming{
	window: submitWindow, rePresses: submitRePresses, modalGrace: modalGrace, extension: stepExtension, poll: stepPoll,
}

// termScreen adapts the terminal registry to StepScreen.
type termScreen struct{ t *terminal.Registry }

func (a termScreen) Screen(id string) ([]termview.Line, bool, bool) { return a.t.Screen(id) }
func (a termScreen) RequestRepaint(id string) bool                  { return a.t.RequestRepaint(id) }
func (a termScreen) EnsureScreen(id string) error {
	if _, err := a.t.BroadcasterExisting(id); err != nil {
		return err
	}
	a.t.EnableScreen(id)
	return nil
}

// SetHookTap wires the hook tap the submit check listens on.
func (s *Service) SetHookTap(t StepTap) { s.tap = t }

// OrphanReaper stops a sandbox's detached agent (sandbox.Manager.ReapOrphan).
type OrphanReaper interface {
	ReapOrphan(ctx context.Context, id string, mode sandbox.ReapMode) error
}

// SetOrphanReaper registers who stops a detached agent for a restart halt's R
// (SWI-17, research R14).
func (s *Service) SetOrphanReaper(r OrphanReaper) { s.reaper = r }

// SetRuntimeLock registers the sandbox runtime read hold the gateway's
// `sbx mcp load` takes (SWI-26, sandbox.Manager.HoldRuntimeRead): refused
// while a stop, restart, refresh or kit attach holds the sandbox, and cancelled
// when one asks for it, which leaves the load to that operation's bring-up.
func (s *Service) SetRuntimeLock(fn func(ctx context.Context, sandboxID string) (held context.Context, unlock func(), err error)) {
	s.gw.holdRuntime = fn
}

// restartAgent serves a restart halt's R (DeliverWorkerStep.restart, research
// R14): the detached agent is stopped (sandbox.ReapRestart: no EXITED, the
// fresh agent's STARTING follows), then a fresh agent is started, and the
// call is refused while it starts. A failed stop starts nothing.
func (s *Service) restartAgent(ctx context.Context, sandboxID string) error {
	if s.reaper == nil {
		return fmt.Errorf("%w: detached agents are not handled here", ErrPrecondition)
	}
	if err := s.reaper.ReapOrphan(ctx, sandboxID, sandbox.ReapRestart); err != nil && !errors.Is(err, sandbox.ErrNothingToStop) {
		return fmt.Errorf("%w: %v", ErrPrecondition, err)
	}
	if err := s.startAgentErr(sandboxID); err != nil {
		return fmt.Errorf("%w: %v", ErrPrecondition, err)
	}
	return fmt.Errorf("%w: agent is starting", ErrPrecondition)
}

// restartHalt reports whether a run is halted by an owning-daemon restart
// (research R14), as the orchestrator writes it: halted, with the detached
// note, or the note it writes once R was pressed.
func restartHalt(run *pb.WorkerRun) bool {
	note := run.GetStepNote()
	return run.GetHalted() && (strings.Contains(note, orphanNote) || strings.HasPrefix(note, restartingNote))
}

// The orchestrator's restart-halt notes (orchestrator/sequence.go).
const (
	orphanNote     = "agent detached by a daemon restart"
	restartingNote = "restarting"
)

func (s *Service) stepScreen() StepScreen {
	if s.screen != nil {
		return s.screen
	}
	if s.terms != nil {
		return termScreen{s.terms}
	}
	return nil
}

func (s *Service) stepTyper() StepTyper {
	if s.typer != nil {
		return s.typer
	}
	return s.agents
}

// The fixed sets a built-in's expect must be in (research R13).
var (
	modelFamilies = map[string]bool{"opus": true, "fable": true, "sonnet": true, "haiku": true}
	effortLevels  = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true, "auto": true}
)

// builtinText derives what a step types (contracts/worker-step.md §2): for
// MODEL, EFFORT and CLEAR the command from kind + expect, never step.text;
// for CUSTOM the text as is. ACTION_PROMPT is framed once the guard knows the
// orchestrator's name. INVALID_ARGUMENT for an expect outside the fixed sets:
// a MODEL expect is a family (`/model fable`) or a model's display name
// (SWI-34, "Fable 5.1"), typed by its ID (`/model claude-fable-5-1`) from the
// catalog or, for a name the catalog lacks, by the ID rule, so the command is
// never more than `/model claude-<letters>-<digits>[-<digits>]`. (The refusal's
// wording differs from a daemon's before SWI-34, which the orchestrator tells
// apart: orchestrator.legacyModelRefusal.)
func builtinText(step *pb.RunStep) (string, error) {
	expect := strings.ToLower(strings.TrimSpace(step.GetExpect()))
	switch step.GetKind() {
	case pb.StepKind_STEP_KIND_MODEL:
		if modelFamilies[expect] {
			return "/model " + expect, nil
		}
		if m, ok := swb.ModelByDisplay(expect); ok {
			return "/model " + m.ID, nil
		}
		if id := swb.ModelIDFromDisplay(expect); id != "" {
			return "/model " + id, nil
		}
		return "", fmt.Errorf("%w: model %q is neither a family (opus, fable, sonnet, haiku) nor a model name (Fable 5.1)", ErrInvalid, step.GetExpect())
	case pb.StepKind_STEP_KIND_EFFORT:
		if !effortLevels[expect] {
			return "", fmt.Errorf("%w: effort %q is not one of low, medium, high, xhigh, max, auto", ErrInvalid, step.GetExpect())
		}
		return "/effort " + expect, nil
	case pb.StepKind_STEP_KIND_CLEAR:
		return "/clear", nil
	case pb.StepKind_STEP_KIND_CUSTOM, pb.StepKind_STEP_KIND_ACTION_PROMPT:
		if strings.TrimSpace(step.GetText()) == "" {
			return "", fmt.Errorf("%w: the step has no text", ErrInvalid)
		}
		return step.GetText(), nil
	}
	return "", fmt.Errorf("%w: unknown step kind %s", ErrInvalid, step.GetKind())
}

// screenResyncing is the note of a step left unknown by a stale screen.
const screenResyncing = "screen resyncing"

// OtherPromptNote is the note of a step left unknown by another prompt. The
// orchestrator reads it too: it keeps it as a built-in's reason to halt.
const OtherPromptNote = "another prompt was submitted"

// readSpec is the expected read-back of a built-in.
type readSpec struct {
	kind   pb.StepKind
	text   string // what was typed (the echo to look for)
	expect string // lower-cased; MODEL: family ("opus") or model name ("fable 5.1", SWI-34: see modelName); EFFORT: level
	// transcript is the screen's transcript just before typing: what was on it
	// then is no echo or reply of this send (agent.Added).
	transcript []string
}

// stepCheck is one step's submit check.
type stepCheck struct {
	id          string
	read        readSpec
	sentAt      time.Time // the Enter: reports from before it belong to something else
	recorded    time.Time // step_sent_at as committed, the time every answer carries
	tap         <-chan agent.HookEvent
	priorSessID string // the session recorded before typing (Clear, T046)
}

// DeliverStep serves DeliverWorkerStep (contracts/worker-step.md).
func (s *Service) DeliverStep(ctx context.Context, req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
	text, err := builtinText(req.GetStep())
	if err != nil {
		return nil, err
	}
	if s.agents == nil {
		return nil, fmt.Errorf("%w: agent registry not configured", ErrPrecondition)
	}
	if req.GetCheckOnly() {
		return s.checkOnly(ctx, req, text)
	}
	id := req.GetSandboxId()
	// 1. The screen, read without creating anything: only a live agent's
	// broadcaster is ensured (and given a screen).
	live, ready := s.agents.Live(id), s.agents.Ready(id)
	lines, stale, screenOK := s.readScreen(id, live)

	var (
		name, priorSess string
		recordedFirst   bool
		recorded        time.Time // step_sent_at as committed: the answer's sent_at, so a retry compares like with like
		prev            *pb.WorkerRun
		startFirst      bool
		restart         bool
	)
	kind := req.GetStep().GetKind()
	sb, err := s.reg.Update(id, func(x *pb.Sandbox) error {
		c := x.GetController()
		run := c.GetRun()
		switch {
		case x.GetState() != pb.SandboxState_SANDBOX_STATE_RUNNING:
			return fmt.Errorf("%w: sandbox is %s", ErrPrecondition, strings.ToLower(strings.TrimPrefix(x.GetState().String(), "SANDBOX_STATE_")))
		case c == nil || c.GetOrchestratorId() != req.GetOrchestratorId():
			return fmt.Errorf("%w: not this orchestrator's worker", ErrPrecondition)
		case req.GetRestart():
			// R on a step halted by an owning-daemon restart (research R14):
			// the orphan is stopped and a fresh agent started below, and this
			// call is refused while it starts. Nothing is recorded.
			if run == nil || run.GetId() != req.GetRunId() || !restartHalt(run) {
				return fmt.Errorf("%w: not a restart halt", ErrPrecondition)
			}
			restart = true
			return fmt.Errorf("%w: agent is starting", ErrPrecondition)
		case req.GetFirst() && run != nil && run.GetId() != req.GetRunId():
			return fmt.Errorf("%w: run %s is already on this sandbox", ErrPrecondition, run.GetId())
		case !req.GetFirst() && (run == nil || run.GetId() != req.GetRunId()):
			return fmt.Errorf("%w: run moved", ErrPrecondition)
		}
		if err := checkSendNumber(run, req); err != nil {
			return err
		}
		switch {
		case !live:
			if req.GetFirst() && run.GetHold() == pb.WorkerHold_WORKER_HOLD_NONE {
				startFirst = true
				return fmt.Errorf("%w: agent is starting", ErrPrecondition)
			}
			return fmt.Errorf("%w: no live agent", ErrPrecondition)
		case !ready:
			return fmt.Errorf("%w: agent is starting", ErrPrecondition)
		case x.GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_IDLE:
			// WAITING is not at a prompt for a step either.
			return fmt.Errorf("%w: agent is %s", ErrPrecondition, strings.ToLower(strings.TrimPrefix(x.GetAgent().GetStatus().String(), "AGENT_STATUS_")))
		}
		if err := checkInputBox(lines, stale, screenOK); err != nil {
			return err
		}
		// Every check passed: commit.
		if run == nil {
			run = &pb.WorkerRun{Id: req.GetRunId(), Action: req.GetAction()}
			c.Run = run
			recordedFirst = true
		} else {
			prev = proto.Clone(run).(*pb.WorkerRun)
		}
		run.StepRole = req.GetStep().GetRole()
		run.StepIndex = req.GetStepIndex()
		recorded = s.now()
		run.StepSentAt = timestamppb.New(recorded)
		run.Halted = false
		name, priorSess = c.GetName(), x.GetAgent().GetSessionId()
		x.UpdatedAt = timestamppb.New(s.now())
		return nil
	})
	if err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			return nil, fmt.Errorf("%w: sandbox %s", ErrNotFound, id)
		}
		if restart {
			return nil, s.restartAgent(ctx, id)
		}
		if startFirst {
			if serr := s.startAgentErr(id); serr != nil {
				return nil, gateRefusal(serr)
			}
		}
		if stale {
			s.stepScreen().RequestRepaint(id)
		}
		return nil, err
	}
	s.mgr.Emit(sb)

	// 2. Type, with the tap already open so no report is missed.
	if kind == pb.StepKind_STEP_KIND_ACTION_PROMPT {
		text = Frame(name, req.GetRunId(), req.GetAction(), text)
	}
	tap, cancel := s.openTap(id)
	defer cancel()
	// The transcript comes from a read just before typing where it can be had,
	// not the guard's: a reply drawn since then belongs to an earlier turn.
	if l, st, ok := s.stepScreen().Screen(id); ok && !st {
		lines = l
	}
	read := readSpec{
		kind: kind, text: text, expect: strings.ToLower(strings.TrimSpace(req.GetStep().GetExpect())),
		transcript: agent.TranscriptTexts(lines),
	}
	sentAt, err := s.stepTyper().TypeStep(id, sb.GetAgent().GetSpec(), text)
	if err != nil {
		s.rollbackStep(id, req.GetRunId(), req.GetStepIndex(), recordedFirst, prev)
		return nil, fmt.Errorf("deliver step to %s: %w", id, err)
	}
	// 3. The submit check.
	return s.submitCheck(ctx, stepCheck{id: id, read: read, sentAt: sentAt, recorded: recorded, tap: tap, priorSessID: priorSess}), nil
}

// readScreen reads the sandbox's screen for the guard: a live agent gets a
// broadcaster and a screen if it has none (a screen just enabled reads as no
// box until the agent repaints, and the orchestrator retries); nothing is
// created for a sandbox with no live agent.
func (s *Service) readScreen(id string, live bool) ([]termview.Line, bool, bool) {
	scr := s.stepScreen()
	if scr == nil {
		return nil, false, false
	}
	if live {
		if err := scr.EnsureScreen(id); err != nil {
			s.logf("[worker] step %s: agent screen: %v", id, err)
		}
	}
	return scr.Screen(id)
}

// checkSendNumber is guard 3a: a send number only grows (a skipped step leaves
// a gap), and an equal one is a retry, allowed only while the run is halted,
// or for Clear while the run is held for the developer. Under that hold every
// other step is dropped cleanup.
func checkSendNumber(run *pb.WorkerRun, req *pb.DeliverWorkerStepRequest) error {
	if run == nil {
		return nil
	}
	isClear := req.GetStep().GetKind() == pb.StepKind_STEP_KIND_CLEAR
	held := run.GetHold() == pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER
	if held && (!isClear || !req.GetRetry()) {
		// Not ALREADY_EXISTS: the step was never typed.
		return fmt.Errorf("%w: cleanup dropped", ErrPrecondition)
	}
	if run.GetStepSentAt() == nil {
		return nil // nothing typed for this run yet
	}
	idx, rec := req.GetStepIndex(), run.GetStepIndex()
	if idx > rec || (idx == rec && req.GetRetry() && (run.GetHalted() || (isClear && held))) {
		return nil
	}
	return fmt.Errorf("%w: step already sent", ErrStepSent)
}

// checkInputBox is guard 6: the input box is on screen, ready and empty, with no
// turn running on screen. The box reads empty and ready during a turn, and with
// its hooks lost the agent's record still says IDLE (SWI-28).
func checkInputBox(lines []termview.Line, stale, ok bool) error {
	switch {
	case !ok:
		return fmt.Errorf("%w: not at an input box", ErrPrecondition)
	case stale:
		return fmt.Errorf("%w: screen resyncing", ErrPrecondition)
	}
	text, present, ready := agent.InputBox(lines)
	switch {
	case !present || !ready:
		return fmt.Errorf("%w: not at an input box", ErrPrecondition)
	case strings.TrimSpace(text) != "":
		return fmt.Errorf("%w: input box not empty", ErrPrecondition)
	case agent.TurnRunning(lines):
		return fmt.Errorf("%w: a turn is running on screen", ErrPrecondition)
	}
	return nil
}

func (s *Service) openTap(id string) (<-chan agent.HookEvent, func()) {
	if s.tap == nil {
		return nil, func() {}
	}
	return s.tap.Tap(id)
}

// rollbackStep undoes the guard's record of a step that could not be typed:
// the run it recorded for a first step, otherwise its send. Only while the
// record still holds this send. The reverted record is emitted, as the commit
// was.
func (s *Service) rollbackStep(id, runID string, idx int32, recordedFirst bool, prev *pb.WorkerRun) {
	sb, err := s.reg.Update(id, func(x *pb.Sandbox) error {
		c := x.GetController()
		run := c.GetRun()
		if run.GetId() != runID || run.GetStepIndex() != idx {
			return nil
		}
		if recordedFirst {
			c.Run = nil
			return nil
		}
		run.StepRole, run.StepIndex, run.StepSentAt, run.Halted = prev.GetStepRole(), prev.GetStepIndex(), prev.GetStepSentAt(), prev.GetHalted()
		return nil
	})
	if err != nil {
		s.logf("[worker] step %s: rollback: %v", id, err)
		return
	}
	s.mgr.Emit(sb)
}

func notAccepted(note string, sentAt time.Time) *pb.DeliverWorkerStepResponse {
	r := &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_NOT_ACCEPTED, Note: note}
	if !sentAt.IsZero() {
		r.SentAt = timestamppb.New(sentAt)
	}
	return r
}

// submitCheck watches a typed step until it is classified (contracts/
// worker-step.md §3): hook events from the tap as they arrive, and the screen
// every poll. It holds no registry lock while it waits. A cancelled call ends
// it UNCONFIRMED (typed, not confirmed), with no further re-press.
func (s *Service) submitCheck(ctx context.Context, c stepCheck) *pb.DeliverWorkerStepResponse {
	t, clock, scr := s.timing, s.clock, s.stepScreen()
	deadline := c.sentAt.Add(t.window)
	extension := t.extension // one extension per check, shared (§6)
	presses := 0
	var (
		modalSince       time.Time
		turn, needsInput bool
		submitAt         time.Time
		clearEv          *agent.HookEvent
	)
	take := func(ev agent.HookEvent) {
		switch {
		case ev.At.Before(c.sentAt):
			// A report from before the Enter belongs to something else.
		case s.otherPromptSince(c):
			// Another prompt was submitted: this report may be its turn's.
		case ev.Event == "UserPromptSubmit":
			turn = true
			if submitAt.IsZero() {
				submitAt = ev.At
			}
		case ev.Event == "PreToolUse":
			turn = true
		case ev.Event == "Notification" && ev.NeedsInput:
			needsInput = true
		case ev.Event == "SessionStart" && ev.Source == "clear" && clearEv == nil:
			e := ev
			clearEv = &e // evidence for Clear's read-back, never a turn start
		}
	}
	resp := func(o pb.StepOutcome) *pb.DeliverWorkerStepResponse {
		r := &pb.DeliverWorkerStepResponse{Outcome: o, SentAt: timestamppb.New(c.recorded)}
		if !submitAt.IsZero() {
			r.SubmitAt = timestamppb.New(submitAt)
		}
		return r
	}
	for {
	drain:
		for {
			select {
			case ev := <-c.tap:
				take(ev)
			default:
				break drain
			}
		}
		switch {
		case turn:
			return resp(pb.StepOutcome_STEP_OUTCOME_MODEL_TURN)
		case needsInput:
			return resp(pb.StepOutcome_STEP_OUTCOME_MODEL_TURN_INPUT_ONLY)
		case ctx.Err() != nil:
			r := resp(pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED)
			r.Note = "cancelled"
			return r
		}
		now := clock.Now()
		var lines []termview.Line
		stale, ok := false, false
		if scr != nil {
			lines, stale, ok = scr.Screen(c.id)
		}
		if stale {
			scr.RequestRepaint(c.id)
		}
		switch {
		case ok && !stale && agent.ModalOpen(lines):
			// A picker, or a skill's own dialog whose needs-input report may
			// still be on its way: wait for it, pressing nothing (FR-206d).
			if modalSince.IsZero() {
				modalSince = now
			}
			if now.Sub(modalSince) >= t.modalGrace {
				return notAccepted("picker opened", c.recorded)
			}
		case now.Before(deadline):
			modalSince = time.Time{}
		case stale:
			// Unknown, never a halt on its own (research R2).
			if extension <= 0 {
				r := resp(pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED)
				r.Note = screenResyncing
				return r
			}
			deadline, extension = now.Add(extension), 0
		case !ok:
			return notAccepted("not at an empty input box", c.recorded)
		default:
			modalSince = time.Time{}
			text, present, ready := agent.InputBox(lines)
			switch {
			case present && agent.StepInBox(text, c.read.text):
				if presses >= t.rePresses {
					return notAccepted("text still in the input box", c.recorded)
				}
				if err := s.stepTyper().RePress(c.id, presses); err != nil {
					return notAccepted("text still in the input box", c.recorded)
				}
				s.logf("[worker] step %s: still in the input box; pressing Enter again (%d/%d)", c.id, presses+1, t.rePresses)
				presses++
				deadline = now.Add(t.window)
			case s.otherPromptSince(c):
				// The screen and status may be that prompt's too. Typed, not
				// classified: the orchestrator resolves it by evidence (research R8).
				r := resp(pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED)
				r.Note = OtherPromptNote
				return r
			case present && ready && strings.TrimSpace(text) == "" && s.agentIdle(c.id):
				if c.read.kind == pb.StepKind_STEP_KIND_ACTION_PROMPT && !s.actionTurnSeen(c, lines) {
					// The turn hook may be lost: typed, not classified, and the
					// orchestrator resolves it by evidence (research R8).
					r := resp(pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED)
					r.Note = "no turn evidence"
					return r
				}
				if note, passed := s.readBack(c, lines, clearEv, extension); !passed {
					if note == screenResyncing {
						r := resp(pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED)
						r.Note = note
						return r
					}
					return notAccepted(note, c.recorded)
				}
				return resp(pb.StepOutcome_STEP_OUTCOME_AGENT_LOCAL)
			default:
				return notAccepted("not at an empty input box", c.recorded)
			}
		}
		select {
		case ev := <-c.tap:
			take(ev)
		case <-clock.After(t.poll):
		case <-ctx.Done():
		}
	}
}

// agentIdle reports whether the sandbox's agent is recorded IDLE.
func (s *Service) agentIdle(id string) bool {
	sb, err := s.reg.Get(id)
	return err == nil && sb.GetAgent().GetStatus() == pb.AgentStatus_AGENT_STATUS_IDLE
}

// otherPromptSince reports whether a prompt other than the step was submitted
// since step_sent_at, and not followed by the step's own: as for the orchestrator
// (research R8), nothing then counts as this step's evidence. The hook server
// writes the record before it publishes the event.
func (s *Service) otherPromptSince(c stepCheck) bool {
	sb, err := s.reg.Get(c.id)
	if err != nil || sb.GetAgent().GetLastOtherSubmitAt() == nil {
		return false
	}
	return sb.GetAgent().GetLastOtherSubmitAt().AsTime().After(c.recorded)
}

// actionTurnSeen reports positive evidence that the action prompt started a turn
// whose hooks never arrived (contracts/worker-step.md §3): the turn running on
// screen, a turn end recorded since the Enter, or an assistant reply added to the
// transcript since it was typed (not when the transcript can't be matched to the
// one before typing). An empty box alone never finishes the action prompt.
func (s *Service) actionTurnSeen(c stepCheck, lines []termview.Line) bool {
	if agent.TurnRunning(lines) {
		return true
	}
	if added, aligned := agent.Added(c.read.transcript, agent.Transcript(lines)); aligned && agent.LastReply(added) >= 0 {
		return true
	}
	sb, err := s.reg.Get(c.id)
	return err == nil && sb.GetAgent().GetLastTurnEndAt() != nil && sb.GetAgent().GetLastTurnEndAt().AsTime().After(c.sentAt)
}

// readBack checks a step that ended agent-local (contracts/worker-step.md §3):
// Model and Effort by the confirmation under an echo of the command added
// since it was typed, Clear by a new session; a custom step needs nothing more,
// and the action prompt has shown its turn (actionTurnSeen). note is what was
// seen when it fails. budget is what is left of the check's one extension, which
// Clear's screen poll shares.
func (s *Service) readBack(c stepCheck, lines []termview.Line, clearEv *agent.HookEvent, budget time.Duration) (note string, ok bool) {
	switch c.read.kind {
	case pb.StepKind_STEP_KIND_MODEL, pb.StepKind_STEP_KIND_EFFORT:
		return confirmed(c.read, lines)
	case pb.StepKind_STEP_KIND_CLEAR:
		if clearEv == nil {
			return "no new session after /clear", false
		}
		return s.clearCorroborated(c, *clearEv, budget)
	}
	return "", true
}

// confirmed reads a Model or Effort confirmation under a new echo. A transcript
// that can't be matched to the one before typing (it was rewrapped, or r has none:
// check_only) leaves the last echo to read.
func confirmed(r readSpec, lines []termview.Line) (string, bool) {
	if added, aligned := agent.Added(r.transcript, agent.Transcript(lines)); aligned && agent.LastEcho(added, r.text) < 0 {
		return "no confirmation", false
	}
	line, ok := agent.ConfirmationAfter(lines, r.text)
	if !ok {
		return "no confirmation", false
	}
	pass := false
	if r.kind == pb.StepKind_STEP_KIND_MODEL {
		pass = agent.ModelConfirmed(line, modelName(r.expect))
	} else {
		pass = agent.EffortConfirmed(line, r.expect)
	}
	if !pass {
		return line, false
	}
	return "", true
}

// modelName is the name a MODEL step's expect, lower-cased, reads back as: a
// model's display name (SWI-34; the catalog's, else the ID rule's), else the
// family capitalised.
func modelName(expect string) string {
	if m, ok := swb.ModelByDisplay(expect); ok {
		return m.Display
	}
	if id := swb.ModelIDFromDisplay(expect); id != "" {
		return swb.ModelDisplayFromID(id)
	}
	if expect == "" {
		return ""
	}
	return strings.ToUpper(expect[:1]) + expect[1:]
}

// clearCorroborated reports whether a clear SessionStart passes Clear's
// read-back (research R13). The tap only carries the main agent's events (the
// current generation's token and its main PID); on top of that the event must
// name a session other than the one recorded before typing (c.priorSessID),
// and the daemon's own screen must show the post-clear state (PostClear),
// polled for up to clearSettle, within what is left of the check's extension.
// A screen still stale then is unknown, never a failed read-back (research R2).
func (s *Service) clearCorroborated(c stepCheck, ev agent.HookEvent, budget time.Duration) (note string, ok bool) {
	const noSession = "no new session after /clear"
	scr := s.stepScreen()
	if ev.SessionID == "" || ev.SessionID == c.priorSessID || scr == nil {
		return noSession, false
	}
	until := s.clock.Now().Add(max(min(clearSettle, budget), 0))
	for {
		note = noSession
		switch lines, stale, ok := scr.Screen(c.id); {
		case stale:
			scr.RequestRepaint(c.id)
			note = screenResyncing
		case ok && agent.PostClear(lines):
			return "", true
		}
		if !s.clock.Now().Before(until) {
			return note, false
		}
		<-s.clock.After(s.timing.poll)
	}
}

// checkOnly is the restart resolution's read-back (contracts/worker-step.md §4):
// guard checks 1–2 only, nothing recorded or typed, for MODEL, EFFORT and
// CLEAR against the current screen and recorded evidence. With no live agent
// it creates nothing. A screen still stale after the lazy repaint is
// UNCONFIRMED, never a not-accepted on a stale read alone (research R2).
func (s *Service) checkOnly(_ context.Context, req *pb.DeliverWorkerStepRequest, text string) (*pb.DeliverWorkerStepResponse, error) {
	id := req.GetSandboxId()
	sb, err := s.reg.Get(id)
	if err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			return nil, fmt.Errorf("%w: sandbox %s", ErrNotFound, id)
		}
		return nil, err
	}
	switch c := sb.GetController(); {
	case sb.GetState() != pb.SandboxState_SANDBOX_STATE_RUNNING:
		return nil, fmt.Errorf("%w: sandbox is %s", ErrPrecondition, strings.ToLower(strings.TrimPrefix(sb.GetState().String(), "SANDBOX_STATE_")))
	case c == nil || c.GetOrchestratorId() != req.GetOrchestratorId():
		return nil, fmt.Errorf("%w: not this orchestrator's worker", ErrPrecondition)
	}
	kind := req.GetStep().GetKind()
	switch {
	case kind != pb.StepKind_STEP_KIND_MODEL && kind != pb.StepKind_STEP_KIND_EFFORT && kind != pb.StepKind_STEP_KIND_CLEAR:
		return notAccepted("an empty input box never finishes this step", time.Time{}), nil
	case !s.agents.Live(id):
		return notAccepted("no live agent", time.Time{}), nil
	case kind == pb.StepKind_STEP_KIND_CLEAR:
		a := sb.GetAgent()
		sent := sb.GetController().GetRun().GetStepSentAt()
		if a.GetLastSessionSource() != "clear" || sent == nil || !a.GetLastSessionStartAt().AsTime().After(sent.AsTime()) {
			return notAccepted("no new session after /clear", time.Time{}), nil
		}
		// The recorded evidence came from the main agent's hook; the
		// daemon's own screen corroborates it (research R13).
		lines, stale, ok := s.readScreen(id, true)
		if stale {
			lines, stale, ok = s.awaitFresh(id)
		}
		switch {
		case stale:
			return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED, Note: screenResyncing}, nil
		case !ok || !agent.PostClear(lines):
			return notAccepted("no new session after /clear", time.Time{}), nil
		}
		return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_AGENT_LOCAL}, nil
	}
	lines, stale, ok := s.readScreen(id, true)
	if stale {
		lines, stale, ok = s.awaitFresh(id)
	}
	if stale {
		return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED, Note: screenResyncing}, nil
	}
	if !ok {
		return notAccepted("no confirmation", time.Time{}), nil
	}
	// No transcript from before the send here: any echo counts.
	read := readSpec{kind: kind, text: text, expect: strings.ToLower(strings.TrimSpace(req.GetStep().GetExpect()))}
	if note, passed := confirmed(read, lines); !passed {
		return notAccepted(note, time.Time{}), nil
	}
	return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_AGENT_LOCAL}, nil
}

// awaitFresh requests the lazy repaint of a stale screen and polls for a fresh
// one for up to the check's extension.
func (s *Service) awaitFresh(id string) ([]termview.Line, bool, bool) {
	scr := s.stepScreen()
	scr.RequestRepaint(id)
	until := s.clock.Now().Add(s.timing.extension)
	for {
		<-s.clock.After(s.timing.poll)
		lines, stale, ok := scr.Screen(id)
		if !stale || !s.clock.Now().Before(until) {
			return lines, stale, ok
		}
	}
}
