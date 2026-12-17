package ui

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	swb "github.com/jamesclark123/switchboard/libs/switchboard-proto"
	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Detached agents (SWI-17, research R14; contracts/jobs-ui.md). After its
// owning daemon restarts, a sandbox's agent can survive as an orphan the daemon
// can neither show nor type into. The daemon only detects and surfaces it
// (AgentSession.agent_check); only the developer stops it. `t`/`T` on such a
// sandbox, worker or not, opens a Wait/Replace dialog instead of the terminal;
// a sandbox whose check keeps failing offers Restart sandbox/Wait; one still
// being checked asks to wait. `R` on the Workers view replaces every idle
// detached worker at once (SWI-25 A1, replaceDetachedWorkers).

// The daemon's refusal texts the TUI recognises (research R14, the gate).
const (
	detachedRefusal = "agent detached by a daemon restart"
	checkingRefusal = "checking for a detached agent"
)

// replacingText is the status while a Replace re-attaches.
const replacingText = "replacing the detached agent…"

// replaceOrphanMsg is an accepted Replace: re-attach with replace_orphan.
type replaceOrphanMsg struct {
	sb       *pb.Sandbox
	host     string
	d        Daemon
	external bool
	returnTo screen
}

// orphanReplacedMsg ends a Replace started from `T`: the external window opens
// once the fresh agent is up.
type orphanReplacedMsg struct {
	sb   *pb.Sandbox
	host string
	err  error
}

// orphanGate decides whether `t`/`T` may attach to sb now. When it may not, it
// returns the dialog (or the wait notice) and true.
func (m Model) orphanGate(sb *pb.Sandbox, host string, d Daemon, external bool, returnTo screen) (tea.Model, tea.Cmd, bool) {
	check := sb.GetAgent().GetAgentCheck()
	switch check.GetState() {
	case pb.AgentCheck_STATE_UNKNOWN:
		m.status = checkingRefusal + "… try again in a moment"
		return m, nil, true
	case pb.AgentCheck_STATE_DETACHED:
		mm, cmd := m.confirmReplaceOrphan(sb, host, d, external, returnTo, check)
		return mm, cmd, true
	case pb.AgentCheck_STATE_CHECK_FAILED:
		mm, cmd := m.confirmRestartUnchecked(sb, d, returnTo, check)
		return mm, cmd, true
	}
	return m, nil, false
}

// lastSeenText is the detached agent's last known state and time ("working
// 10:42", dated when not today's), worded as the row note is
// (swb.LastStateLabel, swb.SeenAt); the time is left out when the daemon
// recorded none.
func lastSeenText(check *pb.AgentCheck) string {
	state := swb.LastStateLabel(check.GetLastStatus())
	if state == "unknown state" {
		state = "in an unknown state"
	}
	if ts := check.GetLastSeenAt(); ts != nil {
		state += " " + swb.SeenAt(ts.AsTime(), time.Time{})
	}
	return state
}

// failsOnReplace reports whether replacing the agent fails the worker's run:
// an ACTION run does (research R14); a run without steps is all action.
func failsOnReplace(r *pb.WorkerRun) bool {
	switch r.GetStepRole() {
	case pb.StepRole_STEP_ROLE_SETUP, pb.StepRole_STEP_ROLE_CLEANUP:
		return false
	}
	return r != nil
}

// confirmReplaceOrphan opens the Wait/Replace dialog. Wait is the default
// (enter) unless the agent was last seen idle and replacing fails no run, so
// neither a developer's own turn nor a run is ended by a reflexive enter.
func (m Model) confirmReplaceOrphan(sb *pb.Sandbox, host string, d Daemon, external bool, returnTo screen, check *pb.AgentCheck) (tea.Model, tea.Cmd) {
	name := sanitizeLine(sb.GetDisplayName(), 40)
	seen := "Last seen " + lastSeenText(check)
	run := sb.GetController().GetRun()
	if run != nil {
		seen += " on " + sanitizeLine(run.GetId(), 0)
	}
	warning := "Replacing stops it."
	if run != nil && failsOnReplace(run) {
		warning = "Replacing stops it and fails " + sanitizeLine(run.GetId(), 0) + "."
	}
	msg := replaceOrphanMsg{sb: sb, host: host, d: d, external: external, returnTo: returnTo}
	st := confirmState{
		title:        name + "'s agent was detached by a daemon restart",
		body:         []string{seen + ".", "It can't be shown or typed into. Replace it?"},
		warning:      warning,
		returnTo:     returnTo,
		acceptLabel:  "replace",
		cancelLabel:  "wait",
		enterCancels: check.GetLastStatus() != pb.AgentStatus_AGENT_STATUS_IDLE || (run != nil && failsOnReplace(run)),
		onConfirm:    func() tea.Msg { return msg },
	}
	if !external {
		// SWI-24 (FR-533): the dialog can lead to an in-place attach, so a `v`
		// failure is held while it shows, and an accept passes the hold to the
		// attach (its number is the next termSeq) in the same message, with no
		// gap for the wrapper to release it in. A recent one already showing
		// stays on the status line behind the dialog, not held as well (an attach
		// ending just before this copied it), and an accept holds it however long
		// the dialog was open. An old attach error still showing has nothing to do
		// with a failure held behind the dialog, so it won't be joined.
		m.termFail = ""
		kept := m.recentVFail()
		if kept != "" && m.vHold.text == kept {
			m.vHold.text = ""
		}
		st.holdsV = true
		st.onAccept = func(m *Model) {
			m.vHold.seq = m.termSeq + 1
			m.vHold.since = nowFunc()
			if m.vHold.text == "" && m.status == kept {
				m.vHold.text = kept
			}
		}
	}
	return m.enterConfirm(st)
}

// checkErrWidth bounds the check-failed dialog's error text: generous enough
// for a whole listing decode error (~8 wrapped modal lines at worst), bounded
// so a pathological error cannot fill the terminal (SWI-35).
const checkErrWidth = 500

// confirmRestartUnchecked is `t` on a sandbox whose detached-agent check keeps
// failing: Restart sandbox (which ends every process in it, the only stop that
// needs no `sbx exec`) or Wait, the default. The dialog itself is the confirm
// naming the run a restart fails.
func (m Model) confirmRestartUnchecked(sb *pb.Sandbox, d Daemon, returnTo screen, check *pb.AgentCheck) (tea.Model, tea.Cmd) {
	name := sanitizeLine(sb.GetDisplayName(), 40)
	warning := "Restarting ends every process in it."
	if run := sb.GetController().GetRun(); run != nil && failsOnReplace(run) {
		warning = "Restarting ends every process in it and fails " + sanitizeLine(run.GetId(), 0) + "."
	}
	id := sb.GetId()
	return m.enterConfirm(confirmState{
		title: "Can't check " + name + " for a detached agent",
		// The error at checkErrWidth, not the old 60-column cut (SWI-35): the
		// modal wraps it across lines, so a decode failure's useful part (the
		// field and type that changed, at the end) is readable. Still bounded:
		// an error embedding a command's whole stderr must not push the
		// dialog's own options off the screen. The row note keeps its short
		// form (orphanNote).
		body:         []string{"can't check for a detached agent: " + sanitizeLine(check.GetError(), checkErrWidth), "Restart the sandbox, or wait for the check?"},
		warning:      warning,
		returnTo:     returnTo,
		acceptLabel:  "restart sandbox",
		cancelLabel:  "wait",
		enterCancels: true,
		sandboxID:    id,
		verb:         "restarting",
		onConfirm: func() tea.Msg {
			// A restart of a running sandbox is a stop, then a start: only the
			// stop ends the processes in it. Each gets its own timeout, as
			// stopCmd and restartCmd do, so a slow drain can't starve the start.
			stop := func() error {
				ctx, cancel := ctxTimeout()
				defer cancel()
				_, err := d.Stop(ctx, id)
				return err
			}
			if err := stop(); err != nil {
				return errMsg{err}
			}
			ctx, cancel := ctxTimeout()
			defer cancel()
			if _, err := d.Restart(ctx, id); err != nil {
				return errMsg{err}
			}
			return statusMsg("restarted " + name)
		},
	})
}

// startReplaceOrphan runs an accepted Replace. In place it is the terminal's
// own attach with replace_orphan; from `T` the replacing attach is made here and
// closed, then the external window opens on the fresh agent.
func (m Model) startReplaceOrphan(msg replaceOrphanMsg) (tea.Model, tea.Cmd) {
	if !msg.external {
		return m.attachTerminal(msg.sb, msg.host, msg.d, msg.returnTo, true)
	}
	m.status = replacingText
	d, sb, host := msg.d, msg.sb, msg.host
	cols, rows := uint32(m.bodyWidth()), uint32(m.termRows())
	return m, func() tea.Msg {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sess, err := d.AttachTerminalReplacing(ctx, sb.GetId(), cols, rows, io.Discard)
		if err != nil {
			return orphanReplacedMsg{sb: sb, host: host, err: err}
		}
		_ = sess.Close()
		return orphanReplacedMsg{sb: sb, host: host}
	}
}

// handleOrphanReplaced opens the external window after a Replace from `T`.
func (m Model) handleOrphanReplaced(msg orphanReplacedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.status = "replace: " + attachErrText(msg.err)
		return m, nil
	}
	return m.spawnExternalTerminal(msg.sb, msg.host)
}

// isDetachedRefusal reports an attach the daemon refused beside a detached agent.
func isDetachedRefusal(err error) bool {
	return status.Code(err) == codes.FailedPrecondition && strings.Contains(status.Convert(err).Message(), detachedRefusal)
}

// refusalCheck is the check to show for a refusal the sandbox record did not
// yet reflect: the record's own when it has one, otherwise a detached agent in
// an unknown state (so Wait is the default).
func refusalCheck(sb *pb.Sandbox) *pb.AgentCheck {
	if c := sb.GetAgent().GetAgentCheck(); c.GetState() == pb.AgentCheck_STATE_DETACHED {
		return c
	}
	return &pb.AgentCheck{State: pb.AgentCheck_STATE_DETACHED}
}

// attachErrText is a refused attach's reason: the daemon's own text for a
// precondition (busy, still checking, detached), the error otherwise.
func attachErrText(err error) string {
	if s, ok := status.FromError(err); ok && s.Code() == codes.FailedPrecondition {
		return sanitizeLine(s.Message(), 0)
	}
	return err.Error()
}

// orphanNote is the sandbox row's note for its detached-agent check (empty when
// clear), and whether it surfaces the row (contracts/jobs-ui.md). A detached
// agent's note carries its last state, when it was last seen and its process
// count (SWI-25 A6), after the prefix the restart-halt matchers rely on and
// what to do, so a row cut short loses the detail before the action.
func orphanNote(sb *pb.Sandbox) (string, bool) {
	check := sb.GetAgent().GetAgentCheck()
	switch check.GetState() {
	case pb.AgentCheck_STATE_UNKNOWN:
		return checkingRefusal + "…", false
	case pb.AgentCheck_STATE_DETACHED:
		return detachedRefusal + " — t to Replace or Wait" + swb.DetachedDetail(check, time.Now()), true
	case pb.AgentCheck_STATE_CHECK_FAILED:
		return swb.CheckFailedNote(sanitizeLine(check.GetError(), 60)), true
	}
	return "", false
}

// --- bulk Replace (SWI-25 A1) ---

// replaceTarget is one daemon's share of a bulk Replace.
type replaceTarget struct {
	d        Daemon
	hostName string
	ids      []string
}

// detachedReplacedMsg is a bulk Replace's result: the outcomes the daemons
// reported and the hosts whose call failed, for the orchestrator it was sent
// from.
type detachedReplacedMsg struct {
	orch     bulkReplaceFlight
	outcomes []*pb.ReplaceDetachedAgentResponse_Outcome
	errs     []string
}

// bulkReplaceFlight is the bulk Replace in flight (Model.bulkReplace): the
// orchestrator whose Workers view sent it, and how many agents it names. One
// at a time: a second `R` while one runs would name the same workers, and its
// "busy" summary could replace the first's.
type bulkReplaceFlight struct {
	host, id, name string
	n              int
}

// bulkReplaceRunningText is the Workers view's line while a bulk Replace runs.
func bulkReplaceRunningText(n int) string {
	return "replacing " + plural(n, "detached agent", "detached agents") + "…"
}

// bulkReplaceRefusal is `R`'s line while a bulk Replace is in flight. It is
// stored on the open view, which may be another orchestrator's, so
// applyDetachedReplaced clears it there when the flight ends.
func bulkReplaceRefusal(f bulkReplaceFlight) string {
	return bulkReplaceRunningText(f.n) + " (" + sanitizeLine(f.name, 32) + ") — wait for its summary"
}

// replaceDetachedWorkers is `R` on the Workers view: every worker of the open
// orchestrator whose listed sandbox has a detached agent and no run is named
// in a confirm, then replaced with one call per owning daemon
// (ReplaceDetachedAgents). Workers with a run keep their per-sandbox `t` →
// Replace, which names the run that fails. Wait is the default unless every
// agent was last seen idle.
func (m Model) replaceDetachedWorkers() (tea.Model, tea.Cmd) {
	d := &m.orchDetail
	if f := m.bulkReplace; f.n > 0 {
		d.status = bulkReplaceRefusal(f)
		return m, nil
	}
	byHost := map[string]*replaceTarget{}
	var hosts, names, tooOld, unreachable []string
	allIdle := true
	for _, w := range d.detail.GetWorkers() {
		if w.GetRunId() != "" {
			continue
		}
		sb, host, why := m.runSandbox(&pb.Run{SandboxId: w.GetSandboxId(), SandboxHostId: w.GetHostId()})
		if why != "" || sb.GetAgent().GetAgentCheck().GetState() != pb.AgentCheck_STATE_DETACHED || sb.GetController().GetRun() != nil {
			continue
		}
		od, err := m.connectedDaemon(host)
		if err != nil {
			unreachable = append(unreachable, sanitizeLine(sb.GetDisplayName(), 24))
			continue
		}
		if !od.HasCapability(capReplaceDetached) {
			tooOld = append(tooOld, sanitizeLine(sb.GetDisplayName(), 24))
			continue
		}
		t := byHost[host]
		if t == nil {
			t = &replaceTarget{d: od, hostName: m.hostDisplayName(host)}
			byHost[host] = t
			hosts = append(hosts, host)
		}
		t.ids = append(t.ids, sb.GetId())
		names = append(names, sanitizeLine(sb.GetDisplayName(), 24))
		if sb.GetAgent().GetAgentCheck().GetLastStatus() != pb.AgentStatus_AGENT_STATUS_IDLE {
			allIdle = false
		}
	}
	if len(names) == 0 {
		d.status = "no idle detached worker to replace (a worker with a run: t → Replace)"
		switch {
		case len(tooOld) > 0:
			d.status = "the daemon of " + strings.Join(tooOld, ", ") + " predates bulk Replace — update with u, or t → Replace"
		case len(unreachable) > 0:
			d.status = "the daemon of " + strings.Join(unreachable, ", ") + " is not connected"
		}
		return m, nil
	}
	sort.Strings(hosts)
	targets := make([]replaceTarget, 0, len(hosts))
	for _, h := range hosts {
		targets = append(targets, *byHost[h])
	}
	d.status = ""
	flight := bulkReplaceFlight{host: d.host, id: d.id, name: d.name, n: len(names)}
	return m.enterConfirm(confirmState{
		title:        fmt.Sprintf("Replace %s of %s?", plural(len(names), "detached agent", "detached agents"), sanitizeLine(d.name, 32)),
		body:         replaceBody(names, tooOld, unreachable),
		warning:      "Replacing stops them.",
		returnTo:     screenOrchDetail,
		acceptLabel:  "replace",
		cancelLabel:  "wait",
		enterCancels: !allIdle,
		onAccept:     func(m *Model) { m.bulkReplace = flight },
		onConfirm:    replaceDetachedCmd(flight, targets),
	})
}

// orchDetailStatus is the Workers view's line as rendered: its status, or,
// when it has none, the running text of a bulk Replace sent from this
// orchestrator. Derived rather than stored, so the running line survives esc,
// re-entry and other status writes until applyDetachedReplaced ends the flight.
func (m Model) orchDetailStatus() string {
	d := m.orchDetail
	if d.status != "" {
		return d.status
	}
	if f := m.bulkReplace; f.n > 0 && f.host == d.host && f.id == d.id {
		return bulkReplaceRunningText(f.n)
	}
	return ""
}

// bulkReplaceOffered reports whether the Workers view offers `R`: some listed
// worker's own daemon can do a bulk Replace. `R` calls each worker's daemon,
// not the orchestrator's, so the two can differ when the workers are on other
// hosts; when none can, `R` (unlisted) still says why.
func (m Model) bulkReplaceOffered() bool {
	seen := map[string]bool{}
	for _, w := range m.orchDetail.detail.GetWorkers() {
		hid := w.GetHostId()
		if seen[hid] {
			continue
		}
		seen[hid] = true
		entry, ok := m.entryForDaemonHostOrActive(hid)
		if !ok {
			continue
		}
		if od, err := m.connectedDaemon(entry); err == nil && od.HasCapability(capReplaceDetached) {
			return true
		}
	}
	return false
}

// capReplaceDetached is the DaemonInfo capability that advertises the bulk
// Replace RPC (grpc.CapabilityReplaceDetached).
const capReplaceDetached = "replace-detached"

// replaceBody is the confirm's lines: the workers, what happens, and those
// whose daemon can't do it or isn't connected.
func replaceBody(names, tooOld, unreachable []string) []string {
	body := []string{strings.Join(names, ", "), "Each is stopped and a fresh agent started.", "Workers with a run are left alone."}
	if len(tooOld) > 0 {
		body = append(body, "Not included (daemon predates bulk Replace): "+strings.Join(tooOld, ", "))
	}
	if len(unreachable) > 0 {
		body = append(body, "Not included (daemon not connected): "+strings.Join(unreachable, ", "))
	}
	return body
}

// replaceDetachedCmd calls every daemon at once, each on a timeout sized to
// its share, and gathers the outcomes in host order.
func replaceDetachedCmd(orch bulkReplaceFlight, targets []replaceTarget) tea.Cmd {
	return func() tea.Msg {
		type reply struct {
			out []*pb.ReplaceDetachedAgentResponse_Outcome
			err error
		}
		replies := make([]reply, len(targets))
		var wg sync.WaitGroup
		for i, t := range targets {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), swb.BulkReplaceTimeout(len(t.ids)))
				defer cancel()
				out, err := t.d.ReplaceDetachedAgents(ctx, t.ids)
				replies[i] = reply{out: out, err: err}
			}()
		}
		wg.Wait()
		msg := detachedReplacedMsg{orch: orch}
		for i, t := range targets {
			if r := replies[i]; r.err != nil {
				msg.errs = append(msg.errs, sanitizeLine(t.hostName, 24)+": "+sanitizeLine(r.err.Error(), 80))
			} else {
				msg.outcomes = append(msg.outcomes, r.out...)
			}
		}
		return msg
	}
}

// applyDetachedReplaced ends the bulk Replace in flight and puts its summary
// on the Workers view's line, reloading it, while that view still shows the
// orchestrator it was sent from; anywhere else the summary goes on the status
// line, named after its orchestrator.
func (m Model) applyDetachedReplaced(msg detachedReplacedMsg) (tea.Model, tea.Cmd) {
	m.bulkReplace = bulkReplaceFlight{}
	summary := replaceSummary(msg)
	if m.orchDetail.host != msg.orch.host || m.orchDetail.id != msg.orch.id {
		// An `R` refused here during the flight left its "replacing…" line on
		// this view; the flight is over, so it would now contradict the summary.
		if m.orchDetail.status == bulkReplaceRefusal(msg.orch) {
			m.orchDetail.status = ""
		}
		m.status = "bulk Replace on " + sanitizeLine(msg.orch.name, 32) + ": " + summary
		return m, nil
	}
	m.orchDetail.status = summary
	if m.screen != screenOrchDetail {
		m.status = summary
		return m, nil
	}
	return m, m.orchDetailLoadCmd()
}

// replaceSummary words a bulk Replace's outcomes: "replaced 3 · skipped 1
// (busy) · failed 1 (w-x: …)".
func replaceSummary(msg detachedReplacedMsg) string {
	replaced, deferred, skipped := 0, 0, 0
	var why, failed []string
	for _, o := range msg.outcomes {
		name := sanitizeLine(o.GetDisplayName(), 24)
		if name == "" {
			name = short(o.GetSandboxId())
		}
		switch o.GetResult() {
		case pb.ReplaceDetachedAgentResponse_RESULT_REPLACED:
			replaced++
			if o.GetError() != "" {
				deferred++ // stopped; the sandbox's bring-up starts the fresh agent
			}
		case pb.ReplaceDetachedAgentResponse_RESULT_ERROR:
			failed = append(failed, name+": "+sanitizeLine(o.GetError(), 60))
		default:
			skipped++
			why = append(why, name+": "+skipReason(o))
		}
	}
	parts := []string{fmt.Sprintf("replaced %d", replaced)}
	if deferred > 0 {
		parts[0] += fmt.Sprintf(" (%d awaiting a bring-up)", deferred)
	}
	if skipped > 0 {
		parts = append(parts, fmt.Sprintf("skipped %d (%s)", skipped, strings.Join(why, "; ")))
	}
	if len(failed) > 0 {
		parts = append(parts, fmt.Sprintf("failed %d (%s)", len(failed), strings.Join(failed, "; ")))
	}
	if len(msg.errs) > 0 {
		parts = append(parts, "not reached: "+strings.Join(msg.errs, "; "))
	}
	return strings.Join(parts, " · ")
}

// skipReason is a skipped outcome's short reason.
func skipReason(o *pb.ReplaceDetachedAgentResponse_Outcome) string {
	switch o.GetResult() {
	case pb.ReplaceDetachedAgentResponse_RESULT_SKIPPED_BUSY:
		return "busy"
	case pb.ReplaceDetachedAgentResponse_RESULT_SKIPPED_LIVE_SESSION:
		return "its agent is live"
	case pb.ReplaceDetachedAgentResponse_RESULT_SKIPPED_RUN:
		return "has a run"
	case pb.ReplaceDetachedAgentResponse_RESULT_SKIPPED_NOT_DETACHED:
		return "not detached"
	}
	return sanitizeLine(o.GetError(), 40)
}
