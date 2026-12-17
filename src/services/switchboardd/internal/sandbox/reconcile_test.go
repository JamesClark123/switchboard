package sandbox

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
	"github.com/jamesclark123/switchboard/services/switchboardd/internal/registry"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// SWI-13: reconciliation reads the runtime once per pass, never reads
// "couldn't tell" as "stopped", and leaves records mid-operation alone.

// putRecord stores a sandbox record directly (no launch) in the given state.
func putRecord(t *testing.T, reg *registry.Registry, id, name, ref string, state pb.SandboxState) *pb.Sandbox {
	t.Helper()
	sb := &pb.Sandbox{Id: id, DisplayName: name, ContainerRef: ref, State: state, UpdatedAt: timestamppb.Now()}
	if err := reg.Put(sb); err != nil {
		t.Fatal(err)
	}
	return sb
}

func stateOf(t *testing.T, reg *registry.Registry, id string) pb.SandboxState {
	t.Helper()
	got, err := reg.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return got.GetState()
}

// recordEmits counts the manager's change events per sandbox id.
func recordEmits(m *Manager) map[string]int {
	emits := map[string]int{}
	m.SetOnChange(func(s *pb.Sandbox) { emits[s.GetId()]++ })
	return emits
}

func TestReconcileUnreadableRuntimeKeepsState(t *testing.T) {
	m, reg, runner, _ := newTestManager(t)
	putRecord(t, reg, "id-run", "run", "run", pb.SandboxState_SANDBOX_STATE_RUNNING)
	putRecord(t, reg, "id-stop", "stop", "stop", pb.SandboxState_SANDBOX_STATE_STOPPED)
	runner.running["stop"] = true // would be re-adopted, if the runtime could be read
	runner.listErr = errors.New("docker daemon not running")
	emits := recordEmits(m)

	changed, err := m.Reconcile(context.Background())
	if err == nil {
		t.Fatal("Reconcile with an unreadable runtime: want an error")
	}
	if len(changed) != 0 || len(emits) != 0 {
		t.Errorf("unreadable runtime changed %v / emitted %v; want nothing", changed, emits)
	}
	if got := stateOf(t, reg, "id-run"); got != pb.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("running record = %v; want RUNNING kept", got)
	}
	if got := stateOf(t, reg, "id-stop"); got != pb.SandboxState_SANDBOX_STATE_STOPPED {
		t.Errorf("stopped record = %v; want STOPPED kept", got)
	}

	// The startup path behaves the same.
	if err := m.Readopt(context.Background()); err == nil {
		t.Error("Readopt with an unreadable runtime: want an error")
	}
	if got := stateOf(t, reg, "id-run"); got != pb.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("readopt: running record = %v; want RUNNING kept", got)
	}
}

func TestReconcileFollowsAReadableRuntime(t *testing.T) {
	m, reg, runner, _ := newTestManager(t)
	putRecord(t, reg, "id-a", "a", "a", pb.SandboxState_SANDBOX_STATE_RUNNING) // listed stopped
	putRecord(t, reg, "id-b", "b", "b", pb.SandboxState_SANDBOX_STATE_RUNNING) // absent from the listing
	putRecord(t, reg, "id-c", "c", "c", pb.SandboxState_SANDBOX_STATE_STOPPED) // listed running
	putRecord(t, reg, "id-d", "d", "d", pb.SandboxState_SANDBOX_STATE_RUNNING) // listed running: unchanged
	putRecord(t, reg, "id-e", "e", "", pb.SandboxState_SANDBOX_STATE_RUNNING)  // no container
	runner.running = map[string]bool{"a": false, "c": true, "d": true, "e": true}
	emits := recordEmits(m)

	changed, err := m.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]pb.SandboxState{
		"id-a": pb.SandboxState_SANDBOX_STATE_STOPPED,
		"id-b": pb.SandboxState_SANDBOX_STATE_STOPPED,
		"id-c": pb.SandboxState_SANDBOX_STATE_RUNNING,
		"id-d": pb.SandboxState_SANDBOX_STATE_RUNNING,
		"id-e": pb.SandboxState_SANDBOX_STATE_STOPPED,
	}
	for id, st := range want {
		if got := stateOf(t, reg, id); got != st {
			t.Errorf("%s = %v; want %v", id, got, st)
		}
	}
	if len(changed) != 4 {
		t.Errorf("changed %d records; want 4 (a, b, c, e)", len(changed))
	}
	for _, id := range []string{"id-a", "id-b", "id-c", "id-e"} {
		if emits[id] != 1 {
			t.Errorf("%s emitted %d times; want 1", id, emits[id])
		}
	}
	if emits["id-d"] != 0 {
		t.Errorf("unchanged id-d emitted %d times; want 0", emits["id-d"])
	}
	if runner.lists != 1 {
		t.Errorf("ListStatuses called %d times for 5 sandboxes; want 1", runner.lists)
	}

	// A second pass over an agreeing registry changes nothing.
	if changed, err := m.Reconcile(context.Background()); err != nil || len(changed) != 0 {
		t.Errorf("second Reconcile = %v, %v; want no changes", changed, err)
	}
}

func TestReconcileMatchesByNameOrID(t *testing.T) {
	m, reg, runner, _ := newTestManager(t)
	putRecord(t, reg, "id-1", "by-name", "by-name", pb.SandboxState_SANDBOX_STATE_STOPPED)
	putRecord(t, reg, "id-2", "renamed", "old", pb.SandboxState_SANDBOX_STATE_STOPPED)
	// sbx lists the first by its name, the second only under the id.
	runner.running = map[string]bool{"by-name": true, "id-2": true}
	if _, err := m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"id-1", "id-2"} {
		if got := stateOf(t, reg, id); got != pb.SandboxState_SANDBOX_STATE_RUNNING {
			t.Errorf("%s = %v; want RUNNING", id, got)
		}
	}
}

func TestReconcileLeavesOperationsAlone(t *testing.T) {
	m, reg, runner, _ := newTestManager(t)
	for _, st := range []pb.SandboxState{
		pb.SandboxState_SANDBOX_STATE_CREATING,
		pb.SandboxState_SANDBOX_STATE_DESTROYING,
		pb.SandboxState_SANDBOX_STATE_ERROR,
	} {
		putRecord(t, reg, "id-"+st.String(), st.String(), st.String(), st)
	}
	putRecord(t, reg, "id-busy", "busy", "busy", pb.SandboxState_SANDBOX_STATE_RUNNING)
	if err := m.ops.acquire("id-busy", opRefresh); err != nil {
		t.Fatal(err)
	}
	runner.running = map[string]bool{} // nothing listed: every record would go STOPPED

	if _, err := m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, st := range []pb.SandboxState{
		pb.SandboxState_SANDBOX_STATE_CREATING,
		pb.SandboxState_SANDBOX_STATE_DESTROYING,
		pb.SandboxState_SANDBOX_STATE_ERROR,
	} {
		if got := stateOf(t, reg, "id-"+st.String()); got != st {
			t.Errorf("%v record = %v; want untouched", st, got)
		}
	}
	if got := stateOf(t, reg, "id-busy"); got != pb.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("latched record = %v; want untouched", got)
	}

	// A lifecycle operation in flight (Stop, Restart, Destroy, ...) is skipped
	// the same way, without refusing anything.
	m.ops.release("id-busy")
	done := m.lifecycle.begin("id-busy")
	if _, err := m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(t, reg, "id-busy"); got != pb.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("record mid-lifecycle-operation = %v; want untouched", got)
	}
	done()
	if _, err := m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(t, reg, "id-busy"); got != pb.SandboxState_SANDBOX_STATE_STOPPED {
		t.Errorf("record after the operation = %v; want STOPPED", got)
	}
}

// A transitional record a previous daemon left behind (written before this
// manager started) is settled by every pass — startup or a later retry.
func TestReconcileSettlesStaleTransitionalRecords(t *testing.T) {
	m, reg, runner, _ := newTestManager(t)
	old := timestamppb.New(m.started.Add(-time.Hour))
	for id, st := range map[string]pb.SandboxState{
		"id-creating": pb.SandboxState_SANDBOX_STATE_CREATING,
		"id-error":    pb.SandboxState_SANDBOX_STATE_ERROR,
	} {
		if err := reg.Put(&pb.Sandbox{Id: id, DisplayName: id, ContainerRef: id, State: st, UpdatedAt: old}); err != nil {
			t.Fatal(err)
		}
	}
	runner.running = map[string]bool{"id-error": true}
	if _, err := m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(t, reg, "id-creating"); got != pb.SandboxState_SANDBOX_STATE_STOPPED {
		t.Errorf("stale CREATING = %v; want STOPPED", got)
	}
	if got := stateOf(t, reg, "id-error"); got != pb.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("stale ERROR with a running container = %v; want RUNNING", got)
	}
}

// A record destroyed mid-pass is skipped; the rest of the pass still runs.
func TestReconcileSurvivesARecordDestroyedMeanwhile(t *testing.T) {
	m, reg, _, _ := newTestManager(t)
	putRecord(t, reg, "id-a", "a", "a", pb.SandboxState_SANDBOX_STATE_RUNNING)
	putRecord(t, reg, "id-b", "b", "b", pb.SandboxState_SANDBOX_STATE_RUNNING)
	m.runner = &racingRunner{fakeRunner: newFakeRunner(), during: func() {
		if err := reg.Delete("id-a"); err != nil {
			t.Error(err)
		}
	}}
	emits := recordEmits(m)
	logs := captureLog(t)
	changed, err := m.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if emits["id-a"] != 0 {
		t.Errorf("a destroyed record was emitted %d times; want 0", emits["id-a"])
	}
	if len(changed) != 1 || stateOf(t, reg, "id-b") != pb.SandboxState_SANDBOX_STATE_STOPPED {
		t.Errorf("changed %v; want id-b STOPPED after id-a vanished", changed)
	}
	// An expected race, not a warning (only real write failures warn).
	if strings.Contains(logs.String(), "[warn]") {
		t.Errorf("a destroy racing the pass logged a warning:\n%s", logs)
	}
}

// captureLog redirects the standard logger for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(flags) })
	return &buf
}

// A worker found running again is brought up like after a Restart.
func TestReconcileBringsUpARestartedWorker(t *testing.T) {
	m, reg, runner, _ := newTestManager(t)
	if err := reg.Put(&pb.Sandbox{
		Id: "id-w", DisplayName: "w", ContainerRef: "w", State: pb.SandboxState_SANDBOX_STATE_STOPPED,
		Controller: &pb.SandboxController{OrchestratorId: "orch"}, UpdatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	putRecord(t, reg, "id-plain", "plain", "plain", pb.SandboxState_SANDBOX_STATE_STOPPED)
	runner.running = map[string]bool{"w": true, "plain": true}
	broughtUp := make(chan string, 2)
	m.SetOnBringUp(func(sb *pb.Sandbox) { broughtUp <- sb.GetId() })

	if _, err := m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-broughtUp:
		if id != "id-w" {
			t.Errorf("brought up %s; want only the worker id-w", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the restarted worker was not brought up")
	}
	select {
	case id := <-broughtUp:
		t.Errorf("also brought up %s; want only the worker", id)
	case <-time.After(50 * time.Millisecond):
	}
}

// With the non-blocking observer set (SWI-15), Announce calls it in line, before
// Reconcile returns, and never spawns the blocking one.
func TestReconcileCallsGoBringUpInLine(t *testing.T) {
	m, reg, runner, _ := newTestManager(t)
	if err := reg.Put(&pb.Sandbox{
		Id: "id-w", DisplayName: "w", ContainerRef: "w", State: pb.SandboxState_SANDBOX_STATE_STOPPED,
		Controller: &pb.SandboxController{OrchestratorId: "orch"}, UpdatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	runner.running = map[string]bool{"w": true}
	var started, order []string
	m.SetOnBringUp(func(*pb.Sandbox) { t.Error("the blocking observer ran") })
	m.SetGoBringUp(func(sb *pb.Sandbox) {
		started = append(started, sb.GetId())
		order = append(order, "bring-up")
	})
	m.onChange = func(sb *pb.Sandbox) {
		if sb.GetId() == "id-w" {
			order = append(order, "emit")
		}
	}
	if _, err := m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(started) != 1 || started[0] != "id-w" {
		t.Errorf("started %v before Reconcile returned; want [id-w]", started)
	}
	// Marked before it is published (PR #17 run-505): the emit wakes a local
	// dispatch, which must find the bring-up already holding the agent start.
	if len(order) != 2 || order[0] != "bring-up" || order[1] != "emit" {
		t.Errorf("order %v; want [bring-up emit]", order)
	}
}

// A record written while the runtime was being read (a Stop or Restart that
// finished in between) keeps the newer write.
func TestReconcileSkipsARecordWrittenMeanwhile(t *testing.T) {
	m, reg, _, _ := newTestManager(t)
	putRecord(t, reg, "id-x", "x", "x", pb.SandboxState_SANDBOX_STATE_RUNNING)
	runner := &racingRunner{fakeRunner: newFakeRunner(), during: func() {
		if _, err := reg.Update("id-x", func(s *pb.Sandbox) error {
			s.UpdatedAt = timestamppb.New(s.GetUpdatedAt().AsTime().Add(time.Second))
			return nil
		}); err != nil {
			t.Error(err)
		}
	}}
	m.runner = runner // "x" absent from the listing: a stale pass would stop it
	emits := recordEmits(m)

	changed, err := m.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 0 || emits["id-x"] != 0 {
		t.Errorf("reconcile overwrote a newer write: changed %v, emits %v", changed, emits)
	}
	if got := stateOf(t, reg, "id-x"); got != pb.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("id-x = %v; want RUNNING kept", got)
	}
}

// racingRunner runs during while the listing is being read.
type racingRunner struct {
	*fakeRunner
	during func()
}

func (r *racingRunner) ListStatuses(ctx context.Context) (map[string]string, error) {
	r.during()
	return r.fakeRunner.ListStatuses(ctx)
}

// A status this daemon does not know (a transient "starting", say) leaves the
// record alone instead of reading it as stopped.
func TestReconcileLeavesUnknownStatusesAlone(t *testing.T) {
	m, reg, _, _ := newTestManager(t)
	putRecord(t, reg, "id-s", "s", "s", pb.SandboxState_SANDBOX_STATE_RUNNING)
	m.runner = &statusRunner{fakeRunner: newFakeRunner(), statuses: map[string]string{"s": "starting"}}
	if changed, err := m.Reconcile(context.Background()); err != nil || len(changed) != 0 {
		t.Errorf("Reconcile = %v, %v; want no change", changed, err)
	}
	if got := stateOf(t, reg, "id-s"); got != pb.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("record with an unknown status = %v; want RUNNING kept", got)
	}
}

// An unknown status is logged once per status word, so a runtime that reports
// stopped under another word shows up in the log rather than silently.
func TestReconcileWarnsOncePerUnknownStatus(t *testing.T) {
	m, reg, _, _ := newTestManager(t)
	putRecord(t, reg, "id-x", "x", "x", pb.SandboxState_SANDBOX_STATE_RUNNING)
	putRecord(t, reg, "id-y", "y", "y", pb.SandboxState_SANDBOX_STATE_RUNNING)
	putRecord(t, reg, "id-z", "z", "z", pb.SandboxState_SANDBOX_STATE_RUNNING)
	m.runner = &statusRunner{fakeRunner: newFakeRunner(), statuses: map[string]string{"x": "exited", "y": "exited", "z": "paused"}}
	logs := captureLog(t)
	for range 2 {
		if _, err := m.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	out := logs.String()
	if n := strings.Count(out, `unknown sbx status "exited"`); n != 1 {
		t.Errorf(`"exited" warned %d times; want once:\n%s`, n, out)
	}
	if n := strings.Count(out, `unknown sbx status "paused"`); n != 1 {
		t.Errorf(`"paused" warned %d times; want once:\n%s`, n, out)
	}
}

// ReconcileRecords writes without announcing; Announce then emits what is
// still current, and skips a record written again since (its own write
// announced it, and replaying the older state could tear a running sandbox
// down).
func TestReconcileRecordsThenAnnounce(t *testing.T) {
	m, reg, _, _ := newTestManager(t)
	putRecord(t, reg, "id-a", "a", "a", pb.SandboxState_SANDBOX_STATE_RUNNING)
	putRecord(t, reg, "id-b", "b", "b", pb.SandboxState_SANDBOX_STATE_RUNNING)
	putRecord(t, reg, "id-c", "c", "c", pb.SandboxState_SANDBOX_STATE_RUNNING)
	emits := recordEmits(m)

	changed, err := m.ReconcileRecords(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 3 || len(emits) != 0 {
		t.Fatalf("ReconcileRecords changed %d, emitted %v; want 3 written, nothing emitted", len(changed), emits)
	}
	if got := stateOf(t, reg, "id-a"); got != pb.SandboxState_SANDBOX_STATE_STOPPED {
		t.Errorf("record after ReconcileRecords = %v; want STOPPED written", got)
	}
	// id-b is started again, and id-c destroyed, before the announcement.
	if _, err := reg.Update("id-b", func(s *pb.Sandbox) error {
		s.State = pb.SandboxState_SANDBOX_STATE_RUNNING
		s.UpdatedAt = timestamppb.New(time.Now().Add(time.Second))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Delete("id-c"); err != nil {
		t.Fatal(err)
	}

	m.Announce(changed)
	if emits["id-a"] != 1 {
		t.Errorf("id-a emitted %d times; want 1", emits["id-a"])
	}
	if emits["id-b"] != 0 || emits["id-c"] != 0 {
		t.Errorf("superseded records emitted %v; want none for id-b, id-c", emits)
	}
}

// A stale ERROR record found running again drops the old failure text; one
// settled STOPPED keeps it, so the reason it never came up stays visible.
func TestReconcileClearsASettledError(t *testing.T) {
	m, reg, runner, _ := newTestManager(t)
	if err := reg.Put(&pb.Sandbox{
		Id: "id-e", DisplayName: "e", ContainerRef: "e", State: pb.SandboxState_SANDBOX_STATE_ERROR,
		Error: "sbx create: boom", UpdatedAt: timestamppb.New(m.started.Add(-time.Hour)),
	}); err != nil {
		t.Fatal(err)
	}
	runner.running = map[string]bool{"e": true}
	if _, err := m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := reg.Get("id-e")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetState() != pb.SandboxState_SANDBOX_STATE_RUNNING || got.GetError() != "" {
		t.Errorf("settled record = %v %q; want RUNNING with no error", got.GetState(), got.GetError())
	}

	if err := reg.Put(&pb.Sandbox{
		Id: "id-f", DisplayName: "f", State: pb.SandboxState_SANDBOX_STATE_ERROR,
		Error: "sbx create: boom", UpdatedAt: timestamppb.New(m.started.Add(-time.Hour)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := reg.Get("id-f"); got.GetState() != pb.SandboxState_SANDBOX_STATE_STOPPED || got.GetError() != "sbx create: boom" {
		t.Errorf("settled record = %v %q; want STOPPED keeping its error", got.GetState(), got.GetError())
	}
}

// statusRunner answers ListStatuses with fixed statuses.
type statusRunner struct {
	*fakeRunner
	statuses map[string]string
}

func (r *statusRunner) ListStatuses(context.Context) (map[string]string, error) {
	return r.statuses, nil
}

// SWI-13 review: the teardown runs before the observer publishes, so a write
// landing during it (a restart's RUNNING) is published before the pass's
// STOPPED. Announce then publishes the record as it is now, so the last state
// clients see is the current one.
func TestAnnounceRepublishesAWriteDuringTheTeardown(t *testing.T) {
	m, reg, _, _ := newTestManager(t)
	putRecord(t, reg, "id-a", "a", "a", pb.SandboxState_SANDBOX_STATE_RUNNING)
	changed, err := m.ReconcileRecords(context.Background())
	if err != nil || len(changed) != 1 {
		t.Fatalf("ReconcileRecords = %v / %v; want id-a stopped", changed, err)
	}
	var published []pb.SandboxState
	m.SetOnChange(func(s *pb.Sandbox) {
		if s.GetState() == pb.SandboxState_SANDBOX_STATE_STOPPED && len(published) == 0 {
			// The developer restarts it while the teardown runs; that write
			// announces itself (published here first).
			restarted, err := reg.Update("id-a", func(x *pb.Sandbox) error {
				x.State = pb.SandboxState_SANDBOX_STATE_RUNNING
				x.UpdatedAt = timestamppb.New(time.Now().Add(time.Second))
				return nil
			})
			if err != nil {
				t.Error(err)
				return
			}
			published = append(published, restarted.GetState())
		}
		published = append(published, s.GetState())
	})

	m.Announce(changed)
	if n := len(published); n == 0 || published[n-1] != pb.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("published %v; want the current RUNNING last", published)
	}
}

// SWI-35 review: an unreadable listing entry is not a status sbx printed, so
// reconcile leaves its record alone without logging it as an unknown status
// (the runner logged it with its cause), and a probe that fails on it names
// the decode error rather than a status called "unparseable".
func TestUnreadableEntryLeavesTheRecordAndNamesTheCause(t *testing.T) {
	m, reg, _, _ := newTestManager(t)
	putRecord(t, reg, "id-s", "s", "s", pb.SandboxState_SANDBOX_STATE_RUNNING)
	cause := "json: cannot unmarshal number into Go struct field .status of type string"
	m.runner = &statusRunner{fakeRunner: newFakeRunner(), statuses: map[string]string{"s": statusUnparseable + cause}}
	logs := captureLog(t)
	if changed, err := m.Reconcile(context.Background()); err != nil || len(changed) != 0 {
		t.Errorf("Reconcile = %v, %v; want no change", changed, err)
	}
	if got := stateOf(t, reg, "id-s"); got != pb.SandboxState_SANDBOX_STATE_RUNNING {
		t.Errorf("record with an unreadable entry = %v; want RUNNING kept", got)
	}
	if out := logs.String(); strings.Contains(out, "unknown sbx status") {
		t.Errorf("the sentinel was logged as an sbx status:\n%s", out)
	}
	_, out, err := m.orphans.running(context.Background(), "id-s", true)
	if out != probeFailed || err == nil {
		t.Fatalf("running = %v, %v; want a failed probe", out, err)
	}
	if msg := err.Error(); !strings.Contains(msg, cause) || strings.Contains(msg, `status "unparseable`) {
		t.Errorf("probe error %q; want the decode cause, not a status", msg)
	}
}
