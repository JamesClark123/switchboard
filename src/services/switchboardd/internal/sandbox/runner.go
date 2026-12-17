package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
)

// LaunchSpec is the runner-level description of a sandbox to start.
type LaunchSpec struct {
	SandboxID     string            // uuid registry key (cross-host identity)
	Name          string            // per-host-unique human name => sbx --name
	WorkspacePath string            // controlled-folder copy to seed from
	KitOptions    map[string]string // JSON-encoded option values (FR-014)
	SeedingMode   pb.SeedingMode
	Sources       []*pb.SourceRef
	// KitSources are agent-kit sources rendered as one `--kit <src>` each
	// (feature 004, FR-032): a materialized local path, a .zip, a git+URL, or an
	// OCI ref. Only honoured at creation — sbx rejects `--kit` against an existing
	// sandbox; use AddKit for that.
	KitSources []string
	// StaticMcp pre-loads these registered MCP servers as the sandbox's fixed
	// static set (`--static-mcp a,b`; feature 008 exclusive attach mode, FR-100).
	// Only honoured at creation; the runtime pins the set for the sandbox's life.
	StaticMcp []string
}

// Runner abstracts the host sandbox CLI (`sbx`). The daemon shells out to it; the
// interface lets tests substitute a fake. NOTE (research R6): the exact `sbx`
// subcommand surface is unverified in this environment — the method bodies below
// encode the assumed mapping and MUST be reconciled against a real `sbx`.
type Runner interface {
	// Launch seeds and starts a sandbox from spec.WorkspacePath, returning the
	// underlying container handle (container_ref) used for re-adoption.
	Launch(ctx context.Context, spec LaunchSpec, log func(string)) (string, error)
	Stop(ctx context.Context, containerRef string) error
	Start(ctx context.Context, containerRef string) error // resume a stopped sandbox in place
	Destroy(ctx context.Context, containerRef string) error
	// AddKit attaches a kit to an existing sandbox (`sbx kit add`). sbx restarts
	// the sandbox to apply it, preserving VM state.
	AddKit(ctx context.Context, containerRef, kitSource string, log func(string)) error
	// ValidateKit checks a materialized kit directory (`sbx kit validate`),
	// returning sbx's diagnostics verbatim when it rejects the kit.
	ValidateKit(ctx context.Context, kitDir string) (string, error)
	// ListStatuses reads the runtime's sandbox listing once and returns each
	// sandbox's lower-cased status keyed by both its name and its id
	// (reconciliation). An error means the runtime could not be read, which is
	// never the same answer as "not running" (SWI-13).
	ListStatuses(ctx context.Context) (map[string]string, error)
	// CloneRepo uses the sandbox tooling's clone option to seed dest from a repo.
	CloneRepo(ctx context.Context, repo, dest string, log func(string)) error
	// PublishPort exposes sandboxPort inside containerRef as hostPort on the daemon
	// host's LOOPBACK interface (feature 006, research R2).
	PublishPort(ctx context.Context, containerRef string, hostPort, sandboxPort uint32) error
	// UnpublishPort reverses PublishPort with the identical triple.
	UnpublishPort(ctx context.Context, containerRef string, hostPort, sandboxPort uint32) error
	// Exec BUILDS (does not start) a command that runs argv inside containerRef.
	// Returning the *exec.Cmd lets the caller wire pipes and a process group for a
	// long-running service, or just call CombinedOutput for a one-shot probe.
	Exec(ctx context.Context, containerRef string, argv []string) *exec.Cmd
	// LoadMcp attaches an already-registered MCP server to a created sandbox
	// (`sbx mcp load <name> --sandbox <ref>`; feature 008 additive attach mode).
	LoadMcp(ctx context.Context, containerRef, name string, log func(string)) error
	// UnloadMcp detaches a loaded MCP server from a sandbox (`sbx mcp unload
	// <name> --sandbox <ref>`, SWI-3); the server stays registered on the host.
	UnloadMcp(ctx context.Context, containerRef, name string, log func(string)) error
}

// SbxRunner is the production Runner that shells out to the host `sbx` binary.
type SbxRunner struct {
	Bin string // e.g. "sbx"

	// warnedEntries dedupes warnEntryOnce by sandbox key and decode error, so
	// a listing read every few seconds cannot flood the log (SWI-35).
	warnedEntries sync.Map
}

// flags renders kit options as deterministic `--key value` args.
func flags(opts map[string]string) []string {
	keys := make([]string, 0, len(opts))
	for k := range opts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		v := strings.Trim(opts[k], `"`)
		out = append(out, "--"+k, v)
	}
	return out
}

// kitFlags renders each kit source as a repeated `--kit <src>` pair, in the order
// given: sbx composes stacked kits, and the author's order is meaningful.
func kitFlags(sources []string) []string {
	out := make([]string, 0, len(sources)*2)
	for _, s := range sources {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, "--kit", s)
		}
	}
	return out
}

func (r *SbxRunner) run(ctx context.Context, log func(string), args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, r.Bin, args...).CombinedOutput()
	return r.result(out, err, log, args)
}

// heldCallWaitDelay bounds an `sbx mcp` call's pipes once its context has ended
// or `sbx` has exited, for a descendant the group kill didn't reach.
const heldCallWaitDelay = 2 * time.Second

// runHeld is run for a call made under the runtime lock (HoldRuntimeRead), which
// a lifecycle operation cancels and then waits for: `sbx` gets its own process
// group, the cancel kills the group, and nothing it left holding the output can
// keep the call alive past heldCallWaitDelay (SWI-26). An `sbx` that exited 0 has
// succeeded, whatever it left behind, even if the context ends during that wait:
// Cancel returns nil, so a cancel before the exit is reported as the context's
// error or an ExitError, and ErrWaitDelay only ever means exit 0.
func (r *SbxRunner) runHeld(ctx context.Context, log func(string), args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, r.Bin, args...)
	setPgid(cmd)
	cmd.Cancel = func() error { killPgid(cmd); return nil }
	cmd.WaitDelay = heldCallWaitDelay
	out, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return r.result(out, err, log, args)
}

// result streams a finished call's output to log and folds a failure's tail into
// its error.
func (r *SbxRunner) result(out []byte, err error, log func(string), args []string) (string, error) {
	if log != nil && len(out) > 0 {
		for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
			log(line)
		}
	}
	if err != nil {
		// sbx explains a failure in its output (a kit install command's stderr, a
		// rejected flag), not in the exit status — carry the tail so a client that
		// did not keep the streamed lines can still show why.
		return "", fmt.Errorf("%s %s: %w%s", r.Bin, strings.Join(args, " "), err, outputTail(out))
	}
	return strings.TrimSpace(string(out)), nil
}

// errTailLines/errTailRunes bound how much of a failed command's output is folded
// into its error: enough to name the cause, small enough for a one-line status bar.
const (
	errTailLines = 5
	errTailRunes = 400
)

// outputTail renders the last few non-empty lines of out as a ": a | b | c"
// suffix (newlines collapsed, since status lines are single-line), or "" when
// there is no output to show.
func outputTail(out []byte) string {
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > errTailLines {
		lines = lines[len(lines)-errTailLines:]
	}
	tail := strings.Join(lines, " | ")
	if r := []rune(tail); len(r) > errTailRunes {
		tail = "…" + string(r[len(r)-errTailRunes:])
	}
	return ": " + tail
}

// Launch maps to `sbx create --name <id> claude <workspace> [kit flags]`.
//
// The container handle we return (and later pass to stop/start/rm) is the
// --name we assigned, NOT anything scraped from stdout: `sbx create` prints a
// human-readable banner (image-pull layers, "Created sandbox …", connect hint),
// so capturing its output as the handle would feed that whole blob back into
// `sbx stop <handle>` and fail. sbx addresses sandboxes by name.
func (r *SbxRunner) Launch(ctx context.Context, spec LaunchSpec, log func(string)) (string, error) {
	// The sandbox is named by the human name (unique per host); the uuid stays the
	// registry key. Fall back to the id only if no name was resolved.
	name := spec.Name
	if name == "" {
		name = spec.SandboxID
	}
	// for now we default to the claude runner. We need to support specifying different runners in the future
	args := []string{"create", "--name", name, "claude", spec.WorkspacePath}
	args = append(args, flags(spec.KitOptions)...)
	args = append(args, kitFlags(spec.KitSources)...)
	if len(spec.StaticMcp) > 0 {
		args = append(args, "--static-mcp", strings.Join(spec.StaticMcp, ","))
	}
	if log != nil {
		log(fmt.Sprintf("launching sandbox %s with args: %v", name, args))
	}
	if _, err := r.run(ctx, log, args...); err != nil {
		return "", err
	}
	return name, nil
}

// AllowNetwork adds dest (a "host:port", e.g. "localhost:8765") to the host's sbx
// network-policy allow-list so sandboxes may reach it. Maps to
// `sbx policy allow network <dest>`.
//
// The daemon's agent-hook / escape-hatch callback server listens on this port;
// sandboxes reach it at host.docker.internal:<port>, which sbx's policy matches
// as localhost:<port>. Without this allow the default deny-by-default policy
// blocks the wrapper's POST (feature 003 hooks and feature 005 escape hatch
// both depend on it). The setting is host-global and idempotent per sbx's docs,
// so it is safe (and cheap) to re-apply on every daemon start.
//
// NOTE (research R6): `sbx` is not installed in the dev environment, so this argv
// is documentation-derived (CLAUDE.md network section) and pinned by a test; it
// is a call-site to reconcile against a real `sbx` if the policy surface moves.
func (r *SbxRunner) AllowNetwork(ctx context.Context, dest string) error {
	_, err := r.run(ctx, nil, "policy", "allow", "network", dest)
	return err
}

func (r *SbxRunner) Stop(ctx context.Context, ref string) error {
	_, err := r.run(ctx, nil, "stop", ref)
	return err
}

// Start resumes a stopped sandbox in place by running a no-op command inside
// it: `sbx exec <ref> true`.
//
// Reconciled on a real host (sbx 0.47, 2026-10-12): there is NO `sbx start`
// (`error: sbx: unknown command: sbx start`), and before this change bringUp
// always fell through to destroy + relaunch, losing installed packages and agent
// history on every restart. `sbx exec` on a stopped sandbox prints `Sandbox <N>
// started successfully` and runs the command, which is exactly the resume the
// daemon wants — the agent itself is started afterwards under the daemon's own
// PTY (agent.PTYFactory), so unlike `sbx run -d --name <N>` this leaves no
// detached second agent behind. Failure (no such sandbox) still routes bringUp
// to its relaunch fallback.
func (r *SbxRunner) Start(ctx context.Context, ref string) error {
	_, err := r.run(ctx, nil, "exec", ref, "true")
	return err
}

func (r *SbxRunner) Destroy(ctx context.Context, ref string) error {
	_, err := r.run(ctx, nil, "rm", ref, "--force")
	return err
}

// statusUnparseable prefixes the status recorded for a listing entry whose own
// decode failed but whose name could still be read (SWI-35); the decode error
// follows it, so a probe that fails on it can say why (unparseableCause).
// listedState does not recognise it, so the sandbox reads as unknown: reconcile
// leaves the record as it is and a detached-agent probe fails for that sandbox
// alone. Leaving the entry out instead would read the sandbox as STOPPED
// (absent from a successful listing), which SWI-13 forbids for "couldn't tell".
const statusUnparseable = "unparseable: "

// unparseableCause reports whether a listed status is the statusUnparseable
// sentinel rather than a word sbx printed, and returns the decode error it
// carries.
func unparseableCause(status string) (cause string, ok bool) {
	return strings.CutPrefix(status, statusUnparseable)
}

// ListStatuses runs `sbx ls --json` once and returns every listed sandbox's
// lower-cased status keyed by both its name and its id.
//
// sbx has no `status` subcommand (verified against sbx v0.33.0: `sbx status
// <ref>` exits non-zero with usage text), so reconciliation must read the list.
//
// Two shapes exist, both accepted. sbx 0.47 (confirmed on a real host,
// 2026-10-12) wraps the list in an object: `{"sandboxes":[{"name","id","agent",
// "status":"running"|"stopped","last_used_at","workspaces":[…],"created_at",
// optional "workspace_missing":true}]}`. sbx v0.50.1 (confirmed 2026-12-11,
// SWI-35) prints the same entries as a top-level array `[{…},…]` with no
// wrapper. The three fields read here are unchanged in both; the rest are
// ignored. Top-level `null`, `[]` and `"sandboxes":null` all mean an empty
// listing (a Go CLI encodes an empty list as null).
//
// A failed or unparseable listing is returned as an error, never as an empty
// listing: callers must keep the last-known state rather than read "couldn't
// tell" as "stopped" (SWI-13). A sandbox absent from a successful listing is a
// real answer — it is not running. One entry that fails to decode fails only
// that sandbox — its keys carry statusUnparseable and the entry is logged once
// — unless its name cannot be read, in which case the whole listing is an
// error. Records are matched by name (sbxRefs: the display name, or for an old
// record the switchboard id the container was named by; never sbx's own id),
// so an entry without a readable name cannot be attributed, and a listing
// without it would read that sandbox as stopped. The same holds for an entry
// that decodes but has no name (sbx renaming the field, say).
func (r *SbxRunner) ListStatuses(ctx context.Context) (map[string]string, error) {
	// stdout only: a notice sbx prints on stderr (an available update, say) must
	// not turn a good listing into unparseable output.
	cmd := exec.CommandContext(ctx, r.Bin, "ls", "--json")
	// A helper sbx leaves holding stdout must not outlive the context's cancel.
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		var stderr []byte
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			stderr = ee.Stderr
		}
		return nil, fmt.Errorf("%s ls --json: %w%s", r.Bin, err, outputTail(stderr))
	}
	entries, err := sbxListEntries(out)
	if err != nil {
		return nil, fmt.Errorf("parse %s ls --json: %w", r.Bin, err)
	}
	statuses := map[string]string{}
	for _, raw := range entries {
		var s struct {
			Name   string `json:"name"`
			ID     string `json:"id"`
			Status string `json:"status"`
		}
		decodeErr := json.Unmarshal(raw, &s)
		if decodeErr != nil {
			// A future sbx may change one entry (a field's type, say): that
			// fails this sandbox alone, as long as its name is readable.
			s.Name, s.ID = entryKeys(raw)
		}
		if s.Name == "" {
			return nil, fmt.Errorf("parse %s ls --json: entry with no readable name: %s", r.Bin, trimEntry(raw))
		}
		var status string
		if decodeErr != nil {
			status = statusUnparseable + decodeErr.Error()
			r.warnEntryOnce(s.Name, s.ID, decodeErr, raw)
		} else {
			status = strings.ToLower(strings.TrimSpace(s.Status))
		}
		for _, key := range []string{s.Name, s.ID} {
			if key != "" {
				statuses[key] = status
			}
		}
	}
	return statuses, nil
}

// sbxListEntries returns the raw entries of an `sbx ls --json` listing in
// either shape: the v0.50+ top-level array, or the legacy `{"sandboxes":[…]}`
// object. Anything else — empty output, non-JSON, an object without a
// "sandboxes" key — is an error, never an empty listing (SWI-13).
func sbxListEntries(out []byte) ([]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil, errors.New("empty output")
	}
	var entries []json.RawMessage
	if trimmed[0] == '{' {
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &doc); err != nil {
			return nil, err
		}
		raw, ok := doc["sandboxes"]
		if !ok {
			return nil, errors.New(`no "sandboxes" list`)
		}
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, err
		}
		return entries, nil
	}
	// v0.50+: a top-level array, or `null` for an empty listing. Anything else
	// fails to unmarshal into a list and is returned as the error.
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// entryKeys pulls whatever "name"/"id" strings an entry that failed to decode
// as a whole still carries; a field that is absent or not a string reads "".
// The id is recorded alongside the name, but only the name makes the entry
// attributable (ListStatuses).
func entryKeys(raw json.RawMessage) (name, id string) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return "", ""
	}
	_ = json.Unmarshal(fields["name"], &name)
	_ = json.Unmarshal(fields["id"], &id)
	return name, id
}

// entryTailRunes bounds how much of a bad listing entry is logged or folded
// into an error: enough to show what changed, small enough for one log line.
const entryTailRunes = 200

// trimEntry renders a raw listing entry for a log line or error: whitespace
// collapsed, cut to entryTailRunes.
func trimEntry(raw json.RawMessage) string {
	s := strings.Join(strings.Fields(string(raw)), " ")
	if runes := []rune(s); len(runes) > entryTailRunes {
		s = string(runes[:entryTailRunes]) + "…"
	}
	return s
}

// warnEntryOnce logs an unreadable listing entry. Listings run every few
// seconds (reconcile, probes) and an entry's volatile fields (last_used_at,
// say) change between them, so the dedupe keys on the sandbox and the decode
// error rather than the entry text: each cause is logged once per sandbox per
// process — like Manager.warnUnknownStatus — keeping a future format change
// visible in the daemon log without flooding it.
func (r *SbxRunner) warnEntryOnce(name, id string, err error, raw json.RawMessage) {
	key := name + "\x00" + id + "\x00" + err.Error()
	if _, seen := r.warnedEntries.LoadOrStore(key, true); seen {
		return
	}
	log.Printf("[warn] %s ls --json: unreadable entry, sandbox left unknown (logged once per sandbox and error): %v: %s", r.Bin, err, trimEntry(raw))
}

func (r *SbxRunner) CloneRepo(ctx context.Context, repo, dest string, log func(string)) error {
	_, err := r.run(ctx, log, "clone", repo, dest)
	return err
}

// portSpec renders the publish/unpublish triple `127.0.0.1:<host>:<sandbox>/tcp`.
//
// The host IP is pinned to loopback deliberately. `sbx ports --publish` takes
// `[[HOST_IP:]HOST_PORT:]SANDBOX_PORT[/PROTOCOL]`, and omitting the host IP binds
// every interface — which would put a forwarded sandbox service on the LAN. Feature
// 006 exposes services to the developer, not to their network, so the segment is
// always written out (spec Assumptions; research R2).
func portSpec(hostPort, sandboxPort uint32) string {
	return fmt.Sprintf("127.0.0.1:%d:%d/tcp", hostPort, sandboxPort)
}

// PublishPort maps to `sbx ports <ref> --publish 127.0.0.1:<host>:<sandbox>/tcp`
// (feature 006, FR-050).
//
// NOTE (research R2/R6): `sbx` is not installed in the dev environment, so this
// argv is documentation-derived (CLAUDE.md, "Publishing ports to the host") and
// pinned by a test. See specs/006-port-forwarding/contracts/sbx-ports-cli.md for
// the reconciliation checklist.
func (r *SbxRunner) PublishPort(ctx context.Context, ref string, hostPort, sandboxPort uint32) error {
	_, err := r.run(ctx, nil, "ports", ref, "--publish", portSpec(hostPort, sandboxPort))
	return err
}

// UnpublishPort reverses PublishPort. The triple MUST mirror the publish exactly —
// the caller replays the stored pair rather than recomputing it from the
// declaration, because {{port}} substitution can move the effective port.
func (r *SbxRunner) UnpublishPort(ctx context.Context, ref string, hostPort, sandboxPort uint32) error {
	_, err := r.run(ctx, nil, "ports", ref, "--unpublish", portSpec(hostPort, sandboxPort))
	return err
}

// Exec maps to `sbx exec <ref> -- <argv...>`, building the command without
// starting it.
//
// ⚠ NOTE (research R3): this is the LEAST verified argv in the runner. Unlike the
// ports surface, no documentation was consulted for it — it is assumed by analogy
// with `docker exec`. Three feature-006 call sites ride on it (starting an
// in-sandbox service, reading /proc/net/tcp to diagnose a loopback-only bind, and
// killing the in-sandbox process group), so all three move together if the real
// spelling differs. It is the first thing to reconcile against a real `sbx`.
func (r *SbxRunner) Exec(ctx context.Context, ref string, argv []string) *exec.Cmd {
	args := append([]string{"exec", ref, "--"}, argv...)
	return exec.CommandContext(ctx, r.Bin, args...)
}

// LoadMcp maps to `sbx mcp load <name> --sandbox <ref>` (feature 008, research R4):
// the documented way to attach a registered server to an existing sandbox. It
// works in both gateway modes and the runtime persists the attachment across
// restarts, so the daemon never re-applies it.
func (r *SbxRunner) LoadMcp(ctx context.Context, ref, name string, log func(string)) error {
	_, err := r.runHeld(ctx, log, "mcp", "load", name, "--sandbox", ref)
	return err
}

// UnloadMcp maps to `sbx mcp unload <name> --sandbox <ref>` (SWI-3). The runtime
// removes the server's tools from the sandbox live; the registration is untouched.
func (r *SbxRunner) UnloadMcp(ctx context.Context, ref, name string, log func(string)) error {
	_, err := r.runHeld(ctx, log, "mcp", "unload", name, "--sandbox", ref)
	return err
}

// AddKit maps to `sbx kit add <sandbox> <kit-source>` (feature 004, FR-033).
//
// The kit source is POSITIONAL here, unlike the `--kit <src>` flag `sbx create`
// takes: sbx rejects `--kit` against an existing sandbox with "--kit can only be
// used when creating a new sandbox". Verified against the sbx docs (kits.md);
// `sbx` is not installed in the dev environment, so this and ValidateKit are the
// two call-sites to reconcile first if the surface has moved.
//
// sbx restarts the sandbox to apply the kit; VM state (installed packages, images,
// volumes, agent history) is preserved across that restart. Kits cannot be removed
// from a running sandbox — the sandbox must be destroyed and recreated.
//
// Confirmed on a real host (sbx 0.47, 2026-10-12): the positional form exits 0 and
// prints `Recreating sandbox "<name>" to apply augmented kit list...`, a
// `Swap container <name>-swap-<hex> started (id=…)` line, then `Kit "<kit>" added
// to sandbox "<name>"` — the container is swapped for a new one under the same
// name, which is why the daemon addresses sandboxes by name, never by container
// id. A kit with a section the flow cannot apply exits 1 with `error: kit "<kit>"
// declares <section>, which the kit-add recreate flow does not yet apply; recreate
// the sandbox from scratch via `sbx rm` + `sbx create --kit` to use this kit`
// (seen for setup.startup and permissions.network.deny; only the first offending
// section is named). The client pre-checks those sections (store.Kit.AttachBlockers).
func (r *SbxRunner) AddKit(ctx context.Context, ref, kitSource string, log func(string)) error {
	_, err := r.run(ctx, log, "kit", "add", ref, kitSource)
	return err
}

// ValidateKit maps to `sbx kit validate <path>`. sbx reports schema errors and
// deprecation warnings on a non-zero exit; its combined output is returned so the
// client can surface the diagnostics verbatim rather than a generic failure.
func (r *SbxRunner) ValidateKit(ctx context.Context, kitDir string) (string, error) {
	out, err := exec.CommandContext(ctx, r.Bin, "kit", "validate", kitDir).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
