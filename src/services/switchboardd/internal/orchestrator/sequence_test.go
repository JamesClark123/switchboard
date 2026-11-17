package orchestrator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	swb "github.com/jamesclark123/switchboard/libs/switchboard-proto"
	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// stepScript answers the fake's DeliverWorkerStep.
type stepScript func(ctx context.Context, w *fakeWorker, req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error)

// fakeDaemon is the owning daemon's step side as the orchestrator sees it
// (contracts/worker-step.md): the guard (checks 1–5, committing step_index,
// step_sent_at and halted = false only when every check passes), then a
// scripted outcome. Built-ins default to AGENT_LOCAL, other steps to
// MODEL_TURN.
type fakeDaemon struct {
	clock *fakeClock
	mu    sync.Mutex
	typed []string // "<sandbox>: <text>" for every step typed, in order
	// refuse, when set, refuses a step before the guard commits (FP).
	refuse func(req *pb.DeliverWorkerStepRequest) string
	// outcome, when set, answers a typed step (nil response = default).
	outcome func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error)
	// check answers check_only (default AGENT_LOCAL).
	check func(req *pb.DeliverWorkerStepRequest) *pb.DeliverWorkerStepResponse
	// hold, when set, is waited on by each typed call before it answers.
	hold func(req *pb.DeliverWorkerStepRequest)
	// commits counts the guard's commits: each records its own step_sent_at,
	// as the real daemon's clock moves between a send and its retry.
	commits int
}

func (d *fakeDaemon) set(fn func(d *fakeDaemon)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fn(d)
}

func (d *fakeDaemon) typedTexts() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.typed...)
}

// sendCheck mirrors the worker's guard 3a.
func sendCheck(run *pb.WorkerRun, req *pb.DeliverWorkerStepRequest) error {
	if run == nil {
		return nil
	}
	isClear := req.GetStep().GetKind() == pb.StepKind_STEP_KIND_CLEAR
	held := run.GetHold() == pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER
	if held && (!isClear || !req.GetRetry()) {
		return status.Error(codes.FailedPrecondition, "precondition failed: cleanup dropped")
	}
	if run.GetStepSentAt() == nil {
		return nil
	}
	idx, rec := req.GetStepIndex(), run.GetStepIndex()
	if idx > rec || (idx == rec && req.GetRetry() && (run.GetHalted() || (isClear && held))) {
		return nil
	}
	return status.Error(codes.AlreadyExists, "step already sent")
}

func fp(msg string) error { return status.Error(codes.FailedPrecondition, "precondition failed: "+msg) }

func (d *fakeDaemon) script(ctx context.Context, w *fakeWorker, req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
	d.mu.Lock()
	refuse, outcome, check, hold := d.refuse, d.outcome, d.check, d.hold
	d.mu.Unlock()
	if req.GetCheckOnly() {
		if check != nil {
			return check(req), nil
		}
		return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_AGENT_LOCAL}, nil
	}
	w.mu.Lock()
	sb, ok := w.sbs[req.GetSandboxId()]
	if !ok {
		w.mu.Unlock()
		return nil, status.Error(codes.NotFound, "sandbox not found")
	}
	c := sb.GetController()
	run := c.GetRun()
	var err error
	switch {
	case sb.GetState() != pb.SandboxState_SANDBOX_STATE_RUNNING:
		err = fp("sandbox is not running")
	case c == nil || c.GetOrchestratorId() != req.GetOrchestratorId():
		err = fp("not this orchestrator's worker")
	case req.GetRestart():
		// T047: the restart reaps the orphan and starts a fresh agent.
		if sb.GetAgent().GetAgentCheck().GetState() != pb.AgentCheck_STATE_DETACHED {
			err = fp("not a restart halt")
		} else {
			sb.Agent.AgentCheck = nil
			sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_STARTING
			err = fp("agent is starting")
		}
	case req.GetFirst() && run != nil && run.GetId() != req.GetRunId():
		err = fp("run " + run.GetId() + " is already on this sandbox")
	case !req.GetFirst() && (run == nil || run.GetId() != req.GetRunId()):
		err = fp("run moved")
	}
	if err == nil {
		err = sendCheck(run, req)
	}
	if err == nil {
		switch {
		case sb.GetAgent().GetAgentCheck().GetState() != pb.AgentCheck_STATE_CLEAR:
			err = fp("agent detached by a daemon restart")
		case sb.GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_IDLE:
			err = fp("agent is " + strings.ToLower(strings.TrimPrefix(sb.GetAgent().GetStatus().String(), "AGENT_STATUS_")))
		case refuse != nil:
			if why := refuse(req); why != "" {
				err = fp(why)
			}
		}
	}
	if err != nil {
		if req.GetRestart() {
			w.stamp(sb, sb.GetRevision()) // a write, as the registry stamps it
		}
		snap := proto.Clone(sb).(*pb.Sandbox)
		w.mu.Unlock()
		if req.GetRestart() {
			w.events <- &pb.Event{Event: &pb.Event_SandboxChanged{SandboxChanged: snap}}
		}
		return nil, err
	}
	d.mu.Lock()
	d.commits++
	sentAt := timestamppb.New(d.clock.Now().Add(time.Duration(d.commits) * time.Millisecond))
	d.mu.Unlock()
	if run == nil {
		run = &pb.WorkerRun{Id: req.GetRunId(), Action: req.GetAction()}
		c.Run = run
	}
	run.StepRole, run.StepIndex, run.StepSentAt, run.Halted = req.GetStep().GetRole(), req.GetStepIndex(), sentAt, false
	w.stamp(sb, sb.GetRevision())
	snap := proto.Clone(sb).(*pb.Sandbox)
	w.mu.Unlock()
	d.mu.Lock()
	d.typed = append(d.typed, req.GetSandboxId()+": "+req.GetStep().GetText())
	d.mu.Unlock()
	w.events <- &pb.Event{Event: &pb.Event_SandboxChanged{SandboxChanged: snap}}
	if hold != nil {
		hold(req)
	}
	// Every answer carries the step_sent_at the guard recorded (never the
	// Enter's time): the orchestrator compares the two to tell a retry that
	// typed from one that didn't.
	if outcome != nil {
		resp, err := outcome(req)
		if resp != nil && resp.SentAt == nil {
			resp.SentAt = sentAt
		}
		if resp != nil || err != nil {
			return resp, err
		}
	}
	out := pb.StepOutcome_STEP_OUTCOME_MODEL_TURN
	if builtin(req.GetStep().GetKind()) {
		out = pb.StepOutcome_STEP_OUTCOME_AGENT_LOCAL
	}
	return &pb.DeliverWorkerStepResponse{Outcome: out, SentAt: sentAt}, nil
}

// --- environment ---

// seqEnv is dispatchEnv with a step-capable fake daemon and the action given
// (review-pr's sequence when nil: /model opus, /effort medium, the action
// prompt, /clear).
func seqEnv(t *testing.T, n int, action *pb.Action) (*testEnv, *fakeWorker, *pb.Orchestrator, *runtime, *fakeDaemon) {
	t.Helper()
	env, w, o, rt := dispatchEnv(t, n, false)
	d := &fakeDaemon{clock: env.clock}
	w.mu.Lock()
	w.steps = d.script
	w.mu.Unlock()
	if action == nil {
		action = reviewPR()
	}
	// dispatchEnv stored review-pr with no steps, and a save with no sequence
	// keeps the stored one: send the defaults it reads as.
	action.Sequence = effectiveSequence(action)
	if _, err := putAction(env.svc, o.GetId(), action); err != nil {
		t.Fatal(err)
	}
	return env, w, o, rt, d
}

func callSeq(t *testing.T, env *testEnv, o *pb.Orchestrator, number string) *pb.Run {
	t.Helper()
	run, err := env.svc.CallAction(o.GetId(), "review-pr", map[string]string{"number": number, "repo": "acme/web"}, pb.EventKind_EVENT_KIND_USER, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func runNow(env *testEnv, o *pb.Orchestrator, id string) *pb.Run {
	r, _ := env.svc.GetRun(o.GetId(), id)
	return r
}

// waitStep waits until a run is on step i with status st.
func waitStep(t *testing.T, env *testEnv, o *pb.Orchestrator, id string, i int32, st pb.StepStatus) *pb.Run {
	t.Helper()
	deadline := time.Now().Add(testWaitTimeout)
	for time.Now().Before(deadline) {
		if r := runNow(env, o, id); r.GetStep() == i && r.GetStepStatus() == st {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	r := runNow(env, o, id)
	t.Fatalf("run %s at step %d %v (note %q, state %v), want step %d %v", id, r.GetStep(), r.GetStepStatus(), r.GetStepNote(), r.GetState(), i, st)
	return nil
}

// emit pushes a worker's record, changed by fn, as a status event.
func emit(w *fakeWorker, id string, fn func(sb *pb.Sandbox)) *pb.Sandbox {
	sb := w.update(id, func(sb *pb.Sandbox) {
		if fn != nil {
			fn(sb)
		}
	})
	w.events <- &pb.Event{Event: &pb.Event_SandboxChanged{SandboxChanged: sb}}
	return sb
}

// turnEnds reports the current step's turn as ended: IDLE, with a turn end
// after its recorded send.
func turnEnds(w *fakeWorker, id string) {
	emit(w, id, func(sb *pb.Sandbox) {
		sent := sb.GetController().GetRun().GetStepSentAt().AsTime()
		sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_IDLE
		sb.Agent.LastTurnEndAt = timestamppb.New(sent.Add(time.Second))
	})
}

func stepReqs(w *fakeWorker) []*pb.DeliverWorkerStepRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]*pb.DeliverWorkerStepRequest(nil), w.stepReqs...)
}

func notifiedKinds(env *testEnv) []pb.NotificationKind {
	var out []pb.NotificationKind
	for _, n := range env.hub.notifications() {
		out = append(out, n.GetKind())
	}
	return out
}

func report(t *testing.T, rt *runtime, sandboxID string) error {
	t.Helper()
	_, err := rt.runTool("box", sandboxID, toolReportCompletion, `{"summary":"done"}`)
	return err
}

// --- order, advance, close and cleanup ---

// The default sequence runs in order, one step at a time, each only once the
// previous one finished; the report closes the run at once and Clear runs
// while the run holds the worker; the worker is free afterwards (FR-205,
// FR-214, FR-215, SC-004).
func TestSequenceDefaultOrderAndCleanup(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	run := callSeq(t, env, o, "1")
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	if r.GetState() != pb.RunState_RUN_STATE_RUNNING || r.GetSandboxId() != "wa" || r.GetStartedAt() == nil || r.GetStepKindSeen() != pb.StepObserved_STEP_OBSERVED_MODEL_TURN {
		t.Fatalf("run in its action turn = %+v", r)
	}
	want := []string{"wa: /model opus", "wa: /effort medium", "wa: Review pull request 1 in acme/web and leave review comments."}
	if got := d.typedTexts(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("typed = %q, want %q", got, want)
	}
	if txt := r.GetSteps()[2].GetText(); txt != "" {
		t.Errorf("the action prompt is stored on its step too: %q", txt) // only on Run.prompt (SWI-29)
	}
	reqs := stepReqs(w)
	for i, req := range reqs {
		if req.GetFirst() != (i == 0) || req.GetStepIndex() != int32(i+1) || req.GetRetry() || req.GetRestart() {
			t.Errorf("request %d = first %v index %d retry %v", i, req.GetFirst(), req.GetStepIndex(), req.GetRetry())
		}
	}
	// A second run waits: the worker is busy with the first.
	run2 := callSeq(t, env, o, "2")
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	r = runNow(env, o, run.GetId())
	if r.GetState() != pb.RunState_RUN_STATE_COMPLETED || r.GetSummary() != "done" {
		t.Fatalf("the report closes the run at once: %+v", r)
	}
	// Clear runs while the closed run holds the worker; then the next run.
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	waitFor(t, func() bool { return runNow(env, o, run2.GetId()).GetState() == pb.RunState_RUN_STATE_RUNNING })
	got := d.typedTexts()
	if got[3] != "wa: /clear" || got[4] != "wa: /model opus" {
		t.Errorf("Clear precedes the next run's first step: %q", got)
	}
	if r := runNow(env, o, run.GetId()); r.GetHold() != pb.WorkerHold_WORKER_HOLD_NONE {
		t.Errorf("hold after cleanup = %v", r.GetHold())
	}
	if k := notifiedKinds(env); len(k) != 0 {
		t.Errorf("a clean sequence notifies nothing: %v", k)
	}
}

// While the closed run cleans up it holds the worker (CLEANING_UP on the run
// and the worker's record), is listed in progress, and the worker takes no run.
func TestCleanupHoldsTheWorker(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	// Clear can't be typed while the agent asks a question.
	d.set(func(d *fakeDaemon) {
		d.refuse = func(req *pb.DeliverWorkerStepRequest) string {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_CLEAR {
				return "input box not empty"
			}
			return ""
		}
	})
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_PENDING)
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_CLEANING_UP || r.GetHoldSince() == nil {
		t.Fatalf("cleaning run = %+v", r)
	}
	waitFor(t, func() bool {
		return w.get("wa").GetController().GetRun().GetHold() == pb.WorkerHold_WORKER_HOLD_CLEANING_UP
	})
	run2 := callSeq(t, env, o, "2")
	settle(t, rt)
	if got := runNow(env, o, run2.GetId()); got.GetState() != pb.RunState_RUN_STATE_QUEUED || got.GetSandboxId() != "" {
		t.Errorf("a held worker takes no run: %+v", got)
	}
	runs, _ := env.svc.ListRuns(o.GetId())
	if len(runs.GetInFlight()) != 1 || runs.GetInFlight()[0].GetId() != run.GetId() || len(runs.GetHistory()) != 0 {
		t.Errorf("a holding run is listed in progress: %+v", runs)
	}
	if sum := summaryOf(t, env, o.GetId()); sum.GetInFlight() != 1 {
		t.Errorf("summary in flight = %d", sum.GetInFlight())
	}
	if det, _ := env.svc.Get(o.GetId()); det.GetWorkers()[0].GetHold() != pb.WorkerHold_WORKER_HOLD_CLEANING_UP {
		t.Errorf("workers view hold = %v", det.GetWorkers()[0].GetHold())
	}
	// Refusals lasting stepWaitNote show on the run and the worker's record.
	// The retry is re-armed only once a refusal is back, so keep the clock
	// moving until the note shows rather than racing one advance against it.
	env.clock.Advance(stepWaitNote)
	waitFor(t, func() bool {
		env.clock.Advance(stepRetryEvery)
		return runNow(env, o, run.GetId()).GetStepNote() == "waiting: input box not empty"
	})
	waitFor(t, func() bool {
		return w.get("wa").GetController().GetRun().GetStepNote() == "waiting: input box not empty"
	})
	// The box empties: the ticker retries, Clear runs, the worker is free.
	d.set(func(d *fakeDaemon) { d.refuse = nil })
	env.clock.Advance(stepRetryEvery)
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	waitFor(t, func() bool { return runNow(env, o, run2.GetId()).GetState() == pb.RunState_RUN_STATE_RUNNING })
}

// Idle between setup steps never hands the run to review, and a report
// before the action prompt was accepted is refused (FR-209, FR-211).
func TestSetupIsNeverReviewAndReportWaitsForTheAction(t *testing.T) {
	a := withSequence([]string{"/prepare {ticket}"}, nil)
	a.Name = "review-pr"
	env, w, o, rt, d := seqEnv(t, 1, a)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(req *pb.DeliverWorkerStepRequest) string {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
				return "input box not empty"
			}
			return ""
		}
	})
	run, err := env.svc.CallAction(o.GetId(), "review-pr", map[string]string{"ticket": "T-1", "skill": "s", "number": "1", "repo": "acme/web"}, pb.EventKind_EVENT_KIND_USER, "", "")
	if err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN) // the custom pre-prompt, a model turn
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_PENDING)
	env.clock.Advance(10 * reviewGrace)
	rt.reconcileInFlight("box")
	settle(t, rt)
	if r := runNow(env, o, run.GetId()); r.GetState() != pb.RunState_RUN_STATE_RUNNING {
		t.Fatalf("idle in setup = %v, want RUNNING", r.GetState())
	}
	if err := report(t, rt, "wa"); err == nil || !strings.Contains(err.Error(), "the action prompt has not been delivered yet") {
		t.Errorf("early report = %v", err)
	}
	if r := runNow(env, o, run.GetId()); r.GetState() != pb.RunState_RUN_STATE_RUNNING || r.GetSummary() != "" {
		t.Errorf("a refused report changes nothing: %+v", r)
	}
	// Once the action is accepted and idle, review follows as before.
	d.set(func(d *fakeDaemon) { d.refuse = nil })
	env.clock.Advance(stepRetryEvery)
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_TURN)
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	waitFor(t, func() bool { rt.mu.Lock(); defer rt.mu.Unlock(); return len(rt.reviewTimers) == 1 })
	env.clock.Advance(reviewGrace)
	waitFor(t, func() bool { return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_AWAITING_REVIEW })
	// Mark free: cleanup after the review (FR-214), the worker held meanwhile.
	if _, err := env.svc.MarkWorkerFree(o.GetId(), "wa", true, "meh"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 4, pb.StepStatus_STEP_STATUS_DONE)
	if r := runNow(env, o, run.GetId()); r.GetState() != pb.RunState_RUN_STATE_FAILED || !r.GetClosedByDeveloper() {
		t.Errorf("marked failed = %+v", r)
	}
	if got := d.typedTexts(); got[len(got)-1] != "wa: /clear" {
		t.Errorf("cleanup after mark free: %q", got)
	}
}

// A step classified only by a needs-input report finishes on the next idle
// report, or on the input box staying empty and ready for inputOnlyIdle.
func TestInputOnlyStepFinishes(t *testing.T) {
	a := withSequence([]string{"/ask {ticket}"}, nil)
	a.Name = "review-pr"
	env, w, o, rt, d := seqEnv(t, 1, a)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_CUSTOM {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_MODEL_TURN_INPUT_ONLY}, nil
			}
			return nil, nil
		}
	})
	run, err := env.svc.CallAction(o.GetId(), "review-pr", map[string]string{"ticket": "T-1", "skill": "s", "number": "1", "repo": "acme/web"}, pb.EventKind_EVENT_KIND_USER, "", "")
	if err != nil {
		t.Fatal(err)
	}
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	if r.GetStepKindSeen() != pb.StepObserved_STEP_OBSERVED_MODEL_TURN_INPUT_ONLY {
		t.Fatalf("kind = %v", r.GetStepKindSeen())
	}
	// The box goes empty and ready after the send; 60 s later the step ends.
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Agent.InputIdleSince = timestamppb.New(sb.GetController().GetRun().GetStepSentAt().AsTime().Add(time.Second))
	})
	waitFor(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		m := rt.seq.marks[run.GetId()]
		return m != nil && !m.idleSeen.IsZero() && m.wake != nil
	})
	env.clock.Advance(inputOnlyIdle / 2)
	if r := runNow(env, o, run.GetId()); r.GetStep() != 2 {
		t.Fatalf("finished before the idle period: step %d", r.GetStep())
	}
	env.clock.Advance(inputOnlyIdle / 2)
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_TURN)
}

// A TURN step whose turn reports no end (Esc, which runs no Stop hook) is
// finished by the same fallback once its agent is IDLE and the input box has
// stayed empty and ready for inputOnlyIdle: setup never sticks.
func TestTurnWithoutTurnEndFinishesOnIdle(t *testing.T) {
	a := withSequence([]string{"/prepare {ticket}"}, nil)
	env, w, o, rt, _ := seqEnv(t, 1, a)
	run := callTicket(t, env, o, "1", "T-1")
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	if r.GetStepKindSeen() != pb.StepObserved_STEP_OBSERVED_MODEL_TURN {
		t.Fatalf("kind = %v", r.GetStepKindSeen())
	}
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_IDLE
		sb.Agent.InputIdleSince = sentAfter(sb, time.Second)
	})
	waitFor(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		m := rt.seq.marks[run.GetId()]
		return m != nil && !m.idleSeen.IsZero() && m.wake != nil
	})
	env.clock.Advance(inputOnlyIdle)
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_TURN)
}

// An action prompt halted as "may have run" (typed, unconfirmed) still
// accepts the agent's completion report, which closes the run as usual.
func TestReportOnHaltedActionPrompt(t *testing.T) {
	env, _, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED}, nil
			}
			return nil, nil
		}
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
	waitSentSeen(t, rt, run.GetId())
	env.clock.Advance(sentGrace)
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
	if !r.GetStepUnconfirmed() {
		t.Fatalf("halted = %+v", r)
	}
	if err := report(t, rt, "wa"); err != nil {
		t.Fatalf("report on a may-have-run halt = %v", err)
	}
	if r := runNow(env, o, run.GetId()); r.GetState() != pb.RunState_RUN_STATE_COMPLETED || r.GetSummary() != "done" {
		t.Errorf("reported run = %+v", r)
	}
	r = waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	if got := d.typedTexts(); got[len(got)-1] != "wa: /clear" {
		t.Errorf("cleanup after the report: %q", got)
	}
	// The report shows the prompt ran: no ✗ on a completed run's action prompt.
	if got := outcomesOf(r)[2]; got != pb.StepResultOutcome_STEP_RESULT_OUTCOME_DONE {
		t.Errorf("action prompt's result = %v, want DONE: %v", got, outcomesOf(r))
	}
}

// A developer's mark free shows nothing about the prompt: a halted one stays failed.
func TestMarkFreeOfHaltedActionPromptStaysFailed(t *testing.T) {
	r := &pb.Run{
		Steps:      []*pb.RunStep{{Role: pb.StepRole_STEP_ROLE_ACTION, Kind: pb.StepKind_STEP_KIND_ACTION_PROMPT}},
		StepStatus: pb.StepStatus_STEP_STATUS_HALTED, State: pb.RunState_RUN_STATE_COMPLETED, ClosedByDeveloper: true,
	}
	settleSteps(r, 1, reportedOutcome(r))
	if got := outcomesOf(r)[0]; got != pb.StepResultOutcome_STEP_RESULT_OUTCOME_FAILED {
		t.Errorf("result = %v", got)
	}
}

// stepWithEvidence makes one transition of worker wa once its record shows the
// submit just emitted: what a kick would do, for a test that nothing happens.
func stepWithEvidence(t *testing.T, rt *runtime) {
	t.Helper()
	waitFor(t, func() bool { return rt.sandboxRecord("wa").GetAgent().GetLastSubmitAt() != nil })
	rt.stepOnce("wa")
}

// otherPromptSubmitted records a prompt that isn't the step's, after the step's
// send, and waits for the orchestrator to have seen it.
func otherPromptSubmitted(t *testing.T, w *fakeWorker, rt *runtime, id string) {
	t.Helper()
	waitFor(t, func() bool { return w.get(id).GetController().GetRun().GetStepSentAt() != nil })
	emit(w, id, func(sb *pb.Sandbox) {
		at := sentAfter(sb, time.Second)
		sb.Agent.LastSubmitAt, sb.Agent.LastOtherSubmitAt = at, at
	})
	waitFor(t, func() bool { return rt.sandboxRecord(id).GetAgent().GetLastOtherSubmitAt() != nil })
}

// SWI-28: a step not yet classified takes no evidence from the developer's prompt
// either: it halts at sentGrace, may have run.
func TestDevelopersPromptIsNoEvidenceOfASentStep(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED}, nil
			}
			return nil, nil
		}
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
	otherPromptSubmitted(t, w, rt, "wa")
	waitSentSeen(t, rt, run.GetId())
	if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_SENT {
		t.Errorf("after the developer's prompt = %+v", r)
	}
	env.clock.Advance(sentGrace)
	if r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED); !r.GetStepUnconfirmed() || r.GetStepNote() != otherPromptNote {
		t.Errorf("halted = %+v", r)
	}
}

// SWI-28: why a step wasn't confirmed reaches the developer: on its row while it
// waits, and in its halt. Another prompt on record says so whatever the daemon
// answered, since that answer may predate it.
func TestUnconfirmedNoteReachesTheHalt(t *testing.T) {
	for _, c := range []struct {
		name, answered, row, halted string
		other                       bool
	}{
		{name: "no reason", halted: unconfirmedNote},
		{name: "no turn evidence", answered: "no turn evidence", row: "no turn evidence", halted: "no turn evidence"},
		{name: "another prompt", answered: otherPromptNote, row: otherPromptNote, halted: otherPromptNote},
		{name: "another prompt after the answer", answered: "no turn evidence", row: "no turn evidence", halted: otherPromptNote, other: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			env, w, o, rt, d := seqEnv(t, 1, nil)
			d.set(func(d *fakeDaemon) {
				d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
					if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
						return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED, Note: c.answered}, nil
					}
					return nil, nil
				}
			})
			run := callSeq(t, env, o, "1")
			r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
			if r.GetStepNote() != c.row {
				t.Errorf("row note = %q, want %q", r.GetStepNote(), c.row)
			}
			if c.other {
				otherPromptSubmitted(t, w, rt, "wa")
			}
			waitSentSeen(t, rt, run.GetId())
			env.clock.Advance(sentGrace)
			r = waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
			if !r.GetStepUnconfirmed() || r.GetStepNote() != c.halted {
				t.Errorf("halted = %+v, want note %q", r, c.halted)
			}
		})
	}
	// The reason goes once the turn is seen: the row no longer waits on it.
	t.Run("the turn is seen", func(t *testing.T) {
		env, w, o, _, d := seqEnv(t, 1, nil)
		d.set(func(d *fakeDaemon) {
			d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
				if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
					return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED, Note: otherPromptNote}, nil
				}
				return nil, nil
			}
		})
		run := callSeq(t, env, o, "1")
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
		emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.LastSubmitAt = sentAfter(sb, time.Second) })
		if r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN); r.GetStepNote() != "" {
			t.Errorf("note after the turn start = %q", r.GetStepNote())
		}
	})
}

// SWI-28: a built-in's read-back doesn't replace another prompt as the reason for
// its halt, whether the record or only the daemon's answer says so. The reason goes
// first, as a row may cut the rest short, and the longest note fits the row's 60
// columns. The notification keeps the row's "may have run".
func TestReadBackHaltSaysAnotherPromptWasSubmitted(t *testing.T) {
	const noClear = "no new session after /clear"
	if longest := otherPromptNote + "; " + noClear; len(longest) > 60 {
		t.Errorf("%q is %d columns: the row cuts its note at 60", longest, len(longest))
	}
	for _, c := range []struct {
		name, answered, readBack, halted string
		other                            bool
	}{
		{name: "no other prompt", readBack: "no confirmation", halted: "no confirmation"},
		{name: "on record", readBack: "no confirmation", halted: otherPromptNote + "; no confirmation", other: true},
		{name: "in the answer", answered: otherPromptNote, readBack: noClear, halted: otherPromptNote + "; " + noClear},
		{name: "a read-back with no note", answered: otherPromptNote, halted: otherPromptNote},
	} {
		t.Run(c.name, func(t *testing.T) {
			env, w, o, rt, d := seqEnv(t, 1, nil)
			d.set(func(d *fakeDaemon) {
				d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
					if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_MODEL {
						return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED, Note: c.answered}, nil
					}
					return nil, nil
				}
				d.check = func(*pb.DeliverWorkerStepRequest) *pb.DeliverWorkerStepResponse {
					return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED}
				}
			})
			run := callSeq(t, env, o, "1")
			waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_SENT)
			if c.other {
				otherPromptSubmitted(t, w, rt, "wa")
			}
			d.set(func(d *fakeDaemon) {
				d.check = func(*pb.DeliverWorkerStepRequest) *pb.DeliverWorkerStepResponse {
					return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_NOT_ACCEPTED, Note: c.readBack}
				}
			})
			waitFor(t, func() bool {
				env.clock.Advance(stepRetryEvery)
				return runNow(env, o, run.GetId()).GetStepStatus() == pb.StepStatus_STEP_STATUS_HALTED
			})
			r := runNow(env, o, run.GetId())
			if !r.GetStepUnconfirmed() || r.GetStepNote() != c.halted {
				t.Errorf("halted = %+v, want note %q", r, c.halted)
			}
			waitFor(t, func() bool {
				for _, n := range env.hub.notifications() {
					if n.GetKind() == pb.NotificationKind_NOTIFICATION_KIND_RUN_STEP_NOT_ACCEPTED {
						return strings.Contains(n.GetMessage(), "not accepted (may have run) — "+c.halted)
					}
				}
				return false
			})
		})
	}
}

// SWI-28: a step whose answer was lost halts as sent before a restart, not as
// unconfirmed, but it was typed all the same: its notification says it may have run.
func TestLostAnswerHaltSaysItMayHaveRun(t *testing.T) {
	for _, c := range []struct {
		name, halted string
		other        bool
	}{
		{name: "no evidence", halted: noEvidenceNote},
		{name: "another prompt", halted: otherPromptNote, other: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := withSequence([]string{"/ask {ticket}"}, nil)
			env, w, o, rt, d := seqEnv(t, 1, a)
			d.set(func(d *fakeDaemon) { d.outcome = lostAnswer })
			run := callTicket(t, env, o, "1", "T-1")
			waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
			waitSentSeen(t, rt, run.GetId())
			if c.other {
				otherPromptSubmitted(t, w, rt, "wa")
			}
			env.clock.Advance(sentGrace)
			r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
			if r.GetStepUnconfirmed() || !r.GetStepSentBeforeRestart() || r.GetStepNote() != c.halted {
				t.Errorf("halted = %+v, want sent before a restart, note %q", r, c.halted)
			}
			waitFor(t, func() bool {
				for _, n := range env.hub.notifications() {
					if n.GetKind() == pb.NotificationKind_NOTIFICATION_KIND_RUN_STEP_NOT_ACCEPTED {
						return strings.Contains(n.GetMessage(), "not accepted (may have run) — "+c.halted)
					}
				}
				return false
			})
		})
	}
}

// A step that never reached the agent says nothing of the kind.
func TestRefusedStepHaltDoesNotSayItMayHaveRun(t *testing.T) {
	env, _, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_MODEL {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_NOT_ACCEPTED, Note: "picker opened"}, nil
			}
			return nil, nil
		}
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_HALTED)
	waitFor(t, func() bool {
		for _, n := range env.hub.notifications() {
			if n.GetKind() == pb.NotificationKind_NOTIFICATION_KIND_RUN_STEP_NOT_ACCEPTED {
				return strings.Contains(n.GetMessage(), "not accepted — picker opened")
			}
		}
		return false
	})
}

// SWI-28: evidence arriving after a may-have-run halt takes the halt back; the
// turn then finishes as usual and no R or X is needed.
func TestHaltedStepResumesOnLaterEvidence(t *testing.T) {
	unconfirmed := func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
		if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
			return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED}, nil
		}
		return nil, nil
	}
	for _, c := range []struct {
		name string
		ev   func(sb *pb.Sandbox)
		want pb.StepObserved
	}{
		{"a turn start", func(sb *pb.Sandbox) { sb.Agent.LastSubmitAt = sentAfter(sb, 20*time.Second) }, pb.StepObserved_STEP_OBSERVED_MODEL_TURN},
		{"a question", func(sb *pb.Sandbox) { sb.Agent.LastNeedsInputAt = sentAfter(sb, 20*time.Second) }, pb.StepObserved_STEP_OBSERVED_MODEL_TURN_INPUT_ONLY},
	} {
		t.Run(c.name, func(t *testing.T) {
			env, w, o, rt, d := seqEnv(t, 1, nil)
			d.set(func(d *fakeDaemon) { d.outcome = unconfirmed })
			run := callSeq(t, env, o, "1")
			waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
			waitSentSeen(t, rt, run.GetId())
			env.clock.Advance(sentGrace)
			waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
			waitFor(t, func() bool { return w.get("wa").GetController().GetRun().GetHalted() })

			emit(w, "wa", c.ev)
			r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
			if r.GetStepKindSeen() != c.want || r.GetStepUnconfirmed() || r.GetStepSentBeforeRestart() || r.GetStepNote() != resumedNote {
				t.Errorf("resumed = %+v", r)
			}
			waitFor(t, func() bool { return !w.get("wa").GetController().GetRun().GetHalted() })
		})
	}
	t.Run("a turn end finishes the step", func(t *testing.T) {
		env, w, o, rt, d := seqEnv(t, 1, nil)
		d.set(func(d *fakeDaemon) { d.outcome = unconfirmed })
		run := callSeq(t, env, o, "1")
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
		waitSentSeen(t, rt, run.GetId())
		env.clock.Advance(sentGrace)
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
		emit(w, "wa", func(sb *pb.Sandbox) {
			sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_IDLE
			sb.Agent.LastTurnEndAt = sentAfter(sb, 20*time.Second)
		})
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	})
	t.Run("the developer's prompt, and what follows it, changes nothing", func(t *testing.T) {
		env, w, o, rt, d := seqEnv(t, 1, nil)
		d.set(func(d *fakeDaemon) { d.outcome = unconfirmed })
		run := callSeq(t, env, o, "1")
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
		waitSentSeen(t, rt, run.GetId())
		env.clock.Advance(sentGrace)
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
		emit(w, "wa", func(sb *pb.Sandbox) {
			at := sentAfter(sb, 20*time.Second)
			sb.Agent.LastSubmitAt, sb.Agent.LastOtherSubmitAt = at, at
		})
		stepWithEvidence(t, rt)
		emit(w, "wa", func(sb *pb.Sandbox) {
			sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_IDLE
			sb.Agent.LastTurnEndAt = sentAfter(sb, 30*time.Second)
		})
		stepWithEvidence(t, rt)
		if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_HALTED || !r.GetStepUnconfirmed() {
			t.Errorf("after the developer's prompt = %+v", r)
		}
	})
	t.Run("the developer's prompt before the send is another matter", func(t *testing.T) {
		env, w, o, rt, d := seqEnv(t, 1, nil)
		d.set(func(d *fakeDaemon) { d.outcome = unconfirmed })
		run := callSeq(t, env, o, "1")
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
		waitSentSeen(t, rt, run.GetId())
		env.clock.Advance(sentGrace)
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
		emit(w, "wa", func(sb *pb.Sandbox) {
			sb.Agent.LastOtherSubmitAt = sentAfter(sb, -time.Second)
			sb.Agent.LastSubmitAt = sentAfter(sb, 20*time.Second)
		})
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	})
	t.Run("evidence from before the send changes nothing", func(t *testing.T) {
		env, w, o, rt, d := seqEnv(t, 1, nil)
		d.set(func(d *fakeDaemon) { d.outcome = unconfirmed })
		run := callSeq(t, env, o, "1")
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
		waitSentSeen(t, rt, run.GetId())
		env.clock.Advance(sentGrace)
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
		emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.LastSubmitAt = sentAfter(sb, -time.Second) })
		stepWithEvidence(t, rt)
		if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_HALTED {
			t.Errorf("old evidence = %+v", r)
		}
	})
	t.Run("a not-accepted halt stays", func(t *testing.T) {
		env, w, o, rt, d := seqEnv(t, 1, nil)
		d.set(func(d *fakeDaemon) {
			d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
				if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
					return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_NOT_ACCEPTED, Note: "picker opened"}, nil
				}
				return nil, nil
			}
		})
		run := callSeq(t, env, o, "1")
		waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
		emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.LastSubmitAt = sentAfter(sb, time.Second) })
		stepWithEvidence(t, rt)
		if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_HALTED {
			t.Errorf("not accepted = %+v", r)
		}
	})
	t.Run("a built-in stays: a submit after it is the developer's", func(t *testing.T) {
		env, w, o, rt, d := seqEnv(t, 1, nil)
		d.set(func(d *fakeDaemon) {
			d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED}, nil
			}
			d.check = func(*pb.DeliverWorkerStepRequest) *pb.DeliverWorkerStepResponse {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_NOT_ACCEPTED, Note: "no confirmation"}
			}
		})
		run := callSeq(t, env, o, "1")
		r := waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_HALTED)
		if !r.GetStepUnconfirmed() {
			t.Fatalf("halted = %+v", r)
		}
		emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.LastSubmitAt = sentAfter(sb, time.Second) })
		stepWithEvidence(t, rt)
		if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_HALTED {
			t.Errorf("built-in = %+v", r)
		}
	})
}

// --- delivery: refusals, kicks during a call, single flight ---

// A refused first step leaves the run QUEUED and claimed; it is retried on
// the ticker, and the claim keeps a second run off the worker. Cancelling the
// claimed run frees the worker (T019).
func TestClaimRefusalsAndCancel(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "input box not empty" }
	})
	run := callSeq(t, env, o, "1")
	waitFor(t, func() bool { return len(stepReqs(w)) >= 1 })
	r := waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	if r.GetState() != pb.RunState_RUN_STATE_QUEUED || r.GetSandboxId() != "wa" {
		t.Fatalf("claimed run = %+v", r)
	}
	run2 := callSeq(t, env, o, "2")
	settle(t, rt)
	if got := runNow(env, o, run2.GetId()); got.GetSandboxId() != "" {
		t.Errorf("a claimed worker takes no second run: %+v", got)
	}
	env.clock.Advance(stepRetryEvery)
	waitFor(t, func() bool { return len(stepReqs(w)) >= 2 })
	env.clock.Advance(stepWaitNote)
	waitFor(t, func() bool { return runNow(env, o, run.GetId()).GetStepNote() == "waiting: input box not empty" })
	// Cancel: the claim is released and the next run claims the worker.
	if _, err := env.svc.CancelRun(o.GetId(), run.GetId()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return runNow(env, o, run2.GetId()).GetSandboxId() == "wa" })
	if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_DONE || r.GetState() != pb.RunState_RUN_STATE_CANCELLED {
		t.Errorf("cancelled claim = %+v", r)
	}
	d.set(func(d *fakeDaemon) { d.refuse = nil })
	env.clock.Advance(stepRetryEvery)
	waitStep(t, env, o, run2.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	for _, txt := range d.typedTexts() {
		if strings.Contains(txt, "pull request 1 ") {
			t.Errorf("the cancelled run was typed: %q", txt)
		}
	}
}

// A claim whose first step one worker keeps refusing goes back to the queue
// after claimRefuseLimit and, that worker passed over for claimAvoidFor, to the
// other free worker on the next pass (SWI-29).
func TestRefusedClaimMovesToAnotherWorker(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 2, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(req *pb.DeliverWorkerStepRequest) string {
			if req.GetSandboxId() == "wa" {
				return "input box not empty"
			}
			return ""
		}
	})
	run := callSeq(t, env, o, "1")
	r := waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	if r.GetSandboxId() != "wa" {
		t.Fatalf("claimed by %q, want wa first", r.GetSandboxId())
	}
	// Short of the limit the run stays with wa.
	refuseFor(t, env, rt, w, claimRefuseLimit-stepRetryEvery)
	if got := runNow(env, o, run.GetId()); got.GetSandboxId() != "wa" || got.GetState() != pb.RunState_RUN_STATE_QUEUED {
		t.Fatalf("before the limit = %+v", got)
	}
	waitFor(t, func() bool { return retryArmed(rt) })
	env.clock.Advance(stepRetryEvery)
	got := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	if got.GetSandboxId() != "wb" {
		t.Errorf("handed to %q, want wb", got.GetSandboxId())
	}
	for _, req := range stepReqs(w) {
		if req.GetSandboxId() == "wa" && req.GetStep().GetKind() != pb.StepKind_STEP_KIND_MODEL {
			t.Errorf("wa was sent more than the refused first step: %v", req.GetStep())
		}
	}
	if rt.refused(run.GetId(), "wa") {
		t.Error("a typed run should forget who refused it")
	}
}

// Every worker refusing: each gets one try, then the run settles on the last
// one and waits there, naming its reason, until the box clears.
func TestRefusedClaimTriesEachWorkerOnce(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 3, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "input box not empty" }
	})
	run := callSeq(t, env, o, "1")
	r := waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	if r.GetSandboxId() != "wa" {
		t.Fatalf("claimed by %q, want wa first", r.GetSandboxId())
	}
	seen := []string{"wa"}
	for len(seen) < 3 {
		last := seen[len(seen)-1]
		waitFor(t, func() bool {
			if got := runNow(env, o, run.GetId()).GetSandboxId(); got != "" && got != last {
				seen = append(seen, got)
				return true
			}
			if retryArmed(rt) {
				env.clock.Advance(stepRetryEvery)
			}
			return false
		})
	}
	if sorted := slices.Sorted(slices.Values(seen)); !slices.Equal(sorted, []string{"wa", "wb", "wc"}) {
		t.Fatalf("moves = %v, want each worker once", seen)
	}
	last := seen[2]
	// Two more limits and avoids later it has not moved, and its reason stays.
	refuseFor(t, env, rt, w, 2*(claimRefuseLimit+claimAvoidFor))
	got := runNow(env, o, run.GetId())
	if got.GetSandboxId() != last || got.GetState() != pb.RunState_RUN_STATE_QUEUED {
		t.Fatalf("after every worker refused = %+v", got)
	}
	if got.GetStepNote() != waitingPrefix+"input box not empty" {
		t.Errorf("note = %q", got.GetStepNote())
	}
	d.set(func(d *fakeDaemon) { d.refuse = nil })
	env.clock.Advance(stepRetryEvery)
	if got := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN); got.GetSandboxId() != last {
		t.Errorf("typed on %q, want %q", got.GetSandboxId(), last)
	}
}

// A worker is passed over only for the run it refused: another run takes it at
// once, so a worker that has recovered does not sit idle next to a queued run.
func TestPassOverIsPerRun(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 2, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(req *pb.DeliverWorkerStepRequest) string {
			if req.GetSandboxId() == "wa" {
				return "input box not empty"
			}
			return ""
		}
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	refuseFor(t, env, rt, w, claimRefuseLimit)
	if got := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN); got.GetSandboxId() != "wb" {
		t.Fatalf("handed to %q, want wb", got.GetSandboxId())
	}
	d.set(func(d *fakeDaemon) { d.refuse = nil }) // wa recovers
	other := callSeq(t, env, o, "2")
	if got := waitStep(t, env, o, other.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN); got.GetSandboxId() != "wa" {
		t.Errorf("the other run went to %q, want wa", got.GetSandboxId())
	}
}

// A handed-back run the other worker did not take waits out the avoid, saying
// why, then its worker may take it again. Cancelling forgets the refusals.
func TestHandedBackRunSaysWhyItWaits(t *testing.T) {
	env, _, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "input box not empty" }
	})
	run := callSeq(t, env, o, "1")
	seen := waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	// As handBack leaves it when another pass won the other worker.
	rt.mu.Lock()
	rt.seq.refusedBy[run.GetId()] = map[string]time.Time{"wa": env.clock.Now().Add(claimAvoidFor)}
	rt.armUnavoidLocked()
	rt.mu.Unlock()
	if !rt.unclaimRun(seen) {
		t.Fatal("unclaim failed")
	}
	settle(t, rt)
	got, err := env.svc.GetRun(o.GetId(), run.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if got.GetSandboxId() != "" || got.GetState() != pb.RunState_RUN_STATE_QUEUED {
		t.Fatalf("while passed over = %+v", got)
	}
	if want := "waiting: worker-wa refused this run and is passed over for up to 30s"; got.GetWaitingReason() != want {
		t.Errorf("reason = %q, want %q", got.GetWaitingReason(), want)
	}
	out, err := rt.toolCheckRun(checkRunIn{RunID: run.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if want := "waiting: a worker refused this run and is passed over for up to 30s"; out.WaitingReason != want {
		t.Errorf("agent reason = %q, want %q", out.WaitingReason, want)
	}
	env.clock.Advance(claimAvoidFor)
	again := waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	if again.GetSandboxId() != "wa" {
		t.Fatalf("after the avoid = %+v", again)
	}
	if got, _ := env.svc.GetRun(o.GetId(), run.GetId()); got.GetWaitingReason() != "" {
		t.Errorf("reason after the avoid = %q", got.GetWaitingReason())
	}
	if !rt.refused(run.GetId(), "wa") {
		t.Error("the refusal outlives the avoid")
	}
	if _, err := env.svc.CancelRun(o.GetId(), run.GetId()); err != nil {
		t.Fatal(err)
	}
	if rt.refused(run.GetId(), "wa") {
		t.Error("a cancelled run should forget who refused it")
	}
}

// otherFreeWorker skips a worker that refused the run or is being delivered to.
func TestOtherFreeWorkerSkips(t *testing.T) {
	env, _, o, rt, d := seqEnv(t, 2, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "input box not empty" }
	})
	run := callSeq(t, env, o, "1")
	seen := waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	if !rt.otherFreeWorker(seen) {
		t.Fatal("wb is free")
	}
	rt.mu.Lock()
	rt.delivering["wb"] = struct{}{}
	rt.mu.Unlock()
	if rt.otherFreeWorker(seen) {
		t.Error("wb is being delivered to")
	}
	rt.endDelivery("wb")
	if _, err := env.svc.SetWorkerPaused(o.GetId(), "wb", true); err != nil {
		t.Fatal(err)
	}
	if rt.otherFreeWorker(seen) {
		t.Error("wb is paused")
	}
	if _, err := env.svc.SetWorkerPaused(o.GetId(), "wb", false); err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.seq.refusedBy[run.GetId()] = map[string]time.Time{"wb": env.clock.Now()} // its avoid over
	rt.mu.Unlock()
	if rt.otherFreeWorker(seen) {
		t.Error("wb refused this run")
	}
}

// A paused worker is no reason to hand a claim back: dispatch would never give
// it the run. The run stays on the worker that refused it.
func TestRefusedClaimStaysWhenTheOtherWorkerIsPaused(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 2, nil)
	if _, err := env.svc.SetWorkerPaused(o.GetId(), "wb", true); err != nil {
		t.Fatal(err)
	}
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "input box not empty" }
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	refuseFor(t, env, rt, w, claimRefuseLimit+2*stepRetryEvery)
	if got := runNow(env, o, run.GetId()); got.GetSandboxId() != "wa" || got.GetState() != pb.RunState_RUN_STATE_QUEUED {
		t.Fatalf("past the limit = %+v", got)
	}
	if rt.refused(run.GetId(), "wa") {
		t.Error("wa should not be marked as handed back from")
	}
}

// Pausing the worker a run was handed to must not strand the run: once the
// avoid ends, the worker that refused it may take it again, because the paused
// one doesn't count as free.
func TestHandedBackRunReturnsWhenItsWorkerIsPaused(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 2, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "input box not empty" }
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	refuseFor(t, env, rt, w, claimRefuseLimit)
	waitFor(t, func() bool { return runNow(env, o, run.GetId()).GetSandboxId() == "wb" })
	if _, err := env.svc.SetWorkerPaused(o.GetId(), "wb", true); err != nil {
		t.Fatal(err)
	}
	// A first step in flight on wb is released on the next retry, so keep the
	// clock moving: that, then wa's avoid ending.
	waitFor(t, func() bool {
		env.clock.Advance(stepRetryEvery)
		return runNow(env, o, run.GetId()).GetSandboxId() == "wa"
	})
}

// With no other worker free, a refused claim is never handed back (that would
// only delay it): it waits on its worker and is typed once the box clears. A
// claim taken back by unclaimOn times its next refusals afresh.
func TestRefusedClaimStaysWithTheOnlyWorker(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "input box not empty" }
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	refuseFor(t, env, rt, w, claimRefuseLimit+2*stepRetryEvery)
	if got := runNow(env, o, run.GetId()); got.GetSandboxId() != "wa" || got.GetState() != pb.RunState_RUN_STATE_QUEUED {
		t.Fatalf("past the limit = %+v", got)
	}
	if rt.avoided(run.GetId(), "wa") {
		t.Error("the only worker is never passed over")
	}
	waitSince := func() time.Time {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		if m := rt.seq.marks[run.GetId()]; m != nil {
			return m.waitSince
		}
		return time.Time{}
	}
	first := waitSince()
	if first.IsZero() {
		t.Fatal("the refusals should be timed")
	}
	// The re-claim that follows may be refused again at once: its wait must
	// start now, not at the first claim's first refusal.
	env.clock.Advance(time.Second)
	rt.unclaimOn("wa")
	settle(t, rt)
	if got := waitSince(); got.Equal(first) {
		t.Error("unclaimOn keeps the refusal timing for the next claim")
	}
	d.set(func(d *fakeDaemon) { d.refuse = nil })
	env.clock.Advance(stepRetryEvery)
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	if got := runNow(env, o, run.GetId()); got.GetSandboxId() != "wa" || handBackable(got) {
		t.Errorf("typed run = %+v", got)
	}
}

func retryArmed(rt *runtime) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.seq.retry != nil
}

// refuseFor advances the clock a retry tick at a time for d, each time once
// the retry ticker is armed and waiting for the refused send it triggers.
func refuseFor(t *testing.T, env *testEnv, rt *runtime, w *fakeWorker, d time.Duration) {
	t.Helper()
	waitFor(t, func() bool { return len(stepReqs(w)) >= 1 })
	for elapsed := time.Duration(0); elapsed < d; elapsed += stepRetryEvery {
		n := len(stepReqs(w))
		waitFor(t, func() bool { return retryArmed(rt) })
		env.clock.Advance(stepRetryEvery)
		waitFor(t, func() bool { return len(stepReqs(w)) > n })
	}
}

// Only a queued, untyped claim of a prompt run is handed back.
func TestHandBackable(t *testing.T) {
	pending := func(mut func(*pb.Run)) *pb.Run {
		r := &pb.Run{State: pb.RunState_RUN_STATE_QUEUED, StepStatus: pb.StepStatus_STEP_STATUS_PENDING, Steps: []*pb.RunStep{{}}, SandboxId: "wa"}
		if mut != nil {
			mut(r)
		}
		return r
	}
	if !handBackable(pending(nil)) {
		t.Error("a pending claim is handed back")
	}
	for name, mut := range map[string]func(*pb.Run){
		"running":    func(r *pb.Run) { r.State = pb.RunState_RUN_STATE_RUNNING },
		"retry":      func(r *pb.Run) { r.StepSentAt = timestamppb.Now() },
		"restart":    func(r *pb.Run) { r.StepNote = restartingNote },
		"halted":     func(r *pb.Run) { r.StepStatus = pb.StepStatus_STEP_STATUS_HALTED },
		"reason run": func(r *pb.Run) { r.Type = pb.ActionType_ACTION_TYPE_REASON },
	} {
		if handBackable(pending(mut)) {
			t.Errorf("%s: handed back", name)
		}
	}
}

// A call in flight blocks neither dispatch to another worker nor kicks: a kick
// during the call is coalesced, never lost, so a turn that ended during the
// call finishes; the step is SENDING during the call and typed once.
func TestStepCallSingleFlight(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 2, nil)
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	var once sync.Once
	d.set(func(d *fakeDaemon) {
		d.hold = func(req *pb.DeliverWorkerStepRequest) {
			if req.GetSandboxId() == "wa" && req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
				once.Do(func() { entered <- struct{}{}; <-release })
			}
		}
	})
	run := callSeq(t, env, o, "1")
	<-entered
	if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_SENDING || r.GetStep() != 2 {
		t.Fatalf("during the call the step is SENDING: %+v", r)
	}
	// Another run is delivered to the other worker meanwhile.
	run2 := callSeq(t, env, o, "2")
	waitStep(t, env, o, run2.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	// The action turn ends during the call, with several kicks.
	turnEnds(w, "wa")
	emit(w, "wa", nil)
	emit(w, "wa", nil)
	time.Sleep(20 * time.Millisecond)
	close(release)
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	n := 0
	for _, txt := range d.typedTexts() {
		if strings.HasPrefix(txt, "wa: Review") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the action prompt was typed %d times", n)
	}
}

// --- lost answers (MVP, T022) ---

// A transport error leaves the step SENDING, never failed nor re-typed; it is
// resolved from a fresh read of the daemon's record: typed → SENT, then
// finished by evidence; not typed → PENDING and sent again.
func TestLostAnswersResolveFromTheRecord(t *testing.T) {
	env, _, o, rt, d := seqEnv(t, 1, nil)
	lost := map[pb.StepKind]bool{pb.StepKind_STEP_KIND_MODEL: true, pb.StepKind_STEP_KIND_ACTION_PROMPT: true}
	var mu sync.Mutex
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			if lost[req.GetStep().GetKind()] {
				delete(lost, req.GetStep().GetKind())
				return nil, status.Error(codes.Unavailable, "link blip")
			}
			return nil, nil
		}
	})
	run := callSeq(t, env, o, "1")
	// Both answers are lost after the steps were typed: each is resolved from
	// a fresh read of the record (typed → SENT), never failed nor re-typed;
	// the built-in is confirmed by check_only, so the run moves on.
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
	if r.GetState() != pb.RunState_RUN_STATE_RUNNING || r.GetStepSentAt() == nil {
		t.Fatalf("resolved lost answers = %+v", r)
	}
	// The action prompt was typed, only its answer was lost: the agent's
	// report is accepted (FR-211).
	if err := report(t, rt, "wa"); err != nil {
		t.Fatalf("report while the action answer is lost = %v", err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	n := 0
	for _, txt := range d.typedTexts() {
		if txt == "wa: /model opus" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("/model typed %d times: %q", n, d.typedTexts())
	}
}

// A lost answer whose step was never typed resolves to PENDING and is sent
// again with a new send number.
func TestLostAnswerNotTypedIsResent(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	first := true
	d.set(func(d *fakeDaemon) {
		d.refuse = func(req *pb.DeliverWorkerStepRequest) string {
			if first {
				first = false
				return "" // passes; the next hook drops the answer
			}
			return ""
		}
	})
	// Fail the very first call at the transport, before the guard.
	w.mu.Lock()
	inner := w.steps
	calls := 0
	w.steps = func(ctx context.Context, w *fakeWorker, req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
		calls++
		if calls == 1 {
			return nil, status.Error(codes.Unavailable, "connection reset")
		}
		return inner(ctx, w, req)
	}
	w.mu.Unlock()
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_SENDING)
	emit(w, "wa", nil)
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	reqs := stepReqs(w)
	if len(reqs) < 2 || reqs[1].GetStepIndex() <= reqs[0].GetStepIndex() || !reqs[1].GetFirst() {
		t.Errorf("resend = %+v", reqs)
	}
}

// ALREADY_EXISTS: the step was typed by an earlier call; it is SENT with the
// recorded time and resolved by evidence (a submit after it → TURN).
func TestStepSentResolvesByEvidence(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
				return nil, status.Error(codes.AlreadyExists, "step already sent")
			}
			return nil, nil
		}
	})
	run := callSeq(t, env, o, "1")
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
	if r.GetStepSentAt() == nil {
		t.Fatal("SENT carries the recorded time")
	}
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Agent.LastSubmitAt = timestamppb.New(sb.GetController().GetRun().GetStepSentAt().AsTime().Add(time.Second))
	})
	r = waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	if r.GetStepKindSeen() != pb.StepObserved_STEP_OBSERVED_MODEL_TURN {
		t.Errorf("kind = %v", r.GetStepKindSeen())
	}
}

// UNCONFIRMED: a built-in is read back with check_only; a custom step with no
// evidence halts after sentGrace, marked as possibly run.
func TestUnconfirmedResolution(t *testing.T) {
	a := withSequence([]string{"/prepare {ticket}"}, nil)
	a.Name = "review-pr"
	env, _, o, rt, d := seqEnv(t, 1, a)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() != pb.StepKind_STEP_KIND_ACTION_PROMPT {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED, Note: "screen resyncing"}, nil
			}
			return nil, nil
		}
	})
	run, err := env.svc.CallAction(o.GetId(), "review-pr", map[string]string{"ticket": "T-1", "skill": "s", "number": "1", "repo": "acme/web"}, pb.EventKind_EVENT_KIND_USER, "", "")
	if err != nil {
		t.Fatal(err)
	}
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
	if !r.GetStepUnconfirmed() {
		t.Fatalf("unconfirmed custom step = %+v", r)
	}
	waitSentSeen(t, rt, run.GetId())
	env.clock.Advance(sentGrace)
	r = waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
	if !r.GetStepUnconfirmed() || r.GetStepNote() != "screen resyncing" {
		t.Errorf("halted unconfirmed = %+v", r)
	}
	// Both built-ins were confirmed by check_only (steps 0 and 1 passed).
}

// --- mixed versions ---

// A worker whose daemon predates step delivery hands the run back; it goes to
// another worker, and fails only when no eligible worker supports steps.
func TestUnsupportedWorkerRequeues(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 2, nil)
	inner := d.script
	w.mu.Lock()
	w.steps = func(ctx context.Context, w *fakeWorker, req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
		if req.GetSandboxId() == "wa" {
			return nil, status.Error(codes.Unimplemented, "unknown method DeliverWorkerStep")
		}
		return inner(ctx, w, req)
	}
	w.mu.Unlock()
	run := callSeq(t, env, o, "1")
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	if r.GetSandboxId() != "wb" {
		t.Errorf("run went to %s, want wb", r.GetSandboxId())
	}
	// wb busy, wa unsupported: a run whose only allowed worker is wa fails.
	ids := seedLanes(t, rt, map[string][]string{"old": {"wa"}})
	tagged := reviewPR()
	tagged.Name, tagged.LaneIds, tagged.LaneMode = "tagged", []string{ids["old"]}, pb.LaneMode_LANE_MODE_EXCLUSIVE
	if _, err := putAction(env.svc, o.GetId(), tagged); err != nil {
		t.Fatal(err)
	}
	run2, err := env.svc.CallAction(o.GetId(), "tagged", map[string]string{"number": "2", "repo": "r"}, pb.EventKind_EVENT_KIND_USER, "", "")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return runNow(env, o, run2.GetId()).GetState() == pb.RunState_RUN_STATE_FAILED })
	if got := runNow(env, o, run2.GetId()).GetReason(); got != unsupportedReason {
		t.Errorf("reason = %q", got)
	}
}

// --- halts and ResolveRunStep ---

func notAccepted(kind pb.StepKind, note string) func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
	return func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
		if req.GetStep().GetKind() == kind && !req.GetRetry() {
			return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_NOT_ACCEPTED, Note: note}, nil
		}
		return nil, nil
	}
}

// A first step not accepted gives a RUNNING, HALTED run, raises
// RUN_STEP_NOT_ACCEPTED and marks the worker's record halted; R types it once
// more with the same send number.
func TestHaltedFirstStepRetry(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) { d.outcome = notAccepted(pb.StepKind_STEP_KIND_MODEL, "Model 'bogus' not found") })
	run := callSeq(t, env, o, "1")
	r := waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_HALTED)
	if r.GetState() != pb.RunState_RUN_STATE_RUNNING || r.GetStepNote() != "Model 'bogus' not found" {
		t.Fatalf("halted first step = %+v", r)
	}
	waitFor(t, func() bool { return w.get("wa").GetController().GetRun().GetHalted() })
	waitFor(t, func() bool {
		k := notifiedKinds(env)
		return len(k) == 1 && k[0] == pb.NotificationKind_NOTIFICATION_KIND_RUN_STEP_NOT_ACCEPTED
	})
	runs, _ := env.svc.ListRuns(o.GetId())
	if len(runs.GetInFlight()) != 1 {
		t.Errorf("a halted run is in progress: %+v", runs)
	}
	// No review while halted.
	env.clock.Advance(10 * reviewGrace)
	rt.reconcileInFlight("box")
	if st := stateOf(env, o.GetId(), run.GetId()); st != pb.RunState_RUN_STATE_RUNNING {
		t.Fatalf("halted run state = %v", st)
	}
	before := len(stepReqs(w))
	got, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 0, pb.StepResolution_STEP_RESOLUTION_RETRY)
	if err != nil || got.GetStepStatus() == pb.StepStatus_STEP_STATUS_HALTED {
		t.Fatalf("retry = %+v / %v", got, err)
	}
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	retry := stepReqs(w)[before]
	if !retry.GetRetry() || retry.GetStepIndex() != 1 || retry.GetStep().GetKind() != pb.StepKind_STEP_KIND_MODEL {
		t.Errorf("retry request = %+v", retry)
	}
	// A second retry of the same step is refused: the run moved on.
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 0, pb.StepResolution_STEP_RESOLUTION_RETRY); err == nil {
		t.Error("a stale retry is refused")
	}
}

// S skips a halted setup step; X on a setup step fails the run naming it,
// and Clear (only) follows, since a step reached the agent (FR-212, FR-214).
func TestHaltedSetupSkipAndFail(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) { d.outcome = notAccepted(pb.StepKind_STEP_KIND_EFFORT, "picker opened") })
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 1, pb.StepStatus_STEP_STATUS_HALTED)
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 1, pb.StepResolution_STEP_RESOLUTION_SKIP); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	waitFor(t, func() bool { return !w.get("wa").GetController().GetRun().GetHalted() })

	// A second run, failed at its halted model step.
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	d.set(func(d *fakeDaemon) { d.outcome = notAccepted(pb.StepKind_STEP_KIND_MODEL, "Model 'x' not found") })
	run2 := callSeq(t, env, o, "2")
	if _, err := env.svc.MarkWorkerFree(o.GetId(), "wa", false, ""); err == nil {
		t.Fatal("not awaiting review yet")
	}
	waitFor(t, func() bool { rt := mustRT(t, env, o); return rt != nil })
	if err := report(t, mustRT(t, env, o), "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run2.GetId(), 0, pb.StepStatus_STEP_STATUS_HALTED)
	if _, err := env.svc.ResolveRunStep(o.GetId(), run2.GetId(), 0, pb.StepResolution_STEP_RESOLUTION_FAIL); err != nil {
		t.Fatal(err)
	}
	r := runNow(env, o, run2.GetId())
	if r.GetState() != pb.RunState_RUN_STATE_FAILED || r.GetReason() != "failed by the developer at setup step 1/2 (/model opus)" {
		t.Fatalf("failed run = %+v", r)
	}
	waitStep(t, env, o, run2.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	typed := d.typedTexts()
	if typed[len(typed)-1] != "wa: /clear" || strings.Contains(strings.Join(typed, "|"), "pull request 2") {
		t.Errorf("Clear only follows the failed setup: %q", typed)
	}
}

func mustRT(t *testing.T, env *testEnv, o *pb.Orchestrator) *runtime {
	t.Helper()
	rt, err := env.svc.runtimeFor(o.GetId())
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

// A halted action step can't be skipped; X fails the run naming it, and Clear
// follows. On Clear itself: S refused, X holds the sandbox for the developer
// with R still offered, and the daemon's release ends the hold and drops a
// retried Clear still waiting (FR-216, FR-222).
func TestHaltedActionAndClear(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = notAccepted(pb.StepKind_STEP_KIND_ACTION_PROMPT, "text still in the input box")
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 2, pb.StepResolution_STEP_RESOLUTION_SKIP); err == nil || !strings.Contains(err.Error(), "the action prompt cannot be skipped") {
		t.Errorf("skip action = %v", err)
	}
	d.set(func(d *fakeDaemon) {
		d.outcome = notAccepted(pb.StepKind_STEP_KIND_CLEAR, "no new session after /clear")
	})
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 2, pb.StepResolution_STEP_RESOLUTION_FAIL); err != nil {
		t.Fatal(err)
	}
	if r := runNow(env, o, run.GetId()); r.GetReason() != "failed by the developer at the action prompt" {
		t.Errorf("reason = %q", r.GetReason())
	}
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_HALTED)
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_CLEANING_UP {
		t.Fatalf("halted Clear = %+v", r)
	}
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_SKIP); err == nil || !strings.Contains(err.Error(), "Clear cannot be skipped") {
		t.Errorf("skip Clear = %v", err)
	}
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_FAIL); err != nil {
		t.Fatal(err)
	}
	r = runNow(env, o, run.GetId())
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER || r.GetStepStatus() != pb.StepStatus_STEP_STATUS_DONE || r.GetStep() != 3 {
		t.Fatalf("X on Clear = %+v", r)
	}
	waitFor(t, func() bool {
		return w.get("wa").GetController().GetRun().GetHold() == pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER
	})
	if _, err := env.svc.MarkWorkerFree(o.GetId(), "wa", false, ""); err == nil || !strings.Contains(err.Error(), "run /clear in its terminal") {
		t.Errorf("mark free on a developer hold = %v", err)
	}
	// R stays: a retried Clear waits for the agent (busy here) …
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_WORKING })
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_RETRY); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_PENDING)
	// … and the developer's fresh session (the daemon clears the record) ends
	// the hold: the waiting Clear is dropped and the run is done.
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Controller.Run = nil; sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_IDLE })
	r = waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_NONE {
		t.Errorf("released hold = %v", r.GetHold())
	}
	runs, _ := env.svc.ListRuns(o.GetId())
	if len(runs.GetHistory()) != 1 || len(runs.GetInFlight()) != 0 {
		t.Errorf("a released run is history: %+v", runs)
	}
}

// After X on Clear, R is accepted under the hold: the retried Clear carries
// retry, and its fresh session (the daemon releasing) finishes the run.
func TestRetriedClearUnderHold(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = notAccepted(pb.StepKind_STEP_KIND_CLEAR, "no new session after /clear")
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_HALTED)
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_FAIL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		return w.get("wa").GetController().GetRun().GetHold() == pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER
	})
	before := len(stepReqs(w))
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_RETRY); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(stepReqs(w)) > before })
	if req := stepReqs(w)[before]; !req.GetRetry() || req.GetStep().GetKind() != pb.StepKind_STEP_KIND_CLEAR {
		t.Errorf("retried Clear = %+v", req)
	}
	// The retried Clear passed; the daemon ended the hold on its fresh session.
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Controller.Run = nil })
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_NONE {
		t.Errorf("hold = %v", r.GetHold())
	}
}

// A custom post-prompt failed with X drops the remaining custom steps; Clear
// still runs and the worker is freed.
func TestFailCustomCleanup(t *testing.T) {
	a := withSequence(nil, []string{"Summarise {ticket}", "Tidy up"})
	a.Name = "review-pr"
	env, w, o, rt, d := seqEnv(t, 1, a)
	d.set(func(d *fakeDaemon) {
		d.outcome = notAccepted(pb.StepKind_STEP_KIND_CUSTOM, "text still in the input box")
	})
	run, err := env.svc.CallAction(o.GetId(), "review-pr", map[string]string{"ticket": "T-1", "skill": "s", "number": "1", "repo": "acme/web"}, pb.EventKind_EVENT_KIND_USER, "", "")
	if err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_HALTED)
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_FAIL); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 5, pb.StepStatus_STEP_STATUS_DONE)
	if r := runNow(env, o, run.GetId()); r.GetState() != pb.RunState_RUN_STATE_COMPLETED {
		t.Errorf("X on a post-prompt keeps the outcome: %v", r.GetState())
	}
	typed := strings.Join(d.typedTexts(), "|")
	if strings.Contains(typed, "Tidy up") || !strings.HasSuffix(typed, "wa: /clear") {
		t.Errorf("typed = %q", typed)
	}
}

// --- exits and stops ---

// An exit during setup fails the run naming the step; nothing follows, the
// agent being gone (FR-212). The record is cleared.
func TestExitDuringSetup(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) { d.outcome = notAccepted(pb.StepKind_STEP_KIND_EFFORT, "picker opened") })
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 1, pb.StepStatus_STEP_STATUS_HALTED)
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_EXITED })
	waitFor(t, func() bool { return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_FAILED })
	r := runNow(env, o, run.GetId())
	if r.GetReason() != "agent exited during setup step 2/2 (/effort medium)" || r.GetStepStatus() != pb.StepStatus_STEP_STATUS_DONE {
		t.Errorf("failed run = %+v", r)
	}
	waitFor(t, func() bool { return w.get("wa").GetController().GetRun() == nil })
}

// A stop during cleanup drops the remaining steps and holds the sandbox for
// the developer (FR-216); a close on a stopped sandbox does the same.
func TestCleanupOnAStoppedSandbox(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "agent is starting" }
	})
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_PENDING)
	emit(w, "wa", func(sb *pb.Sandbox) { sb.State = pb.SandboxState_SANDBOX_STATE_STOPPED })
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER {
		t.Fatalf("stop during cleanup = %+v", r)
	}

	// Close on a stopped sandbox (kept awaiting review): no cleanup, held.
	env2, w2, o2, rt2, _ := seqEnv(t, 1, nil)
	run2 := callSeq(t, env2, o2, "1")
	waitStep(t, env2, o2, run2.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	turnEnds(w2, "wa")
	waitFor(t, func() bool { rt2.mu.Lock(); defer rt2.mu.Unlock(); return len(rt2.reviewTimers) == 1 })
	env2.clock.Advance(reviewGrace)
	waitFor(t, func() bool { return stateOf(env2, o2.GetId(), run2.GetId()) == pb.RunState_RUN_STATE_AWAITING_REVIEW })
	emit(w2, "wa", func(sb *pb.Sandbox) { sb.State = pb.SandboxState_SANDBOX_STATE_STOPPED })
	waitFor(t, func() bool { return rt2.sandboxRecord("wa").GetState() == pb.SandboxState_SANDBOX_STATE_STOPPED })
	if _, err := env2.svc.MarkWorkerFree(o2.GetId(), "wa", false, ""); err != nil {
		t.Fatal(err)
	}
	r = runNow(env2, o2, run2.GetId())
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER || r.GetStep() != 3 || r.GetStepStatus() != pb.StepStatus_STEP_STATUS_DONE {
		t.Errorf("close on a stopped sandbox = %+v", r)
	}
}

// An exit while cleanup runs (the daemon raising the hold) is adopted: the
// steps are dropped and the hold is NEEDS_DEVELOPER.
func TestExitDuringCleanupAdoptsTheDaemonsHold(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "input box not empty" }
	})
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_PENDING)
	waitFor(t, func() bool {
		return w.get("wa").GetController().GetRun().GetHold() == pb.WorkerHold_WORKER_HOLD_CLEANING_UP
	})
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Controller.Run.Hold = pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER
		sb.Controller.Run.HoldGen = 7
	})
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER {
		t.Errorf("adopted hold = %v", r.GetHold())
	}
	if wr := w.get("wa").GetController().GetRun(); wr.GetHoldGen() != 7 || wr.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER {
		t.Errorf("worker record = %+v", wr)
	}
}

// --- holding runs: removal, retention, reasoning ---

// Removing a held sandbox ends its run's cleanup; failRunsOn returns.
func TestRemovalEndsTheHold(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "input box not empty" }
	})
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_PENDING)
	rt.failRunsOn("wa", "worker detached") // a holding run is not in flight
	w.events <- &pb.Event{Event: &pb.Event_Removed{Removed: &pb.Event_SandboxRemoved{SandboxId: "wa"}}}
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_NONE || r.GetState() != pb.RunState_RUN_STATE_COMPLETED {
		t.Errorf("removed hold = %+v", r)
	}
	if got := outcomesOf(r); got[3] != pb.StepResultOutcome_STEP_RESULT_OUTCOME_DROPPED {
		t.Errorf("a Clear never sent = %v", got) // its overlay row shows it was dropped
	}
}

// Retention never prunes a run holding its sandbox.
func TestRetentionSkipsHoldingRuns(t *testing.T) {
	env, _, o, _, _ := seqEnv(t, 0, nil)
	put := func(id string, hold pb.WorkerHold) {
		if err := env.reg.PutRun(&pb.Run{Id: id, OrchestratorId: o.GetId(), State: pb.RunState_RUN_STATE_COMPLETED, Steps: []*pb.RunStep{{}},
			SandboxId: "wa", Hold: hold, StepStatus: pb.StepStatus_STEP_STATUS_DONE}); err != nil {
			t.Fatal(err)
		}
	}
	held := runID(o.GetId(), 1)
	put(held, pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER)
	for i := 0; i <= historyKeep; i++ {
		put(runID(o.GetId(), uint64(i+2)), pb.WorkerHold_WORKER_HOLD_NONE)
	}
	if err := env.svc.trimHistory(o.GetId()); err != nil {
		t.Fatal(err)
	}
	if _, err := env.reg.GetRun(o.GetId(), held); err != nil {
		t.Errorf("the holding run was pruned: %v", err)
	}
	runs, _ := env.reg.ListRuns(o.GetId())
	if len(runs) != historyKeep+1 {
		t.Errorf("kept %d runs, want %d", len(runs), historyKeep+1)
	}
}

// A review-flag push during a hold keeps the hold, halted and the step fields.
func TestWorkerRunForKeepsHoldAndSteps(t *testing.T) {
	sent := timestamppb.New(time.Unix(100, 0))
	live := &pb.WorkerRun{Id: "r", Action: "a", StepRole: pb.StepRole_STEP_ROLE_CLEANUP, StepIndex: 4, StepSentAt: sent,
		Hold: pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER, HoldGen: 3}
	run := &pb.Run{Id: "r", Action: "a", State: pb.RunState_RUN_STATE_COMPLETED, Steps: []*pb.RunStep{{}}, Hold: pb.WorkerHold_WORKER_HOLD_CLEANING_UP,
		StepStatus: pb.StepStatus_STEP_STATUS_HALTED, StepNote: "picker opened"}
	got := workerRunFor(run, live, false)
	if got.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER || !got.GetHalted() || got.GetStepIndex() != 4 ||
		got.GetStepRole() != pb.StepRole_STEP_ROLE_CLEANUP || got.GetHoldGen() != 3 || got.GetStepNote() != "picker opened" {
		t.Errorf("workerRunFor = %+v", got)
	}
	// A retry pending keeps the record halted, so the worker accepts it.
	run.StepStatus, run.StepSentAt = pb.StepStatus_STEP_STATUS_PENDING, sent
	if !workerRunFor(run, live, false).GetHalted() {
		t.Error("a pending retry stays halted on the worker")
	}
	run.StepSentAt = nil
	if workerRunFor(run, live, false).GetHalted() {
		t.Error("a new step is not halted")
	}
}

// A worker record naming a finished run with no step work is cleared.
func TestStaleRecordCleared(t *testing.T) {
	env, w, o, _, _ := seqEnv(t, 1, nil)
	old, gone := runID(o.GetId(), 90), runID(o.GetId(), 91)
	if err := env.reg.PutRun(&pb.Run{Id: old, OrchestratorId: o.GetId(), State: pb.RunState_RUN_STATE_COMPLETED}); err != nil {
		t.Fatal(err)
	}
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Controller.Run = &pb.WorkerRun{Id: old} })
	waitFor(t, func() bool { return w.get("wa").GetController().GetRun() == nil })
	// And an unknown one.
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Controller.Run = &pb.WorkerRun{Id: gone} })
	waitFor(t, func() bool { return w.get("wa").GetController().GetRun() == nil })
}

// --- owning-daemon restart: a detached agent (T047, research R14) ---

// An orphan's completion report closes an ACTION run; its cleanup can't be
// typed, so the hold is NEEDS_DEVELOPER with the detached note, and the fresh
// session of t → Replace ends it.
func TestOrphanActionRunCloses(t *testing.T) {
	a := withSequence(nil, []string{"Summarise {ticket}"})
	a.Name = "review-pr"
	env, w, o, rt, d := seqEnv(t, 1, a)
	run, err := env.svc.CallAction(o.GetId(), "review-pr", map[string]string{"ticket": "T-1", "skill": "s", "number": "1", "repo": "acme/web"}, pb.EventKind_EVENT_KIND_USER, "", "")
	if err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Agent.AgentCheck = &pb.AgentCheck{State: pb.AgentCheck_STATE_DETACHED, LastStatus: pb.AgentStatus_AGENT_STATUS_WORKING}
	})
	waitFor(t, func() bool { return agentCheck(rt.sandboxRecord("wa")) == pb.AgentCheck_STATE_DETACHED })
	if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_TURN {
		t.Fatalf("an ACTION run is left in flight: %+v", r)
	}
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	r := runNow(env, o, run.GetId())
	if r.GetState() != pb.RunState_RUN_STATE_COMPLETED || r.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER ||
		r.GetStepNote() != orphanCloseHead+"; "+droppedPostNote+" (last: working)" {
		t.Fatalf("orphan close = %+v", r)
	}
	waitFor(t, func() bool {
		return w.get("wa").GetController().GetRun().GetHold() == pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER
	})
	// Replace's fresh startup: the daemon ends the hold.
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Controller.Run = nil; sb.Agent.AgentCheck = nil })
	waitStep(t, env, o, run.GetId(), 4, pb.StepStatus_STEP_STATUS_DONE)
	for _, txt := range d.typedTexts() {
		if strings.Contains(txt, "Summarise") || strings.Contains(txt, "/clear") {
			t.Errorf("nothing is typed into an orphan: %q", txt)
		}
	}
}

// Replace on an ACTION orphan fails the run with the daemon's reason and
// sends no post-prompt and no Clear. A check-failed note is never a reason.
func TestOrphanReplaceFailsTheRun(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	const replaced = "agent replaced by the developer after a daemon restart"
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_EXITED
		sb.Controller.Run.StepNote = replaced
	})
	waitFor(t, func() bool { return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_FAILED })
	r := runNow(env, o, run.GetId())
	if r.GetReason() != replaced || r.GetHold() != pb.WorkerHold_WORKER_HOLD_NONE || r.GetStepStatus() != pb.StepStatus_STEP_STATUS_DONE {
		t.Errorf("replaced run = %+v", r)
	}
	if typed := d.typedTexts(); len(typed) != 3 {
		t.Errorf("nothing after a replace: %q", typed)
	}
	// A check-failed note on the record is not a reason.
	sb := &pb.Sandbox{Controller: &pb.SandboxController{Run: &pb.WorkerRun{Id: "x", StepNote: "can't confirm the agent is still running: boom"}}}
	if got := exitReason(&pb.Run{Id: "x"}, sb); got != "agent exited" {
		t.Errorf("exit reason = %q", got)
	}
	// Nor is a note the orchestrator mirrored there.
	sb.Controller.Run.StepNote = waitingPrefix + "agent is working"
	if got := exitReason(&pb.Run{Id: "x"}, sb); got != "agent exited" {
		t.Errorf("exit reason on a mirrored note = %q", got)
	}
}

// A setup step halts when its agent is detached; R stops the orphan and
// starts a fresh agent (restart), then re-sends every pre-step from step 0
// as new sends, so the action prompt follows /model and /effort on the fresh
// agent (SC-001). S is refused for such a halt; X fails the run and leaves
// the sandbox held for the developer.
func TestOrphanSetupRestart(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(req *pb.DeliverWorkerStepRequest) string { return pickKind(req, pb.StepKind_STEP_KIND_EFFORT) }
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 1, pb.StepStatus_STEP_STATUS_PENDING)
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Agent.AgentCheck = &pb.AgentCheck{State: pb.AgentCheck_STATE_DETACHED, LastStatus: pb.AgentStatus_AGENT_STATUS_IDLE}
	})
	r := waitStep(t, env, o, run.GetId(), 1, pb.StepStatus_STEP_STATUS_HALTED)
	if r.GetStepNote() != orphanNote+orphanSetupTail+" (last: idle)" || r.GetStepSentBeforeRestart() {
		t.Fatalf("restart halt = %+v", r)
	}
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 1, pb.StepResolution_STEP_RESOLUTION_SKIP); err == nil || !strings.Contains(err.Error(), "restart setup with R") {
		t.Errorf("skip on a restart halt = %v", err)
	}
	d.set(func(d *fakeDaemon) { d.refuse = nil })
	before := len(stepReqs(w))
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 1, pb.StepResolution_STEP_RESOLUTION_RETRY); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(stepReqs(w)) > before })
	restart := stepReqs(w)[before]
	if !restart.GetRestart() || restart.GetStep().GetKind() != pb.StepKind_STEP_KIND_MODEL {
		t.Fatalf("restart request = %+v", restart)
	}
	// The fresh agent comes up.
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_IDLE })
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	typed := d.typedTexts()
	want := []string{"wa: /model opus", "wa: /model opus", "wa: /effort medium", "wa: Review pull request 1 in acme/web and leave review comments."}
	if strings.Join(typed, "|") != strings.Join(want, "|") {
		t.Errorf("typed = %q, want %q", typed, want)
	}
	reqs := stepReqs(w)
	for i := 1; i < len(reqs); i++ {
		if reqs[i].GetStepIndex() < reqs[i-1].GetStepIndex() {
			t.Errorf("send numbers only grow: %d then %d", reqs[i-1].GetStepIndex(), reqs[i].GetStepIndex())
		}
	}

	// X on a restart halt: failed, and the orphan holds the sandbox.
	env2, w2, o2, _, d2 := seqEnv(t, 1, nil)
	d2.set(func(d *fakeDaemon) {
		d.refuse = func(req *pb.DeliverWorkerStepRequest) string { return pickKind(req, pb.StepKind_STEP_KIND_EFFORT) }
	})
	run2 := callSeq(t, env2, o2, "1")
	waitStep(t, env2, o2, run2.GetId(), 1, pb.StepStatus_STEP_STATUS_PENDING)
	emit(w2, "wa", func(sb *pb.Sandbox) { sb.Agent.AgentCheck = &pb.AgentCheck{State: pb.AgentCheck_STATE_DETACHED} })
	waitStep(t, env2, o2, run2.GetId(), 1, pb.StepStatus_STEP_STATUS_HALTED)
	if _, err := env2.svc.ResolveRunStep(o2.GetId(), run2.GetId(), 1, pb.StepResolution_STEP_RESOLUTION_FAIL); err != nil {
		t.Fatal(err)
	}
	r = runNow(env2, o2, run2.GetId())
	if r.GetState() != pb.RunState_RUN_STATE_FAILED || r.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER {
		t.Errorf("X on a restart halt = %+v", r)
	}
}

func pickKind(req *pb.DeliverWorkerStepRequest, k pb.StepKind) string {
	if req.GetStep().GetKind() == k {
		return "input box not empty"
	}
	return ""
}

// A claimed run whose worker turns out detached goes back to the queue, and
// dispatch skips that worker.
func TestOrphanWorkerIsNotClaimed(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "agent detached by a daemon restart" }
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_PENDING)
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.AgentCheck = &pb.AgentCheck{State: pb.AgentCheck_STATE_DETACHED} })
	waitFor(t, func() bool { return runNow(env, o, run.GetId()).GetSandboxId() == "" })
	settle(t, rt)
	if r := runNow(env, o, run.GetId()); r.GetState() != pb.RunState_RUN_STATE_QUEUED || r.GetSandboxId() != "" {
		t.Errorf("unclaimed run = %+v", r)
	}
}

// --- small pure helpers ---

func TestStepHelpers(t *testing.T) {
	run := &pb.Run{Steps: []*pb.RunStep{
		{Role: pb.StepRole_STEP_ROLE_SETUP, Kind: pb.StepKind_STEP_KIND_CUSTOM, Text: strings.Repeat("long words ", 10)},
		{Role: pb.StepRole_STEP_ROLE_ACTION, Kind: pb.StepKind_STEP_KIND_ACTION_PROMPT},
		{Role: pb.StepRole_STEP_ROLE_CLEANUP, Kind: pb.StepKind_STEP_KIND_CLEAR, Text: "/clear"},
	}}
	if got := stepLabel(run); !strings.HasPrefix(got, "setup step 1/1 (long words") || !strings.HasSuffix(got, "…)") {
		t.Errorf("label = %q", got)
	}
	run.Step = 2
	if got := stepLabel(run); got != "cleanup step 1/1 (/clear)" {
		t.Errorf("label = %q", got)
	}
	run.Step = 9
	if got := stepLabel(run); got != "the sequence" {
		t.Errorf("label = %q", got)
	}
	cases := map[codes.Code]stepResult{
		codes.AlreadyExists: resSent, codes.Unimplemented: resUnsupported, codes.InvalidArgument: resInvalid,
		codes.FailedPrecondition: resRefused, codes.NotFound: resRefused, codes.Unavailable: resTransport,
	}
	for c, want := range cases {
		if got := classifyStep(status.Error(c, "x")); got != want {
			t.Errorf("classify(%v) = %v, want %v", c, got, want)
		}
	}
	if got := refusalReason(fp("input box not empty")); got != "input box not empty" {
		t.Errorf("reason = %q", got)
	}
}

// INVALID_ARGUMENT (an expect outside the fixed sets) halts with the error,
// never retried.
func TestInvalidStepHalts(t *testing.T) {
	env2, w2, o2, _, _ := seqEnv(t, 1, nil)
	w2.mu.Lock()
	w2.steps = func(ctx context.Context, w *fakeWorker, req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
		return nil, status.Error(codes.InvalidArgument, "invalid: model \"bogus\" is not one of opus, fable, sonnet, haiku")
	}
	w2.mu.Unlock()
	run := callSeq(t, env2, o2, "1")
	waitFor(t, func() bool { return runNow(env2, o2, run.GetId()).GetStepStatus() == pb.StepStatus_STEP_STATUS_HALTED })
	if r := runNow(env2, o2, run.GetId()); !strings.Contains(r.GetStepNote(), "is not one of") {
		t.Errorf("invalid halt = %+v", r)
	}
	if n := len(stepReqs(w2)); n != 1 {
		t.Errorf("an invalid step is never retried: %d calls", n)
	}
	// Still QUEUED, nothing typed: dropping the worker puts it back in the queue.
	// The last open-lane worker: the guard's list is confirmed (SWI-18).
	imp, _ := env2.svc.CheckLaneChange(&pb.CheckLaneChangeRequest{OrchestratorId: o2.GetId(), Change: &pb.CheckLaneChangeRequest_DetachWorker{DetachWorker: &pb.DetachWorkerRequest{SandboxId: "wa"}}})
	guard := &pb.LaneGuardConfirm{UnlanedActions: imp.GetUnlanedActions(), UnlanedRuns: imp.GetUnlanedRuns()}
	if err := env2.svc.DetachWorker(context.Background(), o2.GetId(), "wa", guard); err != nil {
		t.Fatal(err)
	}
	if r := runNow(env2, o2, run.GetId()); r.GetState() != pb.RunState_RUN_STATE_QUEUED || r.GetSandboxId() != "" {
		t.Errorf("after the worker is dropped = %+v", r)
	}
}

// A pinned Model step (SWI-34) refused by a worker daemon that knows only the
// family aliases halts naming that cause; other INVALID_ARGUMENT notes are the
// worker's reason as given.
func TestInvalidPinnedModelStepNamesTheOldDaemon(t *testing.T) {
	pinned := reviewPR()
	pinned.Sequence = &pb.ActionSequence{ModelEnabled: true, Model: pb.ModelChoice_MODEL_CHOICE_FABLE, ModelId: "claude-fable-5", EffortEnabled: true, Effort: pb.EffortChoice_EFFORT_CHOICE_MEDIUM, ClearEnabled: true}
	env2, w2, o2, _, _ := seqEnv(t, 1, pinned)
	w2.mu.Lock()
	w2.steps = func(ctx context.Context, w *fakeWorker, req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
		return nil, status.Error(codes.InvalidArgument, "invalid: model \"Fable 5\" is not one of opus, fable, sonnet, haiku")
	}
	w2.mu.Unlock()
	run := callSeq(t, env2, o2, "1")
	waitFor(t, func() bool { return runNow(env2, o2, run.GetId()).GetStepStatus() == pb.StepStatus_STEP_STATUS_HALTED })
	r := runNow(env2, o2, run.GetId())
	if r.GetSteps()[0].GetText() != "/model claude-fable-5" || !strings.HasSuffix(r.GetStepNote(), "is not one of opus, fable, sonnet, haiku — the worker's daemon predates pinned models: update it, or skip the step") {
		t.Errorf("pinned halt = %+v", r)
	}
	for name, c := range map[string]struct {
		step *pb.RunStep
		msg  string
	}{
		"alias step":               {&pb.RunStep{Kind: pb.StepKind_STEP_KIND_MODEL, Expect: "Opus"}, `model "bogus" is not one of opus, fable, sonnet, haiku`},
		"today's daemon's refusal": {&pb.RunStep{Kind: pb.StepKind_STEP_KIND_MODEL, Expect: "Fable 5"}, `model "Fable 5" is neither a family (opus, fable, sonnet, haiku) nor a model name (Fable 5.1)`},
		"another kind":             {&pb.RunStep{Kind: pb.StepKind_STEP_KIND_EFFORT, Expect: "Fable 5"}, `effort "Fable 5" is not one of low, medium`},
		"another reason, pinned":   {&pb.RunStep{Kind: pb.StepKind_STEP_KIND_MODEL, Expect: "Fable 5"}, `the step has no text`},
	} {
		run := &pb.Run{Steps: []*pb.RunStep{c.step}}
		if got := invalidNote(run, status.Error(codes.InvalidArgument, c.msg)); got != c.msg {
			t.Errorf("%s: note %q, want the reason as given", name, got)
		}
	}
	if got := invalidNote(&pb.Run{}, status.Error(codes.InvalidArgument, "x")); got != "x" {
		t.Errorf("no step: %q", got)
	}
	outside := &pb.Run{Steps: []*pb.RunStep{{Kind: pb.StepKind_STEP_KIND_MODEL, Expect: "Fable 9"}}}
	if got := invalidNote(outside, status.Error(codes.InvalidArgument, `model "Fable 9" is not one of opus, fable, sonnet, haiku`)); !strings.HasSuffix(got, "predates pinned models: update it, or skip the step") {
		t.Errorf("a pin outside the catalog on an old daemon: %q", got)
	}
}

// --- custom pre- and post-prompts (US2, T035) ---

// callTicket calls review-pr with a ticket (the custom steps' placeholder).
func callTicket(t *testing.T, env *testEnv, o *pb.Orchestrator, number, ticket string) *pb.Run {
	t.Helper()
	run, err := env.svc.CallAction(o.GetId(), "review-pr", map[string]string{"ticket": ticket, "number": number, "repo": "acme/web"}, pb.EventKind_EVENT_KIND_USER, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// endTurn ends the current step's turn with the clock first moved on, so the
// next step's send is after this turn end (a turn end at the same instant
// would finish it too).
func endTurn(env *testEnv, w *fakeWorker) {
	env.clock.Advance(5 * time.Second)
	turnEnds(w, "wa")
}

// Custom prompts run around the built-ins in their listed order (US2 #2):
// /model, /effort, the pre-prompts, the action prompt, then after the report
// the post-prompts and /clear last. Placeholders are filled per call.
func TestCustomPromptsOrderAndPlaceholders(t *testing.T) {
	a := withSequence([]string{"Open {ticket}", "/use {skill}"}, []string{"Wrap up {ticket}"})
	env, w, o, rt, d := seqEnv(t, 1, a)
	run := callTicket(t, env, o, "1", "T-1")
	run2 := callTicket(t, env, o, "2", "T-2")
	for _, r := range []*pb.Run{run, run2} {
		waitStep(t, env, o, r.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
		endTurn(env, w)
		waitStep(t, env, o, r.GetId(), 3, pb.StepStatus_STEP_STATUS_TURN)
		endTurn(env, w)
		waitStep(t, env, o, r.GetId(), 4, pb.StepStatus_STEP_STATUS_TURN)
		endTurn(env, w)
		waitStep(t, env, o, r.GetId(), 4, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
		if err := report(t, rt, "wa"); err != nil {
			t.Fatal(err)
		}
		waitStep(t, env, o, r.GetId(), 5, pb.StepStatus_STEP_STATUS_TURN)
		endTurn(env, w)
		waitStep(t, env, o, r.GetId(), 6, pb.StepStatus_STEP_STATUS_DONE)
	}
	want := []string{
		"/model opus", "/effort medium", "Open T-1", "/use review", "Review pull request 1 in acme/web and leave review comments.\n\nticket: T-1", "Wrap up T-1", "/clear",
		"/model opus", "/effort medium", "Open T-2", "/use review", "Review pull request 2 in acme/web and leave review comments.\n\nticket: T-2", "Wrap up T-2", "/clear",
	}
	got := d.typedTexts()
	for i := range got {
		got[i] = strings.TrimPrefix(got[i], "wa: ")
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("typed =\n%q\nwant\n%q", got, want)
	}
}

// A pre-prompt that makes the agent ask gives an AWAITING_INPUT run, exactly
// as for the action prompt; once the agent is idle again the sequence goes on
// and the run is RUNNING (US2 #4).
func TestPrePromptNeedsInputContinues(t *testing.T) {
	a := withSequence([]string{"/ask {ticket}"}, nil)
	env, w, o, _, _ := seqEnv(t, 1, a)
	run := callTicket(t, env, o, "1", "T-1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT
		sb.Agent.LastNeedsInputAt = timestamppb.New(sb.GetController().GetRun().GetStepSentAt().AsTime().Add(time.Second))
	})
	waitFor(t, func() bool { return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_AWAITING_INPUT })
	if k := notifiedKinds(env); len(k) != 1 || k[0] != pb.NotificationKind_NOTIFICATION_KIND_RUN_NEEDS_INPUT {
		t.Errorf("notifications = %v", k)
	}
	if r := runNow(env, o, run.GetId()); r.GetStep() != 2 {
		t.Fatalf("a question holds the sequence: step %d", r.GetStep())
	}
	endTurn(env, w)
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_TURN)
	waitFor(t, func() bool { return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_RUNNING })
}

// Idle again in setup with the next step not yet typed (its box busy): the
// run is RUNNING again, never review (FR-209).
func TestPrePromptAnsweredIdleIsRunning(t *testing.T) {
	a := withSequence([]string{"/ask {ticket}"}, nil)
	env, w, o, rt, d := seqEnv(t, 1, a)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(req *pb.DeliverWorkerStepRequest) string {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
				return "input box not empty"
			}
			return ""
		}
	})
	run := callTicket(t, env, o, "1", "T-1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT })
	waitFor(t, func() bool { return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_AWAITING_INPUT })
	endTurn(env, w)
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_PENDING)
	waitFor(t, func() bool { return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_RUNNING })
	// The link's reconcile agrees.
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT })
	waitFor(t, func() bool { return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_AWAITING_INPUT })
	w.update("wa", func(sb *pb.Sandbox) { sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_IDLE })
	rt.mu.Lock()
	rt.sbs["wa"] = w.get("wa")
	rt.mu.Unlock()
	rt.reconcileInFlight("box")
	waitFor(t, func() bool { return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_RUNNING })
}

// cleanupAsks runs a run with custom post-prompts to its first post-prompt,
// whose turn then asks the developer a question.
func cleanupAsks(t *testing.T, env *testEnv, w *fakeWorker, o *pb.Orchestrator, rt *runtime) *pb.Run {
	t.Helper()
	run := callTicket(t, env, o, "1", "T-1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	endTurn(env, w)
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_TURN)
	// Not asking anything yet: a cleaning-up worker can't be marked free.
	if _, err := env.svc.MarkWorkerFree(o.GetId(), "wa", false, ""); !errors.Is(err, ErrPrecondition) || !strings.Contains(err.Error(), "only while its agent asks for input") {
		t.Errorf("mark free of a working cleanup = %v", err)
	}
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT
		sb.Agent.LastNeedsInputAt = timestamppb.New(sb.GetController().GetRun().GetStepSentAt().AsTime().Add(time.Second))
	})
	waitFor(t, func() bool {
		return rt.sandboxRecord("wa").GetAgent().GetStatus() == pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT
	})
	return run
}

// FR-216: freeing a worker whose cleanup asks for input drops the remaining
// custom post-prompts; the hold reads NEEDS_INPUT_FREEING until Clear, sent
// only once the agent is idle at an empty box, finished. The run's outcome is
// never changed by the mark free.
func TestFreeingDuringCleanupWithClear(t *testing.T) {
	a := withSequence(nil, []string{"Ask about {ticket}", "Tidy up"})
	env, w, o, rt, d := seqEnv(t, 1, a)
	run := cleanupAsks(t, env, w, o, rt)
	got, err := env.svc.MarkWorkerFree(o.GetId(), "wa", true, "ignored")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetId() != run.GetId() || got.GetState() != pb.RunState_RUN_STATE_COMPLETED || got.GetSummary() != "done" ||
		got.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_INPUT_FREEING || got.GetStep() != 5 || got.GetStepStatus() != pb.StepStatus_STEP_STATUS_PENDING {
		t.Fatalf("freed run = %+v", got)
	}
	waitFor(t, func() bool {
		return w.get("wa").GetController().GetRun().GetHold() == pb.WorkerHold_WORKER_HOLD_NEEDS_INPUT_FREEING
	})
	// Freeing again is refused; the worker is still held, and takes no run.
	if _, err := env.svc.MarkWorkerFree(o.GetId(), "wa", false, ""); !errors.Is(err, ErrPrecondition) {
		t.Errorf("second mark free = %v", err)
	}
	run2 := callTicket(t, env, o, "2", "T-2")
	env.clock.Advance(stepRetryEvery)
	settle(t, rt)
	if r := runNow(env, o, run2.GetId()); r.GetSandboxId() != "" {
		t.Errorf("a freeing worker takes no run: %+v", r)
	}
	if typed := strings.Join(d.typedTexts(), "|"); strings.Contains(typed, "/clear") {
		t.Fatalf("Clear typed into the question: %q", typed)
	}
	// The developer answers; the agent is idle at an empty box: Clear, free.
	endTurn(env, w)
	r := waitStep(t, env, o, run.GetId(), 5, pb.StepStatus_STEP_STATUS_DONE)
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_NONE || r.GetState() != pb.RunState_RUN_STATE_COMPLETED || r.GetSummary() != "done" || r.GetClosedByDeveloper() {
		t.Errorf("finished run = %+v", r)
	}
	typed := strings.Join(d.typedTexts(), "|")
	if strings.Contains(typed, "Tidy up") || !strings.Contains(typed, "wa: Ask about T-1|wa: /clear") {
		t.Errorf("typed = %q", typed)
	}
	// The post that asked was typed; only the one after it is dropped.
	if got := outcomesOf(r); got[3] != pb.StepResultOutcome_STEP_RESULT_OUTCOME_DONE || got[4] != pb.StepResultOutcome_STEP_RESULT_OUTCOME_DROPPED || got[5] != pb.StepResultOutcome_STEP_RESULT_OUTCOME_DONE {
		t.Errorf("a free drops the posts: %v", got)
	}
	waitFor(t, func() bool { return runNow(env, o, run2.GetId()).GetState() == pb.RunState_RUN_STATE_RUNNING })
}

// FR-216 without Clear: the worker is free at once.
func TestFreeingDuringCleanupWithoutClear(t *testing.T) {
	a := withSequence(nil, []string{"Ask about {ticket}", "Tidy up"})
	a.Sequence.ClearEnabled = false
	env, w, o, rt, d := seqEnv(t, 1, a)
	run := cleanupAsks(t, env, w, o, rt)
	got, err := env.svc.MarkWorkerFree(o.GetId(), "wa", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetHold() != pb.WorkerHold_WORKER_HOLD_NONE || got.GetStepStatus() != pb.StepStatus_STEP_STATUS_DONE || got.GetState() != pb.RunState_RUN_STATE_COMPLETED {
		t.Errorf("freed run = %+v", got)
	}
	waitFor(t, func() bool { return w.get("wa").GetController().GetRun() == nil })
	if runs, _ := env.svc.ListRuns(o.GetId()); len(runs.GetInFlight()) != 0 || len(runs.GetHistory()) != 1 || runs.GetHistory()[0].GetId() != run.GetId() {
		t.Errorf("a freed run is history: %+v", runs)
	}
	if typed := strings.Join(d.typedTexts(), "|"); strings.Contains(typed, "Tidy up") {
		t.Errorf("typed = %q", typed)
	}
}

// A halted Clear is not freed by mark free: R or X on the run decide.
func TestFreeingRefusedOnAHaltedClear(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = notAccepted(pb.StepKind_STEP_KIND_CLEAR, "no new session after /clear")
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	endTurn(env, w)
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_HALTED)
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT })
	waitFor(t, func() bool {
		return rt.sandboxRecord("wa").GetAgent().GetStatus() == pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT
	})
	if _, err := env.svc.MarkWorkerFree(o.GetId(), "wa", false, ""); !errors.Is(err, ErrPrecondition) || !strings.Contains(err.Error(), "Clear of run "+run.GetId()+" is halted") {
		t.Errorf("mark free of a halted Clear = %v", err)
	}
	if r := runNow(env, o, run.GetId()); r.GetHold() != pb.WorkerHold_WORKER_HOLD_CLEANING_UP || r.GetStepStatus() != pb.StepStatus_STEP_STATUS_HALTED {
		t.Errorf("refused mark free changed the run: %+v", r)
	}
}

// --- restart resolution (US3, research R8, T037/T038) ---

// restartOrch restarts the orchestrator's service on the same store while the
// worker's daemon keeps running: outage changes the worker's records (or the
// clock) while it is down, and the new service's first connect reconciles.
// The step timings kept in memory are gone, as after a real restart.
func restartOrch(t *testing.T, env *testEnv, o *pb.Orchestrator, w *fakeWorker, outage func()) *runtime {
	t.Helper()
	// Status events the old service hasn't read would reach the new one late.
	waitFor(t, func() bool { return len(w.events) == 0 })
	env.svc.Stop()
	if outage != nil {
		outage()
	}
	svc := NewService(Deps{Store: env.reg, Hub: env.hub, HostID: "host-m", Dial: env.dials.dial, Clock: env.clock, Logf: t.Logf, DaemonVersion: "test"})
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	env.svc = svc
	rt := mustRT(t, env, o)
	waitFor(t, func() bool { ok, _ := rt.reachability("box"); return ok })
	return rt
}

// sentAfter is a daemon-clock time d after the worker's recorded send.
func sentAfter(sb *pb.Sandbox, d time.Duration) *timestamppb.Timestamp {
	return timestamppb.New(sb.GetController().GetRun().GetStepSentAt().AsTime().Add(d))
}

// lostAnswer answers a custom step's first send with ALREADY_EXISTS after it
// was typed, leaving it SENT (typed, not classified).
func lostAnswer(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
	if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_CUSTOM && !req.GetRetry() {
		return nil, status.Error(codes.AlreadyExists, "step already sent")
	}
	return nil, nil
}

// waitSentSeen waits until a runtime's stepper started timing a SENT step's
// grace (the restarted stepper saw it with no evidence) and armed the wake-up
// that ends it, so the test's clock can't advance before the timer exists.
func waitSentSeen(t *testing.T, rt *runtime, runID string) {
	t.Helper()
	waitFor(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		m := rt.seq.marks[runID]
		return m != nil && !m.sentSeen.IsZero() && m.wake != nil
	})
}

func stepNotAccepted(env *testEnv) bool {
	for _, k := range notifiedKinds(env) {
		if k == pb.NotificationKind_NOTIFICATION_KIND_RUN_STEP_NOT_ACCEPTED {
			return true
		}
	}
	return false
}

// Rule 1: a TURN step classified INPUT_ONLY before the restart skips the
// turn-start test: it waits while the agent still asks, never halting, and
// finishes by the input-only rule once it is idle.
func TestRestartTurnInputOnly(t *testing.T) {
	a := withSequence([]string{"/ask {ticket}"}, nil)
	env, w, o, _, d := seqEnv(t, 1, a)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_CUSTOM {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_MODEL_TURN_INPUT_ONLY}, nil
			}
			return nil, nil
		}
	})
	run := callTicket(t, env, o, "1", "T-1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	restartOrch(t, env, o, w, func() {
		w.update("wa", func(sb *pb.Sandbox) {
			sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT
			sb.Agent.LastNeedsInputAt = sentAfter(sb, time.Second)
		})
	})
	waitFor(t, func() bool { return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_AWAITING_INPUT })
	env.clock.Advance(sentGrace)
	env.clock.Advance(inputOnlyIdle)
	if r := runNow(env, o, run.GetId()); r.GetStep() != 2 || r.GetStepStatus() != pb.StepStatus_STEP_STATUS_TURN {
		t.Fatalf("a TURN step still asking waits: %+v", r)
	}
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_IDLE
		sb.Agent.LastEventAt = sentAfter(sb, 2*time.Second)
	})
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_TURN)
	if stepNotAccepted(env) {
		t.Error("an INPUT_ONLY step never halts on a restart")
	}
}

// Rule 2: a SENT step whose main session reported needs-input after the send
// is that step's model turn, awaited through the question (FR-217).
func TestRestartSentNeedsInputIsAwaited(t *testing.T) {
	a := withSequence([]string{"/ask {ticket}"}, nil)
	env, w, o, _, d := seqEnv(t, 1, a)
	d.set(func(d *fakeDaemon) { d.outcome = lostAnswer })
	run := callTicket(t, env, o, "1", "T-1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
	restartOrch(t, env, o, w, func() {
		w.update("wa", func(sb *pb.Sandbox) {
			sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT
			sb.Agent.LastNeedsInputAt = sentAfter(sb, time.Second)
		})
	})
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	if r.GetStepKindSeen() != pb.StepObserved_STEP_OBSERVED_MODEL_TURN_INPUT_ONLY {
		t.Errorf("kind = %v", r.GetStepKindSeen())
	}
	env.clock.Advance(sentGrace)
	if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_TURN {
		t.Fatalf("awaited step = %+v", r)
	}
	endTurn(env, w)
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_TURN)
	if stepNotAccepted(env) || len(d.typedTexts()) != 4 {
		t.Errorf("nothing re-sent, nothing halted: %q", d.typedTexts())
	}
}

// Rule 4: no evidence after the send halts the step, marked sent before a
// restart, and the halt is written to the worker (controller.run.halted), so
// R's retry passes guard 3a and types it exactly once more.
func TestRestartNoEvidenceHaltsAndRetries(t *testing.T) {
	a := withSequence([]string{"/prepare {ticket}"}, nil)
	env, w, o, _, d := seqEnv(t, 1, a)
	d.set(func(d *fakeDaemon) { d.outcome = lostAnswer })
	run := callTicket(t, env, o, "1", "T-1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
	rt := restartOrch(t, env, o, w, nil)
	waitSentSeen(t, rt, run.GetId())
	if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_SENT {
		t.Fatalf("an empty, ready box alone never finishes a step: %+v", r)
	}
	env.clock.Advance(sentGrace)
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
	if !r.GetStepSentBeforeRestart() || r.GetStepUnconfirmed() || r.GetStepNote() != noEvidenceNote {
		t.Errorf("restart halt = %+v", r)
	}
	waitFor(t, func() bool { return w.get("wa").GetController().GetRun().GetHalted() })
	if !stepNotAccepted(env) {
		t.Error("a restart halt raises RUN_STEP_NOT_ACCEPTED")
	}
	before := len(stepReqs(w))
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 2, pb.StepResolution_STEP_RESOLUTION_RETRY); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	reqs := stepReqs(w)[before:]
	if len(reqs) != 1 || !reqs[0].GetRetry() || reqs[0].GetStepIndex() != stepReqs(w)[before-1].GetStepIndex() {
		t.Errorf("retry requests = %+v", reqs)
	}
	n := 0
	for _, txt := range d.typedTexts() {
		if txt == "wa: /prepare T-1" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("R types the step once more: %d sends", n)
	}
}

// Rule 2: a turn that started and ended during the outage (a submit and a turn
// end after the send, idle) finishes the SENT step.
func TestRestartTurnFinishedDuringOutage(t *testing.T) {
	a := withSequence([]string{"/prepare {ticket}"}, nil)
	env, w, o, _, d := seqEnv(t, 1, a)
	d.set(func(d *fakeDaemon) { d.outcome = lostAnswer })
	run := callTicket(t, env, o, "1", "T-1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
	restartOrch(t, env, o, w, func() {
		w.update("wa", func(sb *pb.Sandbox) {
			sb.Agent.LastSubmitAt = sentAfter(sb, time.Second)
			sb.Agent.LastTurnEndAt = sentAfter(sb, 2*time.Second)
		})
		env.clock.Advance(5 * time.Second)
	})
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_TURN)
	if r.GetStepSentBeforeRestart() || stepNotAccepted(env) {
		t.Errorf("finished step = %+v", r)
	}
}

// Rule 1: a turn still working at resume is awaited to its end.
func TestRestartTurnStillWorking(t *testing.T) {
	env, w, o, _, _ := seqEnv(t, 1, nil)
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	restartOrch(t, env, o, w, func() {
		w.update("wa", func(sb *pb.Sandbox) {
			sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_WORKING
			sb.Agent.LastSubmitAt = sentAfter(sb, time.Second)
		})
	})
	env.clock.Advance(sentGrace)
	env.clock.Advance(reviewGrace)
	if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_TURN || r.GetState() != pb.RunState_RUN_STATE_RUNNING {
		t.Fatalf("a working turn is awaited: %+v", r)
	}
	endTurn(env, w)
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
}

// Rule 3: a built-in left SENT is read back after the restart (check_only),
// never re-typed; Clear's read-back is the daemon's, which requires the clear
// session start after the send (and its own screen).
func TestRestartBuiltinsReadBack(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	resyncing := &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED, Note: "screen resyncing"}
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if k := req.GetStep().GetKind(); (k == pb.StepKind_STEP_KIND_MODEL || k == pb.StepKind_STEP_KIND_CLEAR) && !req.GetRetry() {
				return resyncing, nil
			}
			return nil, nil
		}
		d.check = func(*pb.DeliverWorkerStepRequest) *pb.DeliverWorkerStepResponse { return resyncing }
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 0, pb.StepStatus_STEP_STATUS_SENT)
	waitFor(t, func() bool {
		for _, r := range stepReqs(w) {
			if r.GetCheckOnly() {
				return true
			}
		}
		return false
	})
	// The daemon's read-back, as worker.checkOnly: the confirmation for a
	// built-in, and for Clear a clear session start after the send.
	readBack := func(req *pb.DeliverWorkerStepRequest) *pb.DeliverWorkerStepResponse {
		if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_CLEAR {
			sb := w.get("wa")
			if a := sb.GetAgent(); a.GetLastSessionSource() != "clear" || !after(a.GetLastSessionStartAt(), sb.GetController().GetRun().GetStepSentAt()) {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_NOT_ACCEPTED, Note: "no new session after /clear"}
			}
		}
		return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_AGENT_LOCAL}
	}
	rt := restartOrch(t, env, o, w, func() { d.set(func(d *fakeDaemon) { d.check = readBack }) })
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	endTurn(env, w)
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	// Clear typed, unconfirmed; the screen keeps resyncing until the restart.
	d.set(func(d *fakeDaemon) {
		d.check = func(*pb.DeliverWorkerStepRequest) *pb.DeliverWorkerStepResponse { return resyncing }
	})
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_SENT)
	checks := func() int {
		n := 0
		for _, r := range stepReqs(w) {
			if r.GetCheckOnly() && r.GetStep().GetKind() == pb.StepKind_STEP_KIND_CLEAR {
				n++
			}
		}
		return n
	}
	waitFor(t, func() bool { return checks() > 0 })
	// The clear session start alone is not enough to the orchestrator: the
	// daemon's read-back decides.
	restartOrch(t, env, o, w, func() {
		w.update("wa", func(sb *pb.Sandbox) {
			sb.Agent.LastSessionSource = "clear"
			sb.Agent.LastSessionStartAt = sentAfter(sb, time.Second)
		})
		d.set(func(d *fakeDaemon) { d.check = readBack })
	})
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_NONE {
		t.Errorf("hold = %v", r.GetHold())
	}
	waitFor(t, func() bool { return w.get("wa").GetController().GetRun() == nil })
	if got := d.typedTexts(); len(got) != 4 {
		t.Errorf("nothing re-typed: %q", got)
	}
}

// Rule 3, failed: a Clear with no clear session start after its send halts,
// marked sent before a restart.
func TestRestartClearNotConfirmedHalts(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_CLEAR {
				return nil, status.Error(codes.AlreadyExists, "step already sent")
			}
			return nil, nil
		}
		d.check = func(*pb.DeliverWorkerStepRequest) *pb.DeliverWorkerStepResponse {
			return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED}
		}
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	endTurn(env, w)
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_SENT)
	restartOrch(t, env, o, w, func() {
		d.set(func(d *fakeDaemon) {
			d.check = func(*pb.DeliverWorkerStepRequest) *pb.DeliverWorkerStepResponse {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_NOT_ACCEPTED, Note: "no new session after /clear"}
			}
		})
	})
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_HALTED)
	if !r.GetStepSentBeforeRestart() || r.GetStepNote() != "no new session after /clear" || r.GetHold() != pb.WorkerHold_WORKER_HOLD_CLEANING_UP {
		t.Errorf("halted Clear = %+v", r)
	}
	waitFor(t, func() bool { return w.get("wa").GetController().GetRun().GetHalted() })
}

// A detached agent's built-in has no screen to read back (R14): only hook
// evidence counts, and a probe still pending waits for its answer.
func TestRestartBuiltinOnUnknownAgentWaits(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_EFFORT {
				return nil, status.Error(codes.AlreadyExists, "step already sent")
			}
			return nil, nil
		}
		d.check = func(*pb.DeliverWorkerStepRequest) *pb.DeliverWorkerStepResponse {
			return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED}
		}
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 1, pb.StepStatus_STEP_STATUS_SENT)
	rt := restartOrch(t, env, o, w, func() {
		w.update("wa", func(sb *pb.Sandbox) { sb.Agent.AgentCheck = &pb.AgentCheck{State: pb.AgentCheck_STATE_UNKNOWN} })
		d.set(func(d *fakeDaemon) { d.check = nil })
	})
	before := len(stepReqs(w))
	env.clock.Advance(sentGrace)
	settle(t, rt)
	if r := runNow(env, o, run.GetId()); r.GetStep() != 1 || r.GetStepStatus() != pb.StepStatus_STEP_STATUS_SENT {
		t.Fatalf("a pending probe waits: %+v", r)
	}
	for _, r := range stepReqs(w)[before:] {
		if r.GetCheckOnly() {
			t.Error("no read-back while the probe is pending")
		}
	}
	// The probe clears: the read-back confirms it.
	emit(w, "wa", func(sb *pb.Sandbox) { sb.Agent.AgentCheck = nil })
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
}

// A lost answer on a later step (the action prompt) is resolved on the
// reconnect from the daemon's record: typed → SENT, then the turn's evidence.
func TestRestartLostAnswerOnALaterStep(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	release := make(chan struct{})
	d.set(func(d *fakeDaemon) {
		d.hold = func(req *pb.DeliverWorkerStepRequest) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
				<-release
			}
		}
	})
	run := callSeq(t, env, o, "1")
	waitFor(t, func() bool { return len(d.typedTexts()) == 3 })
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENDING)
	restartOrch(t, env, o, w, func() {
		close(release) // the answer goes to the stopped service
		w.update("wa", func(sb *pb.Sandbox) {
			sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_WORKING
			sb.Agent.LastSubmitAt = sentAfter(sb, time.Second)
		})
	})
	r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	if r.GetStepSentAt() == nil || r.GetStepKindSeen() != pb.StepObserved_STEP_OBSERVED_MODEL_TURN {
		t.Errorf("resolved step = %+v", r)
	}
	if got := d.typedTexts(); len(got) != 3 {
		t.Errorf("nothing re-typed: %q", got)
	}
}

// A retry's lost answer is resolved against the step_sent_at the daemon
// recorded: a retry dropped before the guard (the record still names the
// first send) was not typed and is sent again; one typed whose answer was
// lost (a new record) is SENT, never typed twice.
func TestLostRetryResolvesFromTheRecord(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = notAccepted(pb.StepKind_STEP_KIND_ACTION_PROMPT, "text still in the input box")
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_HALTED)
	w.mu.Lock()
	inner := w.steps
	retries := 0
	w.steps = func(ctx context.Context, w *fakeWorker, req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
		if !req.GetRetry() || req.GetCheckOnly() {
			return inner(ctx, w, req)
		}
		w.mu.Lock()
		retries++
		n := retries
		w.mu.Unlock()
		if n == 1 {
			return nil, status.Error(codes.Unavailable, "connection reset") // never reached the guard
		}
		if _, err := inner(ctx, w, req); err != nil {
			return nil, err
		}
		return nil, status.Error(codes.Unavailable, "connection reset") // typed, answer lost
	}
	w.mu.Unlock()
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 2, pb.StepResolution_STEP_RESOLUTION_RETRY); err != nil {
		t.Fatal(err)
	}
	// Each lost answer waits in SENDING for the next look (a status event).
	waitFor(t, func() bool {
		if runNow(env, o, run.GetId()).GetStepStatus() == pb.StepStatus_STEP_STATUS_SENDING {
			emit(w, "wa", nil)
		}
		return runNow(env, o, run.GetId()).GetStepStatus() == pb.StepStatus_STEP_STATUS_SENT
	})
	r := runNow(env, o, run.GetId())
	if !proto.Equal(r.GetStepSentAt(), w.get("wa").GetController().GetRun().GetStepSentAt()) {
		t.Errorf("SENT at %v, recorded %v", r.GetStepSentAt().AsTime(), w.get("wa").GetController().GetRun().GetStepSentAt().AsTime())
	}
	w.mu.Lock()
	got := retries
	w.mu.Unlock()
	if got != 2 || len(d.typedTexts()) != 4 {
		t.Errorf("retries %d, typed %q (want the action typed twice)", got, d.typedTexts())
	}
}

// An action step resolved by the stepper after a restart, its agent already
// idle with no further status to come, still goes to review (FR-156).
func TestReviewAfterActionResolvedOnRestart(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
				return nil, status.Error(codes.Unavailable, "link blip")
			}
			return nil, nil
		}
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT)
	rt := restartOrch(t, env, o, w, func() {
		w.update("wa", func(sb *pb.Sandbox) {
			sb.Agent.Status = pb.AgentStatus_AGENT_STATUS_IDLE
			sb.Agent.LastSubmitAt = sentAfter(sb, time.Second)
			sb.Agent.LastTurnEndAt = sentAfter(sb, 2*time.Second)
		})
		env.clock.Advance(5 * time.Second)
	})
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	waitFor(t, func() bool {
		env.clock.Advance(reviewGrace)
		settle(t, rt)
		return stateOf(env, o.GetId(), run.GetId()) == pb.RunState_RUN_STATE_AWAITING_REVIEW
	})
}

// While a worker can't be checked for a detached agent, its daemon overlays the
// failure on controller.run.step_note; the run's note follows it both ways and
// the orchestrator never pushes its own note over it (SWI-25 A3).
func TestCheckFailedNoteMirrored(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.refuse = func(req *pb.DeliverWorkerStepRequest) string { return pickKind(req, pb.StepKind_STEP_KIND_EFFORT) }
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 1, pb.StepStatus_STEP_STATUS_PENDING)
	failed := swb.CheckFailedNote("probe: exit status 1")
	emit(w, "wa", func(sb *pb.Sandbox) {
		if sb.GetController().GetRun().GetId() != run.GetId() {
			t.Fatalf("the worker's record holds %q", sb.GetController().GetRun().GetId())
		}
		sb.Agent.AgentCheck = &pb.AgentCheck{State: pb.AgentCheck_STATE_CHECK_FAILED, Error: "probe: exit status 1"}
		sb.Controller.Run.StepNote = failed
	})
	waitFor(t, func() bool { return runNow(env, o, run.GetId()).GetStepNote() == failed })
	if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_PENDING {
		t.Fatalf("the step is held, not moved: %+v", r)
	}
	// The daemon's note is never pushed over.
	if note := emit(w, "wa", nil).GetController().GetRun().GetStepNote(); note != failed {
		t.Errorf("the worker's note was overwritten: %q", note)
	}
	// The check clears and the daemon restores the earlier note: the run follows.
	emit(w, "wa", func(sb *pb.Sandbox) {
		sb.Agent.AgentCheck = nil
		sb.Controller.Run.StepNote = ""
	})
	waitFor(t, func() bool { return runNow(env, o, run.GetId()).GetStepNote() == "" })
	// A live check-failed note is kept by workerRunFor while the check fails;
	// once it doesn't, a stale one is pushed over like any other note.
	live := &pb.WorkerRun{Id: "x", StepNote: failed}
	seq := &pb.Run{Id: "x", StepNote: "waiting: y", Steps: []*pb.RunStep{{}}}
	if got := workerRunFor(seq, live, true).GetStepNote(); got != failed {
		t.Errorf("workerRunFor over an overlay = %q", got)
	}
	if got := workerRunFor(seq, live, false).GetStepNote(); got != "waiting: y" {
		t.Errorf("workerRunFor over a stale overlay = %q", got)
	}
	if got := workerRunFor(seq, &pb.WorkerRun{Id: "x"}, true).GetStepNote(); got != "waiting: y" {
		t.Errorf("workerRunFor = %q", got)
	}
}

// --- SWI-28 ---

// clearHeldRun brings a run to a Clear held for the developer (index 3).
func clearHeldRun(t *testing.T, env *testEnv, w *fakeWorker, o *pb.Orchestrator, rt *runtime, d *fakeDaemon) *pb.Run {
	t.Helper()
	d.set(func(d *fakeDaemon) {
		d.outcome = notAccepted(pb.StepKind_STEP_KIND_CLEAR, "no new session after /clear")
	})
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_HALTED)
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_FAIL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		return w.get("wa").GetController().GetRun().GetHold() == pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER
	})
	return run
}

// X on a held Clear's retry that keeps being refused stops the retries; the
// worker stays held, and R can start them again.
func TestStopHeldClearRetries(t *testing.T) {
	env, w, o, rt, d := seqEnv(t, 1, nil)
	run := clearHeldRun(t, env, w, o, rt, d)
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_FAIL); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("X with no retry going = %v", err)
	}
	d.set(func(d *fakeDaemon) {
		d.refuse = func(*pb.DeliverWorkerStepRequest) string { return "agent is working" }
	})
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_RETRY); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_PENDING)
	for _, res := range []pb.StepResolution{pb.StepResolution_STEP_RESOLUTION_RETRY, pb.StepResolution_STEP_RESOLUTION_SKIP} {
		if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, res); !errors.Is(err, ErrPrecondition) {
			t.Fatalf("%v on a retrying Clear = %v", res, err)
		}
	}
	waitFor(t, func() bool {
		st := runNow(env, o, run.GetId()).GetStepStatus()
		return st == pb.StepStatus_STEP_STATUS_PENDING
	})
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_FAIL); err != nil {
		t.Fatal(err)
	}
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	if r.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER || r.GetStepNote() != clearStoppedNote {
		t.Fatalf("stopped = %+v", r)
	}
	waitFor(t, func() bool { return w.get("wa").GetController().GetRun().GetStepNote() == clearStoppedNote })
	// The ticker kicks nothing more.
	n := len(stepReqs(w))
	for range 3 {
		env.clock.Advance(stepRetryEvery)
		settle(t, rt)
	}
	if got := len(stepReqs(w)); got != n {
		t.Errorf("stopped retries still called the worker: %d → %d", n, got)
	}
	if r := runNow(env, o, run.GetId()); r.GetStepStatus() != pb.StepStatus_STEP_STATUS_DONE {
		t.Errorf("stopped Clear moved: %+v", r)
	}
	// R starts over.
	d.set(func(d *fakeDaemon) { d.refuse = nil; d.outcome = nil })
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_RETRY); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return runNow(env, o, run.GetId()).GetStepNote() != clearStoppedNote })
}

// X while the retried Clear is being sent waits for that send: refused, the stop
// applies; typed, its outcome stands.
func TestStopHeldClearWaitsForTheSend(t *testing.T) {
	for _, c := range []struct {
		name    string
		refused bool
	}{{"refused", true}, {"typed", false}} {
		t.Run(c.name, func(t *testing.T) {
			env, w, o, rt, d := seqEnv(t, 1, nil)
			run := clearHeldRun(t, env, w, o, rt, d)
			entered, release := make(chan struct{}), make(chan struct{})
			d.set(func(d *fakeDaemon) {
				d.hold = func(*pb.DeliverWorkerStepRequest) { close(entered); <-release }
				d.outcome = func(*pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
					if c.refused {
						return nil, status.Error(codes.FailedPrecondition, "agent is working")
					}
					return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_AGENT_LOCAL}, nil
				}
			})
			if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_RETRY); err != nil {
				t.Fatal(err)
			}
			<-entered
			r, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_FAIL)
			if err != nil || r.GetStepStatus() != pb.StepStatus_STEP_STATUS_SENDING {
				t.Fatalf("X in flight = %+v, %v", r, err)
			}
			d.set(func(d *fakeDaemon) { d.hold = nil })
			close(release)
			r = waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
			switch {
			case c.refused && (r.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER || r.GetStepNote() != clearStoppedNote):
				t.Errorf("refused send, stopped = %+v", r)
			case !c.refused && (r.GetHold() != pb.WorkerHold_WORKER_HOLD_NONE || r.GetStepNote() == clearStoppedNote):
				t.Errorf("typed send's outcome stands = %+v", r)
			}
		})
	}
}

func outcomesOf(r *pb.Run) map[int32]pb.StepResultOutcome {
	out := map[int32]pb.StepResultOutcome{}
	for _, res := range r.GetStepResults() {
		out[res.GetIndex()] = res.GetOutcome()
	}
	return out
}

func TestSettleSteps(t *testing.T) {
	const (
		done    = pb.StepResultOutcome_STEP_RESULT_OUTCOME_DONE
		skipped = pb.StepResultOutcome_STEP_RESULT_OUTCOME_SKIPPED
		dropped = pb.StepResultOutcome_STEP_RESULT_OUTCOME_DROPPED
		failed  = pb.StepResultOutcome_STEP_RESULT_OUTCOME_FAILED
	)
	r := &pb.Run{Steps: make([]*pb.RunStep, 5)}
	settleSteps(r, 1, skipped)
	settleSteps(r, 1, done) // a step's first result stands
	if got := outcomesOf(r); got[0] != skipped || len(got) != 1 {
		t.Fatalf("skip = %+v", r.GetStepResults())
	}
	r.Step = 1
	settleSteps(r, 4, failed) // the current one failed, those between dropped
	if got := outcomesOf(r); got[1] != failed || got[2] != dropped || got[3] != dropped || len(got) != 4 {
		t.Fatalf("fail = %v", got)
	}
	r.Step = 4
	settleSteps(r, 4, failed) // nothing to leave
	settleSteps(r, 99, done)  // past the last step stops at it
	if got := outcomesOf(r); got[4] != done || len(got) != 5 {
		t.Fatalf("end = %v", got)
	}
}

// The results a run leaves behind: a developer SKIP, a finished sequence, and a
// failed custom post-prompt with the rest dropped.
func TestStepResultsRecorded(t *testing.T) {
	const (
		done    = pb.StepResultOutcome_STEP_RESULT_OUTCOME_DONE
		skipped = pb.StepResultOutcome_STEP_RESULT_OUTCOME_SKIPPED
		dropped = pb.StepResultOutcome_STEP_RESULT_OUTCOME_DROPPED
		failed  = pb.StepResultOutcome_STEP_RESULT_OUTCOME_FAILED
	)
	env, w, o, rt, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) { d.outcome = notAccepted(pb.StepKind_STEP_KIND_EFFORT, "picker opened") })
	run := callSeq(t, env, o, "1")
	waitStep(t, env, o, run.GetId(), 1, pb.StepStatus_STEP_STATUS_HALTED)
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 1, pb.StepResolution_STEP_RESOLUTION_SKIP); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	r := waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_DONE)
	if got := outcomesOf(r); got[0] != done || got[1] != skipped || got[2] != done || got[3] != done {
		t.Errorf("skip then finish = %v", got)
	}

	a := withSequence(nil, []string{"Summarise {ticket}", "Tidy up"})
	a.Name = "review-pr"
	env, w, o, rt, d = seqEnv(t, 1, a)
	d.set(func(d *fakeDaemon) {
		d.outcome = notAccepted(pb.StepKind_STEP_KIND_CUSTOM, "text still in the input box")
	})
	run, err := env.svc.CallAction(o.GetId(), "review-pr", map[string]string{"ticket": "T-1", "skill": "s", "number": "1", "repo": "acme/web"}, pb.EventKind_EVENT_KIND_USER, "", "")
	if err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_TURN)
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
	if err := report(t, rt, "wa"); err != nil {
		t.Fatal(err)
	}
	waitStep(t, env, o, run.GetId(), 3, pb.StepStatus_STEP_STATUS_HALTED)
	if _, err := env.svc.ResolveRunStep(o.GetId(), run.GetId(), 3, pb.StepResolution_STEP_RESOLUTION_FAIL); err != nil {
		t.Fatal(err)
	}
	r = waitStep(t, env, o, run.GetId(), 5, pb.StepStatus_STEP_STATUS_DONE)
	if got := outcomesOf(r); got[2] != done || got[3] != failed || got[4] != dropped || got[5] != done {
		t.Errorf("failed post = %v", got)
	}
}

// A hold for the developer drops the posts between the current step and Clear,
// which keeps no result: R may still retry it.
// A detached agent's hold note says what frees the worker and that the retries
// stopped within the row's 90 columns, however long the detail after them is
// (SWI-28's room for the stop note, SWI-25 A6's detail).
func TestDetachedHoldNoteKeepsItsDetailLast(t *testing.T) {
	_, _, _, rt, _ := seqEnv(t, 1, nil)
	sb := &pb.Sandbox{Agent: &pb.AgentSession{AgentCheck: &pb.AgentCheck{
		State:      pb.AgentCheck_STATE_DETACHED,
		LastStatus: pb.AgentStatus_AGENT_STATUS_WORKING,
		Processes:  4,
	}}}
	l := &pb.Run{Step: 0, Steps: []*pb.RunStep{
		{Role: pb.StepRole_STEP_ROLE_CLEANUP, Kind: pb.StepKind_STEP_KIND_CUSTOM},
		{Role: pb.StepRole_STEP_ROLE_CLEANUP, Kind: pb.StepKind_STEP_KIND_CLEAR},
	}}
	rt.toDeveloperLocked(l, sb, clearStoppedNote)
	head := orphanCloseHead + "; " + droppedPostNote + "; " + clearStoppedNote
	if want := head + " (last: working, 4 procs)"; l.GetStepNote() != want {
		t.Errorf("note = %q, want %q", l.GetStepNote(), want)
	}
	if len(head) > 90 {
		t.Errorf("%q is %d columns: the row cuts its note at 90", head, len(head))
	}
}

// The restart-halt note keeps R's hint ahead of the detail, so the Jobs row,
// which cuts a halted run's note at 60 columns (TUI runStepDetail), still
// shows it however long the detail is.
func TestRestartHaltNoteKeepsItsDetailLast(t *testing.T) {
	sb := &pb.Sandbox{Agent: &pb.AgentSession{AgentCheck: &pb.AgentCheck{
		State:      pb.AgentCheck_STATE_DETACHED,
		LastStatus: pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT,
		LastSeenAt: timestamppb.New(time.Date(2026, 1, 2, 15, 4, 0, 0, time.UTC)),
		Processes:  4,
	}}}
	note := orphanSetupNote(sb)
	if !strings.HasPrefix(note, orphanNote+orphanSetupTail+" (last: waiting for input, Jan 2 ") || !strings.HasSuffix(note, ", 4 procs)") {
		t.Errorf("note = %q", note)
	}
	if cut := []rune(note)[:60]; !strings.Contains(string(cut), "R restarts setup") {
		t.Errorf("a 60-column cut %q loses R's hint", string(cut))
	}
}

func TestStepResultsHoldDropsThePosts(t *testing.T) {
	_, _, _, rt, _ := seqEnv(t, 1, nil)
	l := &pb.Run{Step: 1, Steps: []*pb.RunStep{
		{Role: pb.StepRole_STEP_ROLE_ACTION, Kind: pb.StepKind_STEP_KIND_ACTION_PROMPT},
		{Role: pb.StepRole_STEP_ROLE_CLEANUP, Kind: pb.StepKind_STEP_KIND_CUSTOM},
		{Role: pb.StepRole_STEP_ROLE_CLEANUP, Kind: pb.StepKind_STEP_KIND_CUSTOM},
		{Role: pb.StepRole_STEP_ROLE_CLEANUP, Kind: pb.StepKind_STEP_KIND_CLEAR},
	}}
	rt.toDeveloperLocked(l, nil)
	got := outcomesOf(l)
	if got[1] != pb.StepResultOutcome_STEP_RESULT_OUTCOME_DROPPED || got[2] != pb.StepResultOutcome_STEP_RESULT_OUTCOME_DROPPED || len(got) != 2 || l.GetStep() != 3 {
		t.Errorf("hold = %v at step %d", got, l.GetStep())
	}
}

// An action prompt left UNCONFIRMED finishes on a turn end recorded after its
// send, its start report lost, rather than halting at sentGrace.
func TestUnconfirmedActionFinishesOnTurnEnd(t *testing.T) {
	env, w, o, _, d := seqEnv(t, 1, nil)
	d.set(func(d *fakeDaemon) {
		d.outcome = func(req *pb.DeliverWorkerStepRequest) (*pb.DeliverWorkerStepResponse, error) {
			if req.GetStep().GetKind() == pb.StepKind_STEP_KIND_ACTION_PROMPT {
				return &pb.DeliverWorkerStepResponse{Outcome: pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED, Note: "no turn evidence"}, nil
			}
			return nil, nil
		}
	})
	run := callSeq(t, env, o, "1")
	if r := waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_SENT); !r.GetStepUnconfirmed() {
		t.Fatalf("unconfirmed action = %+v", r)
	}
	turnEnds(w, "wa")
	waitStep(t, env, o, run.GetId(), 2, pb.StepStatus_STEP_STATUS_AWAIT_CLOSE)
}

func TestReleasedAndHeldStepResults(t *testing.T) {
	const dropped = pb.StepResultOutcome_STEP_RESULT_OUTCOME_DROPPED
	steps := []*pb.RunStep{
		{Role: pb.StepRole_STEP_ROLE_ACTION, Kind: pb.StepKind_STEP_KIND_ACTION_PROMPT},
		{Role: pb.StepRole_STEP_ROLE_CLEANUP, Kind: pb.StepKind_STEP_KIND_CUSTOM},
		{Role: pb.StepRole_STEP_ROLE_CLEANUP, Kind: pb.StepKind_STEP_KIND_CLEAR},
	}
	post := &pb.Run{Steps: steps, Step: 1}
	settleReleased(post)
	if got := outcomesOf(post); got[1] != dropped || got[2] != dropped {
		t.Errorf("released at a post = %v", got)
	}
	pending := &pb.Run{Steps: steps, Step: 2, StepStatus: pb.StepStatus_STEP_STATUS_PENDING}
	settleReleased(pending)
	if got := outcomesOf(pending); got[2] != dropped {
		t.Errorf("released at a Clear never sent = %v", got)
	}
	typed := &pb.Run{Steps: steps, Step: 2, StepStatus: pb.StepStatus_STEP_STATUS_SENT}
	settleReleased(typed)
	if len(typed.GetStepResults()) != 0 {
		t.Errorf("released at a Clear typed = %v", typed.GetStepResults())
	}
	// A failed run held for the developer shows the step it failed at.
	_, _, _, rt, _ := seqEnv(t, 1, nil)
	l := &pb.Run{Steps: steps, Step: 0, State: pb.RunState_RUN_STATE_FAILED, StepSentAt: timestamppb.Now()}
	rt.toDeveloperLocked(l, nil)
	if got := outcomesOf(l); got[0] != pb.StepResultOutcome_STEP_RESULT_OUTCOME_FAILED || got[1] != dropped {
		t.Errorf("failed then held = %v", got)
	}
}

func TestClosedOutcome(t *testing.T) {
	const (
		done    = pb.StepResultOutcome_STEP_RESULT_OUTCOME_DONE
		dropped = pb.StepResultOutcome_STEP_RESULT_OUTCOME_DROPPED
		failed  = pb.StepResultOutcome_STEP_RESULT_OUTCOME_FAILED
	)
	steps := []*pb.RunStep{{Role: pb.StepRole_STEP_ROLE_SETUP, Kind: pb.StepKind_STEP_KIND_MODEL}}
	sent := timestamppb.Now()
	for _, c := range []struct {
		name string
		run  *pb.Run
		want pb.StepResultOutcome
	}{
		{"failed, typed", &pb.Run{Steps: steps, State: pb.RunState_RUN_STATE_FAILED, StepSentAt: sent}, failed},
		{"failed, halted", &pb.Run{Steps: steps, State: pb.RunState_RUN_STATE_FAILED, StepStatus: pb.StepStatus_STEP_STATUS_HALTED}, failed},
		{"failed, the next step never sent", &pb.Run{Steps: steps, State: pb.RunState_RUN_STATE_FAILED, StepStatus: pb.StepStatus_STEP_STATUS_PENDING}, dropped},
		{"cancelled", &pb.Run{Steps: steps, State: pb.RunState_RUN_STATE_CANCELLED}, dropped},
	} {
		if got := closedOutcome(c.run); got != c.want {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
	}
	// A typed step is not dropped, whatever freed its run.
	r := &pb.Run{Steps: append(steps, steps...), StepSentAt: sent}
	settleSteps(r, 2, dropped)
	if got := outcomesOf(r); got[0] != done || got[1] != dropped {
		t.Errorf("typed then freed = %v", got)
	}
	// Nor is one halted as not accepted: it failed.
	r = &pb.Run{Steps: steps, StepSentAt: sent, StepStatus: pb.StepStatus_STEP_STATUS_HALTED}
	settleSteps(r, 1, dropped)
	if got := outcomesOf(r); got[0] != failed {
		t.Errorf("halted then released = %v", got)
	}
	// Closed by a report with a step never sent: it isn't a finished step.
	_, _, _, rt, _ := seqEnv(t, 1, nil)
	two := []*pb.RunStep{
		{Role: pb.StepRole_STEP_ROLE_SETUP, Kind: pb.StepKind_STEP_KIND_MODEL},
		{Role: pb.StepRole_STEP_ROLE_CLEANUP, Kind: pb.StepKind_STEP_KIND_CUSTOM},
	}
	r = &pb.Run{Steps: two, StepStatus: pb.StepStatus_STEP_STATUS_PENDING}
	rt.beginCleanupLocked(r, nil)
	if got := outcomesOf(r); got[0] != dropped {
		t.Errorf("reported with an unsent step = %v", got)
	}
	// With no Clear, a hold keeps what the typed step did and drops the rest.
	r = &pb.Run{Steps: []*pb.RunStep{two[1], two[1]}, StepSentAt: sent}
	rt.toDeveloperLocked(r, nil)
	if got := outcomesOf(r); got[0] != done || got[1] != dropped {
		t.Errorf("hold with no Clear = %v", got)
	}
}
