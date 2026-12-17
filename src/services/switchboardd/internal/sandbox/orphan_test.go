package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	swb "github.com/jamesclark123/switchboard/libs/switchboard-proto"
	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/agent"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/registry"
)

// --- fakes (SWI-17, research R14) ---

// probeRunner is a fakeRunner whose `sbx exec` answers the probe and reap
// scripts with canned output, recording every runtime call in order. hook
// (may block) runs on each exec and runtime call.
type probeRunner struct {
	*fakeRunner
	pmu      sync.Mutex
	out      map[string]string // ref -> probe answer; missing = the exec fails
	slow     map[string]bool   // ref -> the probe exec hangs until its context ends
	reapOut  string
	reapFail bool
	stopErr  error
	kitErr   error
	calls    []string
	hook     func(kind, ref string)
	listHook func() // may block; runs on each ListStatuses
	mcpHang  bool   // an `sbx mcp` call hangs until its context ends
	mcpVia   Runner // when set, `sbx mcp` calls run through it
}

func newProbeRunner() *probeRunner {
	return &probeRunner{fakeRunner: newFakeRunner(), out: map[string]string{}, slow: map[string]bool{}, reapOut: "agent\t/c\nnofile\nreaped\t1\n"}
}

func (p *probeRunner) record(kind, ref string) {
	p.pmu.Lock()
	p.calls = append(p.calls, kind+" "+ref)
	hook := p.hook
	p.pmu.Unlock()
	if hook != nil {
		hook(kind, ref)
	}
}

func (p *probeRunner) setHook(fn func(kind, ref string)) {
	p.pmu.Lock()
	p.hook = fn
	p.pmu.Unlock()
}

func (p *probeRunner) setOut(ref, out string) {
	p.pmu.Lock()
	p.out[ref] = out
	p.pmu.Unlock()
}

func (p *probeRunner) callLog() []string {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	return append([]string(nil), p.calls...)
}

func (p *probeRunner) count(kind string) int {
	n := 0
	for _, c := range p.callLog() {
		if strings.HasPrefix(c, kind+" ") {
			n++
		}
	}
	return n
}

func (p *probeRunner) Exec(ctx context.Context, ref string, argv []string) *exec.Cmd {
	script := argv[len(argv)-1]
	kind := "probe"
	if strings.Contains(script, "reaped") {
		kind = "reap"
	}
	p.record(kind, ref)
	p.pmu.Lock()
	defer p.pmu.Unlock()
	if kind == "reap" {
		if p.reapFail {
			return exec.CommandContext(ctx, "false")
		}
		return exec.CommandContext(ctx, "printf", "%s", p.reapOut)
	}
	if p.slow[ref] {
		return exec.CommandContext(ctx, "sleep", "30")
	}
	out, ok := p.out[ref]
	if !ok {
		return exec.CommandContext(ctx, "false")
	}
	return exec.CommandContext(ctx, "printf", "%s", out)
}

func (p *probeRunner) ListStatuses(ctx context.Context) (map[string]string, error) {
	p.pmu.Lock()
	hook := p.listHook
	p.pmu.Unlock()
	if hook != nil {
		hook()
	}
	return p.fakeRunner.ListStatuses(ctx)
}

func (p *probeRunner) Stop(ctx context.Context, ref string) error {
	p.record("stop", ref)
	p.pmu.Lock()
	err := p.stopErr
	p.pmu.Unlock()
	if err != nil {
		return err
	}
	return p.fakeRunner.Stop(ctx, ref)
}

func (p *probeRunner) Start(ctx context.Context, ref string) error {
	p.record("start", ref)
	return p.fakeRunner.Start(ctx, ref)
}

func (p *probeRunner) Destroy(ctx context.Context, ref string) error {
	p.record("destroy", ref)
	return p.fakeRunner.Destroy(ctx, ref)
}

// mcpCall records an `sbx mcp` call and reports how a hanging one ended.
func (p *probeRunner) mcpCall(ctx context.Context, kind, ref string) (hung bool, err error) {
	p.record(kind, ref)
	p.pmu.Lock()
	hung = p.mcpHang
	p.pmu.Unlock()
	if hung {
		<-ctx.Done()
		err = ctx.Err()
	}
	return hung, err
}

func (p *probeRunner) LoadMcp(ctx context.Context, ref, name string, log func(string)) error {
	p.pmu.Lock()
	via := p.mcpVia
	p.pmu.Unlock()
	if via != nil {
		return via.LoadMcp(ctx, ref, name, log)
	}
	if hung, err := p.mcpCall(ctx, "load", ref); hung {
		return err
	}
	return p.fakeRunner.LoadMcp(ctx, ref, name, log)
}

func (p *probeRunner) UnloadMcp(ctx context.Context, ref, name string, log func(string)) error {
	if hung, err := p.mcpCall(ctx, "unload", ref); hung {
		return err
	}
	return p.fakeRunner.UnloadMcp(ctx, ref, name, log)
}

func (p *probeRunner) AddKit(ctx context.Context, ref, src string, log func(string)) error {
	p.record("kit", ref)
	p.pmu.Lock()
	err := p.kitErr
	p.pmu.Unlock()
	if err != nil {
		return err
	}
	return p.fakeRunner.AddKit(ctx, ref, src, log)
}

// fakeTokens is the hook-token index.
type fakeTokens struct {
	mu        sync.Mutex
	unretired map[string][]int64
	counter   map[string]int64
	bound     []agent.ProbedAgent
}

func newFakeTokens() *fakeTokens {
	return &fakeTokens{unretired: map[string][]int64{}, counter: map[string]int64{}}
}

func (f *fakeTokens) issue(id string, gen int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unretired[id] = append(f.unretired[id], gen)
	f.counter[id] = max(f.counter[id], gen)
}

func (f *fakeTokens) Unretired(id string) []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.unretired[id]...)
}

func (f *fakeTokens) Generation(id string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counter[id]
}

func (f *fakeTokens) Retire(id string, gen int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unretired[id] = slices.DeleteFunc(f.unretired[id], func(g int64) bool { return g == gen })
}

func (f *fakeTokens) BindFromProbe(_ string, p agent.ProbedAgent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bound = append(f.bound, p)
	return nil
}

type fakeLive struct {
	mu sync.Mutex
	m  map[string]int64
}

func (f *fakeLive) LiveGen(id string) (int64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.m[id]
	return g, ok
}

type fakeNotes struct {
	mu   sync.Mutex
	msgs []string
}

func (f *fakeNotes) EmitNotification(id string, kind pb.NotificationKind, msg string, _ time.Time) *pb.NotificationEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, fmt.Sprintf("%s %s %s", id, kind, msg))
	return nil
}

// EmitHostNotification records a host-level notice as "* <kind> <msg> [ids]"
// (ids sorted: probes end in any order).
func (f *fakeNotes) EmitHostNotification(kind pb.NotificationKind, msg string, affected []*pb.NotificationEvent_AffectedSandbox, _ time.Time) *pb.NotificationEvent {
	ids := make([]string, 0, len(affected))
	for _, a := range affected {
		ids = append(ids, a.GetSandboxId())
	}
	slices.Sort(ids)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, fmt.Sprintf("* %s %s %v", kind, msg, ids))
	return nil
}

func (f *fakeNotes) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.msgs)
}

type orphanEnv struct {
	m       *Manager
	reg     *registry.Registry
	run     *probeRunner
	tokens  *fakeTokens
	live    *fakeLive
	notes   *fakeNotes
	dir     string
	cmu     sync.Mutex
	cleared []string
}

// fastOrphans shortens the tracker's bounds for a test.
func fastOrphans(t *testing.T) {
	t.Helper()
	saved := []time.Duration{orphanProbeTimeout, orphanBackstop, orphanUnknownLimit, orphanKillWait, orphanRefusalDebounce, orphanRetryBase}
	orphanProbeTimeout, orphanBackstop, orphanUnknownLimit = 2*time.Second, time.Hour, time.Hour
	orphanKillWait, orphanRefusalDebounce, orphanRetryBase = 10*time.Millisecond, time.Hour, 5*time.Millisecond
	t.Cleanup(func() {
		orphanProbeTimeout, orphanBackstop, orphanUnknownLimit = saved[0], saved[1], saved[2]
		orphanKillWait, orphanRefusalDebounce, orphanRetryBase = saved[3], saved[4], saved[5]
	})
}

func newOrphanEnv(t *testing.T) *orphanEnv {
	t.Helper()
	fastOrphans(t)
	dir := t.TempDir()
	reg, err := registry.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	e := &orphanEnv{reg: reg, run: newProbeRunner(), tokens: newFakeTokens(), live: &fakeLive{m: map[string]int64{}}, notes: &fakeNotes{}, dir: dir}
	e.m = NewManager(reg, e.run, filepath.Join(dir, "workspaces"), "host-1")
	t.Cleanup(e.quiesce)
	e.m.SetOrphanDeps(OrphanDeps{Agents: e.live, Tokens: e.tokens, Notify: e.notes, OnClear: func(sb *pb.Sandbox) {
		e.cmu.Lock()
		e.cleared = append(e.cleared, sb.GetId())
		e.cmu.Unlock()
	}})
	return e
}

// quiesce drops every sandbox's check (cancelling its retries) and waits for
// probes in flight, so none outlives the test and reads the bounds that
// fastOrphans restores.
func (e *orphanEnv) quiesce() {
	o := e.m.orphans
	for range 300 {
		o.mu.Lock()
		ids := make([]string, 0, len(o.st))
		for id := range o.st {
			ids = append(ids, id)
		}
		o.mu.Unlock()
		busy := false
		for _, id := range ids {
			o.drop(id)
			busy = busy || e.probing(id)
		}
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// put records a sandbox directly (its ref is its id).
func (e *orphanEnv) put(t *testing.T, id string, state pb.SandboxState, status pb.AgentStatus, run *pb.WorkerRun) {
	t.Helper()
	sb := &pb.Sandbox{Id: id, DisplayName: id, ContainerRef: id, State: state, Agent: &pb.AgentSession{Status: status}}
	if run != nil {
		sb.Controller = &pb.SandboxController{OrchestratorId: "o", Run: run}
	}
	if err := e.reg.Put(sb); err != nil {
		t.Fatal(err)
	}
	e.run.mu.Lock()
	e.run.running[id] = state == pb.SandboxState_SANDBOX_STATE_RUNNING
	e.run.mu.Unlock()
}

func (e *orphanEnv) get(t *testing.T, id string) *pb.Sandbox {
	t.Helper()
	sb, err := e.m.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return sb
}

func (e *orphanEnv) state(id string) pb.AgentCheck_State {
	sb, _ := e.m.Get(id)
	return sb.GetAgent().GetAgentCheck().GetState()
}

func (e *orphanEnv) waitState(t *testing.T, id string, want pb.AgentCheck_State) {
	t.Helper()
	waitUntil(t, func() bool { return e.state(id) == want && !e.probing(id) })
}

func (e *orphanEnv) probing(id string) bool {
	e.m.orphans.mu.Lock()
	defer e.m.orphans.mu.Unlock()
	st := e.m.orphans.st[id]
	return st != nil && st.probing
}

func (e *orphanEnv) wasCleared(id string) bool {
	e.cmu.Lock()
	defer e.cmu.Unlock()
	return slices.Contains(e.cleared, id)
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func aliveOut(gen int64) string {
	return fmt.Sprintf("agent\t/c\nref\t0\t\nfile\t%d\t42\t999\nproc\t42\t999\t0\t/c\t\tclaude\x1f--dangerously-skip-permissions\n", gen)
}

const goneOut = "agent\t/c\nref\t0\t\nfile\t3\t42\t999\n"

// --- daemon start ---

func TestOrphansAtStart(t *testing.T) {
	e := newOrphanEnv(t)
	running, stopped := pb.SandboxState_SANDBOX_STATE_RUNNING, pb.SandboxState_SANDBOX_STATE_STOPPED
	idle := pb.AgentStatus_AGENT_STATUS_IDLE
	e.put(t, "stopped", stopped, idle, nil)
	e.tokens.issue("stopped", 2)
	e.put(t, "clear", running, idle, nil)
	e.tokens.counter["clear"] = 3 // an agent that is known gone: no unretired token
	e.put(t, "orphan", running, pb.AgentStatus_AGENT_STATUS_WORKING, &pb.WorkerRun{Id: "r1", StepRole: pb.StepRole_STEP_ROLE_ACTION})
	e.tokens.issue("orphan", 4)
	e.run.setOut("orphan", aliveOut(4))
	e.put(t, "gone", running, idle, nil)
	e.tokens.issue("gone", 5)
	e.run.setOut("gone", goneOut)
	e.put(t, "cleanup", running, idle, &pb.WorkerRun{Id: "r2", StepRole: pb.StepRole_STEP_ROLE_CLEANUP})
	e.tokens.issue("cleanup", 6)
	e.run.setOut("cleanup", aliveOut(6))
	e.put(t, "upgrade", running, idle, nil) // no token entry, a set status: may have an agent
	e.run.setOut("upgrade", "agent\t/c\nnofile\n")
	e.put(t, "upgrade-exited", running, pb.AgentStatus_AGENT_STATUS_EXITED, nil)

	// Probes are held until every sandbox has been classified.
	release := make(chan struct{})
	e.run.setHook(func(kind, _ string) {
		if kind == "probe" {
			<-release
		}
	})
	e.m.PrepareOrphanCheck()(context.Background())
	for id, want := range map[string]pb.AgentCheck_State{
		"orphan": pb.AgentCheck_STATE_UNKNOWN, "gone": pb.AgentCheck_STATE_UNKNOWN, "upgrade": pb.AgentCheck_STATE_UNKNOWN,
		"clear": pb.AgentCheck_STATE_CLEAR, "upgrade-exited": pb.AgentCheck_STATE_CLEAR, "stopped": pb.AgentCheck_STATE_CLEAR,
	} {
		if got := e.state(id); got != want {
			t.Errorf("%s: check %v, want %v", id, got, want)
		}
	}
	// The gate refuses every unknown sandbox meanwhile; a clear one spawns.
	if _, err := e.m.Admit("orphan"); !errors.Is(err, agent.ErrChecking) {
		t.Errorf("Admit(unknown) = %v", err)
	}
	if rel, err := e.m.Admit("clear"); err != nil {
		t.Errorf("Admit(clear) = %v", err)
	} else {
		rel()
	}
	// A stopped sandbox is never probed: its tokens are retired and it is EXITED.
	if e.get(t, "stopped").GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_EXITED || len(e.tokens.Unretired("stopped")) != 0 {
		t.Error("a stopped sandbox gets EXITED and its tokens retired")
	}
	close(release)

	e.waitState(t, "orphan", pb.AgentCheck_STATE_DETACHED)
	e.waitState(t, "gone", pb.AgentCheck_STATE_CLEAR)
	e.waitState(t, "cleanup", pb.AgentCheck_STATE_DETACHED)
	e.waitState(t, "upgrade", pb.AgentCheck_STATE_CLEAR)
	// The refused Admit above is answered by the probe in flight: no second one.
	probed := map[string]bool{}
	for _, c := range e.run.callLog() {
		probed[strings.TrimPrefix(c, "probe ")] = true
	}
	if len(probed) != 4 || !probed["orphan"] || !probed["gone"] || !probed["cleanup"] || !probed["upgrade"] {
		t.Errorf("probed %v, want orphan, gone, cleanup, upgrade", e.run.callLog())
	}
	for _, c := range e.run.callLog() {
		if strings.HasSuffix(c, " stopped") || strings.HasSuffix(c, " clear") || strings.HasSuffix(c, "upgrade-exited") {
			t.Errorf("probed %s", c)
		}
	}

	o := e.get(t, "orphan")
	chk := o.GetAgent().GetAgentCheck()
	if chk.GetLastStatus() != pb.AgentStatus_AGENT_STATUS_WORKING || chk.GetProcesses() != 1 {
		t.Errorf("detached check = %v", chk)
	}
	if o.GetController().GetRun().GetHold() != pb.WorkerHold_WORKER_HOLD_NONE || o.GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_WORKING {
		t.Error("an ACTION run is left in flight")
	}
	if _, err := e.m.Admit("orphan"); !errors.Is(err, agent.ErrDetached) {
		t.Errorf("Admit(orphan) = %v", err)
	}
	if len(e.tokens.bound) < 2 || e.tokens.bound[0].Gen == 0 {
		t.Errorf("binds from agent.pid = %+v", e.tokens.bound)
	}
	c := e.get(t, "cleanup").GetController().GetRun()
	if c.GetHold() != pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER || c.GetHoldGen() != 6 {
		t.Errorf("a cleanup run is held for the developer at the orphan's generation: %v", c)
	}
	g := e.get(t, "gone")
	if g.GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_EXITED || len(e.tokens.Unretired("gone")) != 0 || !e.wasCleared("gone") {
		t.Error("a gone agent is EXITED, its token retired, and the worker re-kicked")
	}
	// The two orphans the start-up check found are notified once, together
	// (SWI-25 A2), never per re-probe.
	waitUntil(t, func() bool { return e.notes.n() == 1 })
	if e.notes.n() != 1 || !strings.Contains(e.notes.msgs[0], "* NOTIFICATION_KIND_AGENTS_DETACHED_AT_START 2 agents detached by a daemon restart — enter to review [cleanup orphan]") {
		t.Errorf("notifications %v", e.notes.msgs)
	}
	before := e.run.count("probe")
	e.m.RecheckOrphan("orphan")
	waitUntil(t, func() bool { return e.run.count("probe") == before+1 && !e.probing("orphan") })
	if e.notes.n() != 1 {
		t.Error("a re-probe re-notified")
	}
}

// A listing that can't answer retires nothing and writes no EXITED; the
// sandbox stays unknown, its probes retry with backoff, and after 3 failures
// it is CHECK_FAILED (t offers Restart sandbox / Wait). Once the runtime is
// readable again a gone probe clears it.
// Before the hook server serves, every sandbox that may have a surviving agent
// is unknown at once, with no runtime call: the gate refuses a spawn there (an
// orphan's escape-hatch result) until the start-up check settles it.
func TestMarkOrphanCandidates(t *testing.T) {
	e := newOrphanEnv(t)
	running, idle := pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE
	e.put(t, "maybe", running, idle, nil)
	e.tokens.issue("maybe", 2)
	e.put(t, "clear", running, idle, nil)
	e.tokens.counter["clear"] = 3
	e.m.MarkOrphanCandidates()
	// The gate's decision, read without Admit's re-probe.
	if err := e.m.orphans.refusal("maybe"); !errors.Is(err, agent.ErrChecking) {
		t.Errorf("gate beside a possible orphan = %v, want ErrChecking", err)
	}
	release, err := e.m.Admit("clear")
	if err != nil {
		t.Fatalf("admit clear = %v", err)
	}
	release()
	if n := len(e.run.callLog()); n != 0 {
		t.Errorf("marking ran the runtime: %v", e.run.callLog())
	}
}

func TestOrphansAtStartListingError(t *testing.T) {
	e := newOrphanEnv(t)
	e.put(t, "a", pb.SandboxState_SANDBOX_STATE_STOPPED, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("a", 1)
	e.put(t, "b", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("b", 1)
	e.run.mu.Lock()
	e.run.listErr = errors.New("runtime down")
	e.run.mu.Unlock()
	e.m.PrepareOrphanCheck()(context.Background())
	if len(e.tokens.Unretired("a")) != 1 || e.get(t, "a").GetAgent().GetStatus() == pb.AgentStatus_AGENT_STATUS_EXITED {
		t.Error("an unreadable listing retired a token or wrote EXITED")
	}
	if e.state("a") != pb.AgentCheck_STATE_UNKNOWN {
		t.Error("a may-have-agent sandbox is unknown while the listing errs")
	}
	e.waitState(t, "b", pb.AgentCheck_STATE_CHECK_FAILED)
	if err := e.get(t, "b").GetAgent().GetAgentCheck().GetError(); !strings.Contains(err, "runtime down") {
		t.Errorf("check error %q", err)
	}
	if e.run.count("probe") != 0 {
		t.Error("no `sbx exec` without a listing that says running")
	}
	if _, err := e.m.Admit("b"); !errors.Is(err, agent.ErrChecking) {
		t.Errorf("Admit = %v", err)
	}
	e.run.setOut("b", goneOut)
	e.run.mu.Lock()
	e.run.listErr = nil
	e.run.mu.Unlock()
	e.waitState(t, "b", pb.AgentCheck_STATE_CLEAR)
}

// A probe that times out leaves the sandbox refused and re-probed.
func TestOrphanProbeTimeout(t *testing.T) {
	e := newOrphanEnv(t)
	orphanProbeTimeout = 50 * time.Millisecond
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("s", 1)
	e.run.slow["s"] = true
	e.m.PrepareOrphanCheck()(context.Background())
	waitUntil(t, func() bool { return e.run.count("probe") >= 2 })
	if _, err := e.m.Admit("s"); !errors.Is(err, agent.ErrChecking) {
		t.Errorf("Admit = %v", err)
	}
	e.run.pmu.Lock()
	e.run.slow["s"] = false
	e.run.out["s"] = goneOut
	e.run.pmu.Unlock()
	e.waitState(t, "s", pb.AgentCheck_STATE_CLEAR)
}

// Start-up probes run at most orphanProbeConcurrency at a time.
func TestOrphanProbesBounded(t *testing.T) {
	e := newOrphanEnv(t)
	var mu sync.Mutex
	in, peak := 0, 0
	release := make(chan struct{})
	e.run.setHook(func(kind, _ string) {
		if kind != "probe" {
			return
		}
		mu.Lock()
		in++
		peak = max(peak, in)
		mu.Unlock()
		<-release
		mu.Lock()
		in--
		mu.Unlock()
	})
	for i := range 20 {
		id := fmt.Sprintf("s%02d", i)
		e.put(t, id, pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
		e.tokens.issue(id, 1)
		e.run.setOut(id, goneOut)
	}
	e.m.PrepareOrphanCheck()(context.Background())
	waitUntil(t, func() bool { mu.Lock(); defer mu.Unlock(); return in == orphanProbeConcurrency })
	time.Sleep(20 * time.Millisecond)
	close(release)
	for i := range 20 {
		e.waitState(t, fmt.Sprintf("s%02d", i), pb.AgentCheck_STATE_CLEAR)
	}
	if peak != orphanProbeConcurrency {
		t.Errorf("peak %d concurrent probes, want %d", peak, orphanProbeConcurrency)
	}
}

// --- the runtime lock (ordering) ---

// launched is a sandbox launched through the manager (ref = its name).
func (e *orphanEnv) launched(t *testing.T, name string) *pb.Sandbox {
	t.Helper()
	sb, _ := launchOne(t, e.m, e.dir, name)
	return sb
}

// orphanOn gives a running sandbox an orphan record (its client exited and
// the probe found the agent alive).
func (e *orphanEnv) orphanOn(t *testing.T, id, ref string) {
	t.Helper()
	e.tokens.issue(id, 7)
	e.run.setOut(ref, aliveOut(7))
	e.m.AgentClientExited(id, 7)
	e.waitState(t, id, pb.AgentCheck_STATE_DETACHED)
}

// For every lifecycle operation: a probe in flight finishes before its
// runtime call, and while it holds the lock the gate refuses (busy), a
// probe runs no `sbx exec` and a Replace is refused busy.
func TestRuntimeLockOrdersOperations(t *testing.T) {
	ops := map[string]struct {
		call  string // the runtime call that holds the lock
		start pb.SandboxState
		run   func(m *Manager, id string) error
	}{
		"stop":    {"stop", pb.SandboxState_SANDBOX_STATE_RUNNING, func(m *Manager, id string) error { _, err := m.Stop(context.Background(), id); return err }},
		"refresh": {"stop", pb.SandboxState_SANDBOX_STATE_RUNNING, func(m *Manager, id string) error { _, err := m.Refresh(context.Background(), id, nil, nil); return err }},
		"destroy": {"destroy", pb.SandboxState_SANDBOX_STATE_RUNNING, func(m *Manager, id string) error { _, err := m.Destroy(context.Background(), id); return err }},
		"addkit": {"kit", pb.SandboxState_SANDBOX_STATE_RUNNING, func(m *Manager, id string) error {
			_, err := m.AddKit(context.Background(), id, "/kits/k", nil, nil, nil)
			return err
		}},
		"restart": {"start", pb.SandboxState_SANDBOX_STATE_STOPPED, func(m *Manager, id string) error { _, err := m.Restart(context.Background(), id, nil); return err }},
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			e := newOrphanEnv(t)
			sb := e.launched(t, "p")
			id := sb.GetId()
			if op.start == pb.SandboxState_SANDBOX_STATE_STOPPED {
				if _, err := e.m.Stop(context.Background(), id); err != nil {
					t.Fatal(err)
				}
			} else {
				e.tokens.issue(id, 1)
				e.run.setOut("p", goneOut)
				e.m.orphans.setUnknown(id)
			}
			probeIn, probeGo := make(chan struct{}), make(chan struct{})
			opIn, opGo := make(chan struct{}), make(chan struct{})
			var probeOnce, opOnce sync.Once
			e.run.setHook(func(kind, _ string) {
				switch kind {
				case "probe":
					probeOnce.Do(func() { close(probeIn); <-probeGo })
				case op.call:
					opOnce.Do(func() { close(opIn); <-opGo })
				}
			})
			if op.start != pb.SandboxState_SANDBOX_STATE_STOPPED {
				go e.m.orphans.probe(id)
				<-probeIn
			}
			done := make(chan error, 1)
			go func() { done <- op.run(e.m, id) }()
			if op.start != pb.SandboxState_SANDBOX_STATE_STOPPED {
				select {
				case <-opIn:
					t.Fatal("the operation's runtime call overtook an in-flight probe")
				case <-time.After(30 * time.Millisecond):
				}
				close(probeGo)
			}
			<-opIn
			if _, err := e.m.Admit(id); !errors.Is(err, agent.ErrBusy) && !errors.Is(err, agent.ErrOrphan) {
				t.Errorf("Admit during %s = %v", name, err)
			}
			if rel, ok := e.m.TryLockRuntime(id, "testing"); ok {
				rel()
				t.Errorf("%s does not hold the runtime lock", name)
			}
			// Every other `sbx exec` is refused, not run, while the operation
			// holds the lock (SWI-26 B5): the read lock of a service and an
			// MCP load or unload.
			if rel, err := e.m.TryRLockRuntime(id); err == nil {
				rel()
				t.Errorf("a read lock was granted during %s", name)
			}
			e.run.mu.Lock()
			loads := len(e.run.mcpLoads)
			e.run.mu.Unlock()
			if _, err := e.m.AttachMcp(context.Background(), id, "srv", nil); !errors.Is(err, ErrBusy) && !errors.Is(err, ErrIneligibleState) {
				t.Errorf("AttachMcp during %s = %v", name, err)
			}
			e.run.mu.Lock()
			if len(e.run.mcpLoads) != loads {
				t.Errorf("`sbx mcp load` ran during %s", name)
			}
			e.run.mu.Unlock()
			e.m.orphans.setUnknown(id)
			before := e.run.count("probe")
			e.m.orphans.probe(id)
			if e.run.count("probe") != before {
				t.Error("a probe during the operation ran `sbx exec`")
			}
			if err := e.m.ReapOrphan(context.Background(), id, ReapReplace); !errors.Is(err, agent.ErrBusy) && err != nil && !strings.Contains(err.Error(), "sandbox is") {
				t.Errorf("Replace during %s = %v", name, err)
			}
			close(opGo)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if op.start == pb.SandboxState_SANDBOX_STATE_STOPPED {
				close(probeGo) // the restart's own probe
			}
			// The outcome rule's probe (or its retry) settles before the
			// subtest ends, so it never reads the bounds fastOrphans restores.
			e.run.setOut("p", goneOut)
			waitUntil(t, func() bool { return !e.m.orphans.pending(id) && !e.probing(id) })
			// No `sbx exec` follows a stop.
			log := e.run.callLog()
			if i := slices.Index(log, "stop p"); i >= 0 && name == "stop" {
				for _, c := range log[i+1:] {
					if strings.HasPrefix(c, "probe") || strings.HasPrefix(c, "reap") {
						t.Errorf("%q after the stop: %v", c, log)
					}
				}
			}
		})
	}
}

// The gate passes, then a Stop starts while the factory is still starting
// the agent: the Stop waits for the session to be registered.
func TestStopWaitsForAnAdmittedSpawn(t *testing.T) {
	e := newOrphanEnv(t)
	sb := e.launched(t, "p")
	release, err := e.m.Admit(sb.GetId())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _, _ = e.m.Stop(context.Background(), sb.GetId()); close(done) }()
	time.Sleep(30 * time.Millisecond)
	if e.run.count("stop") != 0 {
		t.Fatal("Stop ran while a spawn held the runtime lock")
	}
	release()
	<-done
	if e.run.count("stop") != 1 {
		t.Error("Stop never ran")
	}
}

// A failed stop after a drain that closed a live agent leaves the sandbox
// RUNNING and unknown, and its probe makes an orphan record.
func TestFailedStopProbesTheDrainedAgent(t *testing.T) {
	e := newOrphanEnv(t)
	sb := e.launched(t, "p")
	drained := 0
	e.m.SetStopDrain(func(*pb.Sandbox, time.Duration) bool { drained++; return true })
	e.run.stopErr = errors.New("stop failed")
	e.tokens.issue(sb.GetId(), 3)
	e.run.setOut("p", aliveOut(3))
	if _, err := e.m.Stop(context.Background(), sb.GetId()); err == nil {
		t.Fatal("stop should fail")
	}
	e.waitState(t, sb.GetId(), pb.AgentCheck_STATE_DETACHED)
	if drained != 1 || e.get(t, sb.GetId()).GetState() != pb.SandboxState_SANDBOX_STATE_RUNNING {
		t.Error("the sandbox stays RUNNING after a failed stop")
	}
	if e.notes.n() != 1 {
		t.Error("the orphan is surfaced")
	}
	// A successful stop then drops the record and retires the token.
	e.run.stopErr = nil
	if _, err := e.m.Stop(context.Background(), sb.GetId()); err != nil {
		t.Fatal(err)
	}
	if e.state(sb.GetId()) != pb.AgentCheck_STATE_CLEAR || e.get(t, sb.GetId()).GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_EXITED {
		t.Error("a confirmed stop drops the orphan with EXITED")
	}
	if _, err := e.m.Admit(sb.GetId()); err != nil {
		t.Errorf("Admit after the stop = %v", err)
	}
}

// A kit attach keeps the record through CREATING and probes once at RUNNING;
// a failed recreate (ERROR) keeps it.
func TestAddKitWithAnOrphan(t *testing.T) {
	e := newOrphanEnv(t)
	sb := e.launched(t, "p")
	id := sb.GetId()
	e.orphanOn(t, id, "p")
	e.run.kitErr = errors.New("recreate failed")
	if _, err := e.m.AddKit(context.Background(), id, "/kits/k", nil, nil, nil); err == nil {
		t.Fatal("kit attach should fail")
	}
	if e.state(id) != pb.AgentCheck_STATE_DETACHED {
		t.Error("ERROR dropped the orphan record")
	}
	// The recreate succeeds this time and ends the agent.
	e.run.setOut("p", goneOut)
	before := e.run.count("probe")
	e.run.kitErr = nil
	if _, err := e.m.AddKit(context.Background(), id, "/kits/k", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	e.waitState(t, id, pb.AgentCheck_STATE_CLEAR)
	if e.run.count("probe") != before+1 {
		t.Errorf("probes %d after the kit attach, want one", e.run.count("probe")-before)
	}
	if e.get(t, id).GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_EXITED {
		t.Error("the gone probe writes EXITED")
	}
}

// An external stop, seen by reconcile, drops the record through the
// published STOPPED.
func TestExternalStopDropsTheOrphan(t *testing.T) {
	e := newOrphanEnv(t)
	sb := e.launched(t, "p")
	e.orphanOn(t, sb.GetId(), "p")
	e.run.mu.Lock()
	e.run.running["p"] = false
	e.run.mu.Unlock()
	time.Sleep(5 * time.Millisecond) // reconcile settles only records older than the manager
	if _, err := e.m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.state(sb.GetId()) != pb.AgentCheck_STATE_CLEAR {
		t.Error("an external stop keeps the orphan record")
	}
}

// Rename takes no runtime lock, and keeps the record and the token.
func TestRenameIgnoresTheRuntimeLock(t *testing.T) {
	e := newOrphanEnv(t)
	sb := e.launched(t, "p")
	if _, err := e.m.Stop(context.Background(), sb.GetId()); err != nil {
		t.Fatal(err)
	}
	unlock, ok := e.m.TryLockRuntime(sb.GetId(), "testing")
	if !ok {
		t.Fatal("lock")
	}
	defer unlock()
	if _, err := e.m.Rename(context.Background(), sb.GetId(), "q"); err != nil {
		t.Fatal(err)
	}
}

func TestListedRunningStrict(t *testing.T) {
	e := newOrphanEnv(t)
	sb := &pb.Sandbox{Id: "x", ContainerRef: "x"}
	if e.m.listedRunningStrict(context.Background(), sb) {
		t.Error("not listed reads stopped")
	}
	e.run.mu.Lock()
	e.run.listErr = errors.New("down")
	e.run.mu.Unlock()
	if !e.m.listedRunningStrict(context.Background(), sb) {
		t.Error("a listing error counts as still running")
	}
}

// --- the exec-client exit ---

// An exec client's exit always probes: a live agent becomes an orphan record
// (no EXITED); a dead one is EXITED once.
func TestClientExitProbes(t *testing.T) {
	e := newOrphanEnv(t)
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("s", 2)
	hold := make(chan struct{})
	e.run.setHook(func(string, string) { <-hold })
	e.run.setOut("s", aliveOut(2))
	e.m.AgentClientExited("s", 2)
	if _, err := e.m.Admit("s"); !errors.Is(err, agent.ErrChecking) {
		t.Errorf("Admit right after the exit = %v", err)
	}
	close(hold)
	e.waitState(t, "s", pb.AgentCheck_STATE_DETACHED)
	if e.get(t, "s").GetAgent().GetStatus() == pb.AgentStatus_AGENT_STATUS_EXITED {
		t.Error("a live agent was taken for an exit")
	}
	// It exits: the next refusal's probe finds it gone.
	e.run.setOut("s", goneOut)
	orphanRefusalDebounce = 0
	if _, err := e.m.Admit("s"); !errors.Is(err, agent.ErrDetached) {
		t.Errorf("Admit = %v", err)
	}
	e.waitState(t, "s", pb.AgentCheck_STATE_CLEAR)
	if e.get(t, "s").GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_EXITED {
		t.Error("a gone agent is EXITED")
	}
	// A gone probe on an EXITED record changes nothing. (Waited for by its
	// exec: the check reads CLEAR before the unknown mark is published.)
	n := e.run.count("probe")
	e.m.AgentClientExited("s", 2)
	waitUntil(t, func() bool { return e.run.count("probe") > n })
	e.waitState(t, "s", pb.AgentCheck_STATE_CLEAR)
	if sb := e.get(t, "s"); sb.GetAgent().GetAgentCheck() != nil || sb.GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_EXITED {
		t.Errorf("a second gone probe wrote %v", sb.GetAgent())
	}
	// A live session of the probed generation is the daemon's own agent.
	e.live.mu.Lock()
	e.live.m["s"] = 2
	e.live.mu.Unlock()
	e.run.setOut("s", aliveOut(2))
	n = e.run.count("probe")
	e.m.AgentClientExited("s", 2)
	waitUntil(t, func() bool { return e.run.count("probe") > n })
	e.waitState(t, "s", pb.AgentCheck_STATE_CLEAR)
}

// The backstop re-probes an orphan that holds a run.
func TestOrphanBackstop(t *testing.T) {
	e := newOrphanEnv(t)
	orphanBackstop = 10 * time.Millisecond
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, &pb.WorkerRun{Id: "r"})
	e.put(t, "free", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.run.setOut("s", aliveOut(1))
	e.run.setOut("free", aliveOut(1))
	e.m.AgentClientExited("s", 1)
	e.m.AgentClientExited("free", 1)
	e.waitState(t, "s", pb.AgentCheck_STATE_DETACHED)
	e.waitState(t, "free", pb.AgentCheck_STATE_DETACHED)
	ctx, cancel := context.WithCancel(context.Background())
	go e.m.RunOrphanBackstop(ctx)
	e.run.setOut("s", goneOut)
	e.waitState(t, "s", pb.AgentCheck_STATE_CLEAR)
	cancel()
	if e.state("free") != pb.AgentCheck_STATE_DETACHED {
		t.Error("the backstop probes only sandboxes that hold a run")
	}
	e.m.RecheckOrphan("nothing") // no state: nothing to probe
}

// A container the listing says is stopped under a RUNNING record is not
// "gone": the probe fails (the sandbox stays unknown, the gate refuses), so
// nothing warm-starts into it and no token is retired (SWI-17 review).
func TestListedStoppedIsNotGone(t *testing.T) {
	e := newOrphanEnv(t)
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("s", 2)
	e.run.mu.Lock()
	e.run.running["s"] = false
	e.run.mu.Unlock()
	e.m.AgentClientExited("s", 2)
	e.waitState(t, "s", pb.AgentCheck_STATE_CHECK_FAILED)
	sb := e.get(t, "s")
	if e.wasCleared("s") || sb.GetAgent().GetStatus() == pb.AgentStatus_AGENT_STATUS_EXITED || len(e.tokens.Unretired("s")) != 1 {
		t.Errorf("a stopped container read as gone: %v, cleared %v", sb.GetAgent(), e.wasCleared("s"))
	}
	if err := sb.GetAgent().GetAgentCheck().GetError(); !strings.Contains(err, "stopped") {
		t.Errorf("check error %q", err)
	}
	if _, err := e.m.Admit("s"); !errors.Is(err, agent.ErrChecking) {
		t.Errorf("Admit = %v", err)
	}
	if e.run.count("probe") != 0 {
		t.Error("`sbx exec` into a stopped container")
	}
}

// A probe dropped because another holder (a service start or stop, a spawn)
// had the runtime lock is retried, so the sandbox does not stay unknown
// (SWI-17 review).
func TestBusyProbeRetried(t *testing.T) {
	e := newOrphanEnv(t)
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("s", 2)
	e.run.setOut("s", aliveOut(2))
	unlock, ok := e.m.TryLockRuntime("s", "testing")
	if !ok {
		t.Fatal("lock")
	}
	e.m.AgentClientExited("s", 2)
	time.Sleep(30 * time.Millisecond)
	if err := e.m.orphans.refusal("s"); !errors.Is(err, agent.ErrChecking) || e.run.count("probe") != 0 {
		t.Fatalf("probed under a held lock: %v", err)
	}
	unlock()
	e.waitState(t, "s", pb.AgentCheck_STATE_DETACHED)
}

// agent.pid's generation is sandbox-writable: one the daemon never issued
// (or retired) is not the run's hold generation (SWI-17 review).
func TestForgedFileGenIsNotTheHoldGen(t *testing.T) {
	e := newOrphanEnv(t)
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, &pb.WorkerRun{Id: "r", StepRole: pb.StepRole_STEP_ROLE_CLEANUP})
	e.tokens.issue("s", 2)
	e.run.setOut("s", aliveOut(1<<40))
	e.m.AgentClientExited("s", 2)
	e.waitState(t, "s", pb.AgentCheck_STATE_DETACHED)
	if g := e.get(t, "s").GetController().GetRun().GetHoldGen(); g != 2 {
		t.Errorf("hold_gen = %d, want 2", g)
	}
}

// --- the developer's stop ---

func TestReapOrphan(t *testing.T) {
	e := newOrphanEnv(t)
	ctx := context.Background()
	e.put(t, "plain", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	if err := e.m.ReapOrphan(ctx, "plain", ReapReplace); !errors.Is(err, ErrNothingToStop) || e.run.count("reap") != 0 {
		t.Fatalf("no orphan: %v, %d reaps", err, e.run.count("reap"))
	}

	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_WORKING, &pb.WorkerRun{Id: "r", StepRole: pb.StepRole_STEP_ROLE_ACTION})
	e.tokens.issue("s", 4)
	e.run.setOut("s", aliveOut(4))
	e.m.AgentClientExited("s", 4)
	e.waitState(t, "s", pb.AgentCheck_STATE_DETACHED)

	unlock, _ := e.m.TryLockRuntime("s", "testing")
	if err := e.m.ReapOrphan(ctx, "s", ReapReplace); !errors.Is(err, agent.ErrBusy) {
		t.Errorf("busy: %v", err)
	}
	unlock()
	e.run.reapFail = true
	if err := e.m.ReapOrphan(ctx, "s", ReapReplace); err == nil || e.state("s") != pb.AgentCheck_STATE_DETACHED {
		t.Errorf("a failed exec stops nothing: %v", err)
	}
	e.run.reapFail = false
	if err := e.m.ReapOrphan(ctx, "s", ReapReplace); err != nil {
		t.Fatal(err)
	}
	sb := e.get(t, "s")
	if e.state("s") != pb.AgentCheck_STATE_CLEAR || sb.GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_EXITED ||
		sb.GetController().GetRun().GetStepNote() != replacedNote || len(e.tokens.Unretired("s")) != 0 {
		t.Errorf("after Replace: %v", sb)
	}

	// A restart writes no EXITED; a setup run keeps its note.
	e.put(t, "r", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, &pb.WorkerRun{Id: "r2", StepRole: pb.StepRole_STEP_ROLE_SETUP, StepNote: "n"})
	e.run.setOut("r", aliveOut(1))
	e.m.AgentClientExited("r", 1)
	e.waitState(t, "r", pb.AgentCheck_STATE_DETACHED)
	if err := e.m.ReapOrphan(ctx, "r", ReapRestart); err != nil {
		t.Fatal(err)
	}
	if sb := e.get(t, "r"); sb.GetAgent().GetStatus() != pb.AgentStatus_AGENT_STATUS_IDLE || sb.GetController().GetRun().GetStepNote() != "n" {
		t.Errorf("after a restart reap: %v", sb)
	}

	// Not running: refused. Listed stopped under a RUNNING record: refused
	// too, so the attach never spawns into the stopped sandbox.
	e.m.orphans.setUnknown("plain")
	e.run.mu.Lock()
	e.run.running["plain"] = false
	e.run.mu.Unlock()
	if err := e.m.ReapOrphan(ctx, "plain", ReapReplace); err == nil || !strings.Contains(err.Error(), "stopped") || e.run.count("reap") != 3 {
		t.Errorf("listed stopped: %v, %d reaps", err, e.run.count("reap"))
	}
	e.put(t, "down", pb.SandboxState_SANDBOX_STATE_STOPPED, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.m.orphans.setUnknown("down")
	if err := e.m.ReapOrphan(ctx, "down", ReapReplace); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("stopped: %v", err)
	}
	if err := e.m.ReapOrphan(ctx, "missing", ReapReplace); !errors.Is(err, ErrNothingToStop) {
		t.Errorf("no state: %v", err)
	}
	e.m.orphans.setUnknown("missing")
	if err := e.m.ReapOrphan(ctx, "missing", ReapReplace); err == nil {
		t.Error("an unknown sandbox id")
	}
}

// A sandbox whose probe keeps failing (no claude binary in it, or an agent the
// binary check can't identify) stays unknown and refuses spawns (fail closed),
// but the developer's Replace clears it: the reap runs to its end without an
// agent binary (SWI-17 re-review).
func TestReplaceClearsAFailingProbe(t *testing.T) {
	e := newOrphanEnv(t)
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("s", 2)
	e.m.AgentClientExited("s", 2) // no probe answer: every probe fails
	waitUntil(t, func() bool { return e.run.count("probe") >= 1 })
	if _, err := e.m.Admit("s"); !errors.Is(err, agent.ErrChecking) {
		t.Fatalf("Admit beside a failing probe = %v", err)
	}
	e.run.pmu.Lock()
	e.run.reapOut = "agent\t\nref\t0\t\nnofile\nreaped\t0\n"
	e.run.pmu.Unlock()
	// A failing probe's retry may hold the orphan gate, which refuses it busy.
	var rerr error
	waitUntil(t, func() bool {
		rerr = e.m.ReapOrphan(context.Background(), "s", ReapReplace)
		return !errors.Is(rerr, agent.ErrBusy)
	})
	if rerr != nil {
		t.Fatalf("Replace = %v", rerr)
	}
	if e.state("s") != pb.AgentCheck_STATE_CLEAR {
		t.Errorf("after Replace: %v", e.state("s"))
	}
	release, err := e.m.Admit("s")
	if err != nil {
		t.Fatalf("Admit after Replace = %v", err)
	}
	release()
}

// A probe's result is recorded only if nothing dropped the sandbox since it
// took the runtime lock: a reap (or stop) slipping in between its unlock and
// its record is never overwritten by a stale "alive".
func TestStaleProbeAfterReap(t *testing.T) {
	e := newOrphanEnv(t)
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("s", 4)
	e.run.setOut("s", aliveOut(4))
	e.m.orphans.setUnknown("s")
	out, epoch, res, err := e.m.orphans.probeOnce("s")
	if out != probeAlive || err != nil {
		t.Fatalf("probe = %v, %v", out, err)
	}
	if err := e.m.ReapOrphan(context.Background(), "s", ReapReplace); err != nil {
		t.Fatal(err)
	}
	e.m.orphans.apply("s", epoch, out, res, nil)
	if e.state("s") != pb.AgentCheck_STATE_CLEAR || e.m.orphans.pending("s") || e.notes.n() != 0 {
		t.Errorf("a stale probe landed after the reap: %v, %d notes", e.state("s"), e.notes.n())
	}
	// A stale failure is dropped too.
	e.m.orphans.setUnknown("s")
	e.m.orphans.drop("s")
	e.m.orphans.setUnknown("s")
	e.m.orphans.apply("s", epoch, probeFailed, agent.ProbeResult{}, errors.New("x"))
	if e.m.orphans.check("s").GetState() != pb.AgentCheck_STATE_UNKNOWN {
		t.Errorf("stale failure recorded: %v", e.m.orphans.check("s"))
	}
}

// Under the lock, a reap refuses a sandbox with a live session: the script
// would stop the daemon's own agent.
func TestReapOrphanRechecksUnderTheLock(t *testing.T) {
	e := newOrphanEnv(t)
	ctx := context.Background()
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.m.orphans.setUnknown("s")
	e.live.mu.Lock()
	e.live.m["s"] = 5
	e.live.mu.Unlock()
	if err := e.m.ReapOrphan(ctx, "s", ReapReplace); !errors.Is(err, ErrLiveSession) || e.run.count("reap") != 0 {
		t.Errorf("reap beside a live session = %v, %d reaps", err, e.run.count("reap"))
	}
}

// Only the developer's two paths may stop an orphan (T047 guard): AttachAgent
// with replace_orphan, and DeliverWorkerStep's restart.
func TestReapOrphanCallSites(t *testing.T) {
	allowed := map[string]bool{
		filepath.Join("grpc", "subscribe.go"):   true,
		filepath.Join("worker", "step.go"):      true,
		filepath.Join("grpc", "orphan_rpcs.go"): true, // the developer's bulk Replace (SWI-25 A1)
	}
	root := ".."
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if strings.Contains(string(b), ".ReapOrphan(") && !allowed[rel] {
			t.Errorf("%s calls ReapOrphan; only the developer's Replace (single or bulk) and restart may", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join("..", "..", "cmd", "sxbd", "main.go"))
	if strings.Contains(string(b), ".ReapOrphan(") {
		t.Error("the daemon itself never stops an orphan")
	}
}

func TestMarkAgentUnknown(t *testing.T) {
	e := newOrphanEnv(t)
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.m.MarkAgentUnknown("s")
	if _, err := e.m.Admit("s"); !errors.Is(err, agent.ErrChecking) {
		t.Errorf("Admit = %v", err)
	}
	waitUntil(t, func() bool { return e.state("s") == pb.AgentCheck_STATE_UNKNOWN })
}

func TestStateWord(t *testing.T) {
	if w := stateWord(pb.SandboxState_SANDBOX_STATE_STOPPED); w != "stopped" {
		t.Errorf("stateWord = %q", w)
	}
}

// With more candidates than the semaphore allows, the start-up probes run idle
// workers first, then workers with a run, then plain sandboxes (SWI-25 A4);
// the store lists them in the opposite order here.
func TestOrphansAtStartProbeOrder(t *testing.T) {
	saved := orphanProbeConcurrency
	orphanProbeConcurrency = 1
	t.Cleanup(func() { orphanProbeConcurrency = saved })
	e := newOrphanEnv(t)
	running, idle := pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE
	e.put(t, "a-plain", running, idle, nil)
	e.put(t, "b-run", running, idle, &pb.WorkerRun{Id: "r1"})
	e.put(t, "c-idle", running, idle, nil)
	if _, err := e.reg.Update("c-idle", func(s *pb.Sandbox) error {
		s.Controller = &pb.SandboxController{OrchestratorId: "o"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a-plain", "b-run", "c-idle"} {
		e.tokens.issue(id, 1)
		e.run.setOut(id, goneOut)
	}
	e.m.PrepareOrphanCheck()(context.Background())
	waitUntil(t, func() bool { return e.run.count("probe") == 3 })
	var order []string
	for _, c := range e.run.callLog() {
		if strings.HasPrefix(c, "probe ") {
			order = append(order, strings.TrimPrefix(c, "probe "))
		}
	}
	if want := []string{"c-idle", "b-run", "a-plain"}; !slices.Equal(order, want) {
		t.Errorf("probe order = %v, want %v", order, want)
	}
	for _, id := range []string{"a-plain", "b-run", "c-idle"} {
		e.waitState(t, id, pb.AgentCheck_STATE_CLEAR)
	}
	if probeClass(&pb.Sandbox{}) != 2 || probeClass(&pb.Sandbox{Controller: &pb.SandboxController{Run: &pb.WorkerRun{}}}) != 1 || probeClass(&pb.Sandbox{Controller: &pb.SandboxController{}}) != 0 {
		t.Error("probeClass")
	}
}

// A sandbox that reaches CHECK_FAILED raises one AGENT_CHECK_FAILED
// notification and overlays the failure on its run's step_note; the earlier
// note comes back when the check clears (gone) or finds the agent (detached),
// and a note changed under the overlay stands (SWI-25 A3).
func TestCheckFailedNotifiesAndOverlaysTheNote(t *testing.T) {
	e := newOrphanEnv(t)
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, &pb.WorkerRun{Id: "r1", StepNote: "waiting: x"})
	e.tokens.issue("s", 2)
	e.m.AgentClientExited("s", 2) // no probe answer: every probe fails
	e.waitState(t, "s", pb.AgentCheck_STATE_CHECK_FAILED)
	waitUntil(t, func() bool { return e.notes.n() == 1 })
	if e.notes.n() != 1 || !strings.Contains(e.notes.msgs[0], "NOTIFICATION_KIND_AGENT_CHECK_FAILED can't check for a detached agent: ") ||
		!strings.Contains(e.notes.msgs[0], "— t to Restart sandbox or Wait (run r1)") {
		t.Fatalf("notifications %v", e.notes.msgs)
	}
	run := e.get(t, "s").GetController().GetRun()
	if !strings.HasPrefix(run.GetStepNote(), "can't check for a detached agent: ") || run.GetStepNote() != swb.CheckFailedNote(e.get(t, "s").GetAgent().GetAgentCheck().GetError()) {
		t.Fatalf("overlaid note = %q", run.GetStepNote())
	}
	// More failures: still one notification, the note follows the error.
	before := e.run.count("probe")
	e.m.RecheckOrphan("s")
	waitUntil(t, func() bool { return e.run.count("probe") > before && !e.probing("s") })
	if e.notes.n() != 1 {
		t.Errorf("re-notified: %v", e.notes.msgs)
	}
	// The orchestrator writes a note under the overlay through the worker side
	// (ApplyCheckNote): the failure stays, and that note is the one restored.
	if _, err := e.reg.Update("s", func(s *pb.Sandbox) error {
		s.Controller.Run.StepNote = "waiting: pushed"
		e.m.ApplyCheckNote(s)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if note := e.get(t, "s").GetController().GetRun().GetStepNote(); !strings.HasPrefix(note, "can't check for a detached agent: ") {
		t.Fatalf("note after a push under the overlay = %q", note)
	}
	// A run newly put on the sandbox carries the failure at once.
	if _, err := e.reg.Update("s", func(s *pb.Sandbox) error {
		s.Controller.Run = &pb.WorkerRun{Id: "r1b", StepNote: "setting up"}
		e.m.ApplyCheckNote(s)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if note := e.get(t, "s").GetController().GetRun().GetStepNote(); !strings.HasPrefix(note, "can't check for a detached agent: ") {
		t.Fatalf("note on a new run = %q", note)
	}
	// The check clears: the note that was under the overlay is back.
	e.run.setOut("s", goneOut)
	e.m.RecheckOrphan("s")
	e.waitState(t, "s", pb.AgentCheck_STATE_CLEAR)
	if note := e.get(t, "s").GetController().GetRun().GetStepNote(); note != "setting up" {
		t.Errorf("restored note = %q", note)
	}

	// Found alive instead: the note is restored under the DETACHED check, and
	// AGENT_DETACHED is raised as usual.
	e.put(t, "a", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_WORKING, &pb.WorkerRun{Id: "r2", StepNote: "setting up"})
	e.tokens.issue("a", 3)
	e.m.AgentClientExited("a", 3)
	e.waitState(t, "a", pb.AgentCheck_STATE_CHECK_FAILED)
	waitUntil(t, func() bool { return e.notes.n() == 2 })
	// Someone writes the note under the overlay: that is what comes back.
	if _, err := e.reg.Update("a", func(s *pb.Sandbox) error {
		s.Controller.Run.StepNote = "waiting: agent busy"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.run.setOut("a", aliveOut(3))
	e.m.RecheckOrphan("a")
	e.waitState(t, "a", pb.AgentCheck_STATE_DETACHED)
	if note := e.get(t, "a").GetController().GetRun().GetStepNote(); note != "waiting: agent busy" {
		t.Errorf("restored note under DETACHED = %q", note)
	}
	waitUntil(t, func() bool { return e.notes.n() == 3 })
	if e.notes.n() != 3 || !strings.Contains(e.notes.msgs[2], "NOTIFICATION_KIND_AGENT_DETACHED") {
		t.Errorf("notifications %v", e.notes.msgs)
	}

	// A stale check-failed note nobody overlaid (the daemon restarted with it)
	// goes at the next write whose check isn't CHECK_FAILED; and when the check
	// fails again it is not what comes back afterwards.
	e.put(t, "z", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, &pb.WorkerRun{Id: "r3", StepNote: swb.CheckFailedNote("old")})
	e.tokens.issue("z", 5)
	e.m.MarkAgentUnknown("z")
	waitUntil(t, func() bool { return e.get(t, "z").GetController().GetRun().GetStepNote() == "" })
	e.put(t, "y", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, &pb.WorkerRun{Id: "r4", StepNote: swb.CheckFailedNote("old")})
	e.tokens.issue("y", 6)
	e.m.lists.invalidate()
	e.m.AgentClientExited("y", 6)
	e.waitState(t, "y", pb.AgentCheck_STATE_CHECK_FAILED)
	e.run.setOut("y", goneOut)
	e.m.RecheckOrphan("y")
	e.waitState(t, "y", pb.AgentCheck_STATE_CLEAR)
	if note := e.get(t, "y").GetController().GetRun().GetStepNote(); note != "" {
		t.Errorf("a stale failure came back: %q", note)
	}
	waitUntil(t, func() bool { return e.notes.n() == 4 }) // y's own CHECK_FAILED notice

	// A sandbox without a run: the notification, no note.
	e.put(t, "p", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("p", 4)
	e.m.AgentClientExited("p", 4)
	e.waitState(t, "p", pb.AgentCheck_STATE_CHECK_FAILED)
	waitUntil(t, func() bool { return e.notes.n() == 5 })
	if e.notes.n() != 5 || strings.Contains(e.notes.msgs[4], "(run ") {
		t.Errorf("notifications %v", e.notes.msgs)
	}
}

// A lone orphan at start-up keeps its own AGENT_DETACHED (with the agent's
// last state, SWI-25 A6, and its orchestrator run); one found after start-up
// is notified alone too (SWI-25 A2).
func TestOrphansAtStartSingleOrphanNotifiesItself(t *testing.T) {
	e := newOrphanEnv(t)
	running := pb.SandboxState_SANDBOX_STATE_RUNNING
	e.put(t, "one", running, pb.AgentStatus_AGENT_STATUS_WORKING, &pb.WorkerRun{Id: "r1"})
	e.tokens.issue("one", 4)
	e.run.setOut("one", aliveOut(4))
	e.put(t, "gone", running, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("gone", 5)
	e.run.setOut("gone", goneOut)
	e.m.PrepareOrphanCheck()(context.Background())
	e.waitState(t, "one", pb.AgentCheck_STATE_DETACHED)
	e.waitState(t, "gone", pb.AgentCheck_STATE_CLEAR)
	waitUntil(t, func() bool { return e.notes.n() == 1 })
	if e.notes.n() != 1 || !strings.HasPrefix(e.notes.msgs[0], "one NOTIFICATION_KIND_AGENT_DETACHED "+detachedPrefix+" — t to Replace or Wait (run r1) (last: working, ") || !strings.HasSuffix(e.notes.msgs[0], "1 proc)") {
		t.Fatalf("notifications %v", e.notes.msgs)
	}
	// After start-up: its own notice. (The shared listing the start-up check
	// cached predates this sandbox: dropped, so its probe lists afresh.)
	e.put(t, "later", running, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	e.tokens.issue("later", 6)
	e.run.setOut("later", aliveOut(6))
	e.m.lists.invalidate()
	e.m.AgentClientExited("later", 6)
	e.waitState(t, "later", pb.AgentCheck_STATE_DETACHED)
	waitUntil(t, func() bool { return e.notes.n() == 2 })
	if e.notes.n() != 2 || !strings.HasPrefix(e.notes.msgs[1], "later NOTIFICATION_KIND_AGENT_DETACHED ") {
		t.Errorf("notifications %v", e.notes.msgs)
	}
}

// The start-up batch closes when its last probe ends, even when one probe
// gave no answer (dropped busy, retrying): the aggregate names what was found
// by then, and a shutdown mid-feed closes it too.
func TestOrphansAtStartBatchClosesOnTheLastProbe(t *testing.T) {
	saved := orphanProbeConcurrency
	orphanProbeConcurrency = 1
	t.Cleanup(func() { orphanProbeConcurrency = saved })
	e := newOrphanEnv(t)
	running, idle := pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE
	for _, id := range []string{"a", "b", "c"} {
		e.put(t, id, running, idle, nil)
		e.tokens.issue(id, 1)
		e.run.setOut(id, aliveOut(1))
	}
	ctx, cancel := context.WithCancel(context.Background())
	// The first probe is held; the feed is cancelled while it is, so b and c
	// never start: the batch closes with a's answer alone.
	hold := make(chan struct{})
	e.run.setHook(func(kind, ref string) {
		if kind == "probe" && ref == "a" {
			<-hold
		}
	})
	e.m.PrepareOrphanCheck()(ctx)
	waitUntil(t, func() bool { return e.run.count("probe") == 1 })
	cancel()
	time.Sleep(10 * time.Millisecond)
	close(hold)
	e.waitState(t, "a", pb.AgentCheck_STATE_DETACHED)
	waitUntil(t, func() bool { return e.notes.n() == 1 })
	if e.notes.n() != 1 || !strings.HasPrefix(e.notes.msgs[0], "a NOTIFICATION_KIND_AGENT_DETACHED ") {
		t.Errorf("notifications %v", e.notes.msgs)
	}
	if e.m.orphans.batch != nil {
		t.Error("the batch is still open")
	}
}

// The bulk Replace's shared reap bound (the TUI's deadline) is the daemon's.
func TestBulkReplaceReapBound(t *testing.T) {
	if orphanKillWait+orphanProbeTimeout != swb.BulkReplaceReapBound {
		t.Errorf("orphanKillWait+orphanProbeTimeout = %v, swb.BulkReplaceReapBound = %v", orphanKillWait+orphanProbeTimeout, swb.BulkReplaceReapBound)
	}
}

// SWI-35: a check failing for as long as its cause lasts logs each distinct
// error once, not once per retry, plus one line as it is surfaced
// CHECK_FAILED, which the AGENT_CHECK_FAILED notification correlates with.
func TestCheckFailureLogDedupe(t *testing.T) {
	e := newOrphanEnv(t)
	orphanRetryBase = time.Hour // no retry runs meanwhile; fastOrphans restores it
	e.put(t, "s", pb.SandboxState_SANDBOX_STATE_RUNNING, pb.AgentStatus_AGENT_STATUS_IDLE, nil)
	o := e.m.orphans
	o.setUnknown("s")
	o.mu.Lock()
	epoch := o.of("s").epoch
	o.mu.Unlock()
	logs := captureLog(t)
	for _, msg := range []string{"list sandboxes: boom", "list sandboxes: boom", "list sandboxes: boom", "list sandboxes: other"} {
		o.failed("s", epoch, errors.New(msg))
	}
	out := logs.String()
	if n := strings.Count(out, "check for a detached agent failed"); n != 2 {
		t.Errorf("failure logged %d times; want 2 (one per distinct error):\n%s", n, out)
	}
	if n := strings.Count(out, "surfaced as CHECK_FAILED"); n != 1 || !strings.Contains(out, "still failing after 3 attempts") {
		t.Errorf("escalation logged %d times; want once, at the third attempt:\n%s", n, out)
	}
	if e.state("s") != pb.AgentCheck_STATE_CHECK_FAILED || e.notes.n() != 1 {
		t.Errorf("state %v, %d notifications; want CHECK_FAILED, one", e.state("s"), e.notes.n())
	}
}
