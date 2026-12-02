package ui

import (
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
)

// The start-up "agents detached" notice (SWI-25 A2). After a daemon restart
// that finds several detached agents, their daemon raises one host-level
// AGENTS_DETACHED_AT_START notification listing them with their orchestrators,
// instead of one AGENT_DETACHED each. It has no sandbox row of its own: enter
// on it opens the orchestrator's Workers view, where each worker's row carries
// its note and `R` replaces every idle detached one. When the workers span
// several orchestrators, or plain sandboxes (no orchestrator) are among them,
// a picker comes first, its last choice the sandbox list for the plain ones;
// plain sandboxes alone go straight to the list.

// detachedPickState is the orchestrator picker enter opens on such a notice.
type detachedPickState struct {
	n       *pb.NotificationEvent
	choices []detachedOrch
	cursor  int
}

// detachedOrch is one orchestrator a notice's workers belong to, or (plain)
// the notice's sandboxes that no orchestrator controls.
type detachedOrch struct {
	id, name, hostID string
	count            int // its affected workers (plain: sandboxes)
	// plain is the sandbox-list choice: first is the sandbox it selects.
	plain bool
	first string
}

// isHostNotice reports a notification with no sandbox row of its own.
func isHostNotice(n *pb.NotificationEvent) bool {
	return n.GetKind() == pb.NotificationKind_NOTIFICATION_KIND_AGENTS_DETACHED_AT_START
}

// detachedOrchestrators lists the notice's orchestrators, in order of first
// appearance, each with how many of the affected workers it controls.
func detachedOrchestrators(n *pb.NotificationEvent) []detachedOrch {
	var out []detachedOrch
	for _, a := range n.GetAffected() {
		if a.GetOrchestratorId() == "" {
			continue
		}
		found := false
		for i := range out {
			if out[i].id == a.GetOrchestratorId() && out[i].hostID == a.GetOrchestratorHostId() {
				out[i].count++
				if out[i].name == "" {
					out[i].name = a.GetOrchestratorName() // a controller's name is last-known: any entry's will do
				}
				found = true
				break
			}
		}
		if !found {
			out = append(out, detachedOrch{id: a.GetOrchestratorId(), name: a.GetOrchestratorName(), hostID: a.GetOrchestratorHostId(), count: 1})
		}
	}
	for i := range out {
		if out[i].name == "" {
			out[i].name = short(out[i].id)
		}
	}
	return out
}

// plainDetached is the notice's sandbox-list choice: its sandboxes that no
// orchestrator controls (ok false when there are none).
func plainDetached(n *pb.NotificationEvent) (detachedOrch, bool) {
	c := detachedOrch{plain: true, name: "sandbox list"}
	for _, a := range n.GetAffected() {
		if a.GetOrchestratorId() != "" {
			continue
		}
		if c.count == 0 {
			c.first = a.GetSandboxId()
		}
		c.count++
	}
	return c, c.count > 0
}

// reviewDetached is enter on the notice: the Workers view of the one
// orchestrator, the list on the first sandbox when none of the affected is a
// worker, or a picker over the orchestrators and, when plain sandboxes are
// among them, the list (whose rows carry their notes: `R` covers workers only,
// so they'd be unreachable from the Workers view).
func (m Model) reviewDetached(n *pb.NotificationEvent) (tea.Model, tea.Cmd) {
	choices := detachedOrchestrators(n)
	plain, hasPlain := plainDetached(n)
	switch {
	case len(choices) == 0:
		return m.openDetachedList(plain)
	case len(choices) == 1 && !hasPlain:
		return m.openDetachedWorkers(choices[0])
	}
	if hasPlain {
		choices = append(choices, plain)
	}
	m.detachedPick = detachedPickState{n: n, choices: choices}
	m.screen = screenDetachedPick
	return m, nil
}

// openDetachedList opens the sandbox list on the first plain sandbox.
func (m Model) openDetachedList(c detachedOrch) (tea.Model, tea.Cmd) {
	if c.first != "" {
		selectByID(&m.list, c.first)
	}
	m.screen = screenList
	return m, nil
}

// openDetachedChoice opens a picker choice.
func (m Model) openDetachedChoice(c detachedOrch) (tea.Model, tea.Cmd) {
	if c.plain {
		return m.openDetachedList(c)
	}
	return m.openDetachedWorkers(c)
}

// openDetachedWorkers opens an orchestrator's detail on its Workers view. The
// notice names the orchestrator's daemon by host id; the detail needs the TUI
// host entry that is connected to it.
func (m Model) openDetachedWorkers(o detachedOrch) (tea.Model, tea.Cmd) {
	entry, ok := m.entryForDaemonHostOrActive(o.hostID)
	if !ok {
		m.status = "orchestrator " + sanitizeLine(o.name, 0) + "'s daemon is not connected"
		m.screen = screenNotifications
		return m, nil
	}
	m.orchDetail.view = viewWorkers
	row := orchRow{host: entry, hostName: m.hostDisplayName(entry), reachable: true,
		summary: &pb.OrchestratorSummary{Orchestrator: &pb.Orchestrator{Id: o.id, Name: o.name, HostId: o.hostID}}}
	return m.enterOrchDetail(row)
}

func (m Model) detachedPickHelp() helpBindings {
	return helpBindings{hkey("↑/↓", "move"), hkey("enter", "open"), hkey("esc", "back")}
}

func (m Model) updateDetachedPickKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := &m.detachedPick
	switch msg.String() {
	case "esc", "q":
		m.screen = screenNotifications
		return m, nil
	case "up", "k":
		if p.cursor > 0 {
			p.cursor--
		}
	case "down", "j":
		if p.cursor < len(p.choices)-1 {
			p.cursor++
		}
	case "enter":
		if len(p.choices) == 0 {
			return m, nil
		}
		return m.openDetachedChoice(p.choices[p.cursor])
	}
	return m, nil
}

// detachedPickModal lists the notice's orchestrators with their worker counts,
// and the sandbox list with its count of plain sandboxes.
func (m Model) detachedPickModal() string {
	p := m.detachedPick
	lead := "Their workers span several orchestrators. Review which?"
	if n := len(p.choices); n > 0 && p.choices[n-1].plain {
		lead = "Some are workers, some plain sandboxes. Review which?"
	}
	rows := []string{sectionStyle.Render(sanitizeLine(p.n.GetMessage(), 60)), dimStyle.Render(lead), ""}
	for i, o := range p.choices {
		count := plural(o.count, "worker", "workers")
		if o.plain {
			count = plural(o.count, "sandbox", "sandboxes")
		}
		label := fitCol(sanitizeLine(o.name, 24), 24) + dimStyle.Render("  "+count)
		if i == p.cursor {
			rows = append(rows, cursorBarStyle.Render("> ")+selectedStyle.Render(label))
		} else {
			rows = append(rows, "  "+label)
		}
	}
	rows = append(rows, "", helpStyle.Render("↑/↓ move · enter open · esc back"))
	return modalStyle.Width(m.modalInnerWidth()).Render(lipgloss.JoinVertical(lipgloss.Left, rows...))
}
