// Package switchboardproto exposes the generated gRPC contract (sub-package gen)
// plus small domain-type helpers shared by the daemon and the TUI client.
//
// Per the Repository Structure rule, this `libs` module imports no other
// switchboard category; only the generated protobuf types and the standard
// library are referenced here.
package switchboardproto

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
)

// SandboxStateLabel returns a short human label for a SandboxState, used by the
// TUI list and by log lines. Unknown values render as "unknown".
func SandboxStateLabel(s pb.SandboxState) string {
	switch s {
	case pb.SandboxState_SANDBOX_STATE_CREATING:
		return "creating"
	case pb.SandboxState_SANDBOX_STATE_RUNNING:
		return "running"
	case pb.SandboxState_SANDBOX_STATE_STOPPED:
		return "stopped"
	case pb.SandboxState_SANDBOX_STATE_DESTROYING:
		return "destroying"
	case pb.SandboxState_SANDBOX_STATE_ERROR:
		return "error"
	default:
		return "unknown"
	}
}

// AgentStatusLabel returns a short human label for an AgentStatus.
func AgentStatusLabel(s pb.AgentStatus) string {
	switch s {
	case pb.AgentStatus_AGENT_STATUS_IDLE:
		return "idle"
	case pb.AgentStatus_AGENT_STATUS_WORKING:
		return "working"
	case pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT:
		return "needs-input"
	case pb.AgentStatus_AGENT_STATUS_STARTING:
		return "starting"
	case pb.AgentStatus_AGENT_STATUS_EXITED:
		return "exited"
	case pb.AgentStatus_AGENT_STATUS_WAITING:
		return "waiting"
	default:
		return "unknown"
	}
}

// --- SWI-17: action sequence labels ---

// ModelChoiceLabel returns the model family a ModelChoice names, as Claude Code
// reads it back ("Set model to Opus …", research R1); RunStep.expect carries
// it for a MODEL step.
func ModelChoiceLabel(m pb.ModelChoice) string {
	switch m {
	case pb.ModelChoice_MODEL_CHOICE_OPUS:
		return "Opus"
	case pb.ModelChoice_MODEL_CHOICE_FABLE:
		return "Fable"
	case pb.ModelChoice_MODEL_CHOICE_SONNET:
		return "Sonnet"
	case pb.ModelChoice_MODEL_CHOICE_HAIKU:
		return "Haiku"
	default:
		return "unknown"
	}
}

// EffortChoiceLabel returns the effort level an EffortChoice names, as typed
// after `/effort` and read back (research R1); RunStep.expect carries it for an
// EFFORT step.
func EffortChoiceLabel(e pb.EffortChoice) string {
	switch e {
	case pb.EffortChoice_EFFORT_CHOICE_LOW:
		return "low"
	case pb.EffortChoice_EFFORT_CHOICE_MEDIUM:
		return "medium"
	case pb.EffortChoice_EFFORT_CHOICE_HIGH:
		return "high"
	case pb.EffortChoice_EFFORT_CHOICE_XHIGH:
		return "xhigh"
	case pb.EffortChoice_EFFORT_CHOICE_MAX:
		return "max"
	case pb.EffortChoice_EFFORT_CHOICE_AUTO:
		return "auto"
	default:
		return "unknown"
	}
}

// StepRoleLabel returns a short human label for a StepRole.
func StepRoleLabel(r pb.StepRole) string {
	switch r {
	case pb.StepRole_STEP_ROLE_SETUP:
		return "setup"
	case pb.StepRole_STEP_ROLE_ACTION:
		return "action"
	case pb.StepRole_STEP_ROLE_CLEANUP:
		return "cleanup"
	default:
		return "unknown"
	}
}

// StepKindLabel returns a short human label for a StepKind; the built-ins keep
// the names the action form shows (Model, Effort, Clear).
func StepKindLabel(k pb.StepKind) string {
	switch k {
	case pb.StepKind_STEP_KIND_MODEL:
		return "Model"
	case pb.StepKind_STEP_KIND_EFFORT:
		return "Effort"
	case pb.StepKind_STEP_KIND_CLEAR:
		return "Clear"
	case pb.StepKind_STEP_KIND_CUSTOM:
		return "custom prompt"
	case pb.StepKind_STEP_KIND_ACTION_PROMPT:
		return "action prompt"
	default:
		return "unknown"
	}
}

// StepStatusLabel returns a short human label for a StepStatus.
func StepStatusLabel(s pb.StepStatus) string {
	switch s {
	case pb.StepStatus_STEP_STATUS_PENDING:
		return "pending"
	case pb.StepStatus_STEP_STATUS_SENDING:
		return "sending"
	case pb.StepStatus_STEP_STATUS_SENT:
		return "sent"
	case pb.StepStatus_STEP_STATUS_TURN:
		return "turn"
	case pb.StepStatus_STEP_STATUS_HALTED:
		return "halted"
	case pb.StepStatus_STEP_STATUS_AWAIT_CLOSE:
		return "awaiting close"
	case pb.StepStatus_STEP_STATUS_DONE:
		return "done"
	default:
		return "unknown"
	}
}

// StepObservedLabel returns a short human label for a StepObserved.
func StepObservedLabel(o pb.StepObserved) string {
	switch o {
	case pb.StepObserved_STEP_OBSERVED_MODEL_TURN:
		return "model turn"
	case pb.StepObserved_STEP_OBSERVED_MODEL_TURN_INPUT_ONLY:
		return "model turn (input only)"
	case pb.StepObserved_STEP_OBSERVED_AGENT_LOCAL:
		return "agent-local"
	default:
		return "unknown"
	}
}

// WorkerHoldLabel returns a short human label for a WorkerHold, as the sandbox
// rows phrase it (contracts/jobs-ui.md).
func WorkerHoldLabel(h pb.WorkerHold) string {
	switch h {
	case pb.WorkerHold_WORKER_HOLD_NONE:
		return "none"
	case pb.WorkerHold_WORKER_HOLD_CLEANING_UP:
		return "cleaning up"
	case pb.WorkerHold_WORKER_HOLD_NEEDS_INPUT_FREEING:
		return "needs input (freeing)"
	case pb.WorkerHold_WORKER_HOLD_NEEDS_DEVELOPER:
		return "needing the developer"
	default:
		return "unknown"
	}
}

// StepOutcomeLabel returns a short human label for a StepOutcome.
func StepOutcomeLabel(o pb.StepOutcome) string {
	switch o {
	case pb.StepOutcome_STEP_OUTCOME_MODEL_TURN:
		return "model turn"
	case pb.StepOutcome_STEP_OUTCOME_MODEL_TURN_INPUT_ONLY:
		return "model turn (input only)"
	case pb.StepOutcome_STEP_OUTCOME_AGENT_LOCAL:
		return "agent-local"
	case pb.StepOutcome_STEP_OUTCOME_NOT_ACCEPTED:
		return "not accepted"
	case pb.StepOutcome_STEP_OUTCOME_UNCONFIRMED:
		return "unconfirmed"
	default:
		return "unknown"
	}
}

// StepResolutionLabel returns a short human label for a StepResolution.
func StepResolutionLabel(r pb.StepResolution) string {
	switch r {
	case pb.StepResolution_STEP_RESOLUTION_RETRY:
		return "retry"
	case pb.StepResolution_STEP_RESOLUTION_SKIP:
		return "skip"
	case pb.StepResolution_STEP_RESOLUTION_FAIL:
		return "fail"
	default:
		return "unknown"
	}
}

// AgentCheckStateLabel returns a short human label for an AgentCheck.State.
func AgentCheckStateLabel(s pb.AgentCheck_State) string {
	switch s {
	case pb.AgentCheck_STATE_CLEAR:
		return "clear"
	case pb.AgentCheck_STATE_UNKNOWN:
		return "checking"
	case pb.AgentCheck_STATE_DETACHED:
		return "detached"
	case pb.AgentCheck_STATE_CHECK_FAILED:
		return "check failed"
	default:
		return "unknown"
	}
}

// SeedingModeFromString maps the human seeding-mode tokens used in client TOML
// ("duplicate"/"clone") to the proto enum. Defaults to DUPLICATE (FR-009).
func SeedingModeFromString(s string) pb.SeedingMode {
	if s == "clone" {
		return pb.SeedingMode_SEEDING_MODE_CLONE
	}
	return pb.SeedingMode_SEEDING_MODE_DUPLICATE
}

// SeedingModeString is the inverse of SeedingModeFromString.
func SeedingModeString(m pb.SeedingMode) string {
	if m == pb.SeedingMode_SEEDING_MODE_CLONE {
		return "clone"
	}
	return "duplicate"
}

// EncodeOptionValue JSON-encodes a kit-option value for transport in
// ConfigSnapshot.kit_options (the contract carries each value as a JSON-encoded
// scalar/list so option fidelity is preserved across the wire — FR-014).
func EncodeOptionValue(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// DecodeOptionValue parses a JSON-encoded kit-option value back into a Go value.
func DecodeOptionValue(s string) (any, error) {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return nil, err
	}
	return v, nil
}

// --- SWI-25 A6: detached-agent notes ---

// DetachedDetail is the detail every detached-agent note carries after its
// fixed prefix (SWI-25 A6): the agent's last known state, when it was last
// seen, and its live process count when known, e.g. " (last: working, 3m ago,
// 4 procs)". The time is relative to now ("3m ago") for a note rendered live,
// or StampedAt's dated, zoned clock time when now is zero, for one that is
// persisted or emitted once (a notification, a run's halt note). Only a
// DETACHED check has a detail.
func DetachedDetail(check *pb.AgentCheck, now time.Time) string {
	if check.GetState() != pb.AgentCheck_STATE_DETACHED {
		return ""
	}
	parts := []string{"last: " + LastStateLabel(check.GetLastStatus())}
	if ts := check.GetLastSeenAt(); ts != nil {
		if now.IsZero() {
			parts = append(parts, StampedAt(ts.AsTime()))
		} else {
			parts = append(parts, SeenAt(ts.AsTime(), now))
		}
	}
	switch n := check.GetProcesses(); {
	case n == 1:
		parts = append(parts, "1 proc")
	case n > 1:
		parts = append(parts, fmt.Sprintf("%d procs", n))
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// sameDay reports whether a and b fall on the same calendar day (local).
func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Local().Date()
	return ay == by && am == bm && ad == bd
}

// LastStateLabel words an agent's last known status for a detached-agent note
// ("working", "waiting for input", "idle", "unknown state").
func LastStateLabel(s pb.AgentStatus) string {
	switch s {
	case pb.AgentStatus_AGENT_STATUS_WORKING:
		return "working"
	case pb.AgentStatus_AGENT_STATUS_NEEDS_INPUT:
		return "waiting for input"
	case pb.AgentStatus_AGENT_STATUS_IDLE:
		return "idle"
	case pb.AgentStatus_AGENT_STATUS_WAITING:
		return "waiting"
	case pb.AgentStatus_AGENT_STATUS_STARTING:
		return "starting"
	default:
		return "unknown state"
	}
}

// StampedAt is when an agent was last seen, for a note whose text is frozen
// when it is built (a notification, a run's halt or hold note): always dated
// and with the zone, "Dec 2 10:42 UTC", since the daemon that builds it may
// run in another zone than the TUI that shows it, and the note may be read on
// another day (a replayed notification).
func StampedAt(t time.Time) string { return t.Local().Format("Jan 2 15:04 MST") }

// SeenAt is when an agent was last seen: the clock time (local) when now is
// zero, with the date unless it is today's; otherwise relative to now within a
// day and the date beyond it.
func SeenAt(t, now time.Time) string {
	if now.IsZero() {
		if !sameDay(t.Local(), time.Now()) {
			return t.Local().Format("Jan 2 15:04")
		}
		return t.Local().Format("15:04")
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return t.Local().Format("Jan 2 15:04")
}

// --- SWI-25 A3: the check-failed note ---

// checkFailedPrefix opens the note of a sandbox that can't be checked for a
// detached agent (AgentCheck CHECK_FAILED).
const checkFailedPrefix = "can't check for a detached agent"

// CheckFailedNote is the note the owning daemon overlays on a worker run's
// step_note, and the body of its notification and the sandbox row's note, while
// the sandbox's detached-agent check keeps failing: the prefix and the last
// probe error.
func CheckFailedNote(err string) string { return checkFailedPrefix + ": " + err }

// IsCheckFailedNote reports a CheckFailedNote: the orchestrator mirrors such a
// note into its run and never pushes its own over it (the daemon restores the
// earlier note itself once the check clears).
func IsCheckFailedNote(note string) bool { return strings.HasPrefix(note, checkFailedPrefix) }

// --- SWI-25 A1: the bulk Replace's shape, shared by the daemon and the TUI ---

// BulkReplaceConcurrency is how many detached agents a daemon's bulk Replace
// (ReplaceDetachedAgent) stops at a time, and BulkReplaceReapBound how long one
// stop may take (the daemon's orphanKillWait + orphanProbeTimeout: TERM, a wait,
// KILL, after a probe). The TUI sizes its deadline from both.
const (
	BulkReplaceConcurrency = 4
	BulkReplaceReapBound   = 15 * time.Second
)

// BulkReplaceTimeout is how long a client gives a daemon to replace n agents:
// the usual allowance plus the rounds of reaps.
func BulkReplaceTimeout(n int) time.Duration {
	rounds := (n + BulkReplaceConcurrency - 1) / BulkReplaceConcurrency
	return 60*time.Second + time.Duration(rounds)*BulkReplaceReapBound
}
