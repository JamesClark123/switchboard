package sandbox

import (
	"bytes"
	"context"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pb "github.com/jamesclark123/switchboard/libs/switchboard-proto/gen"
)

// fakeSbx writes a stub `sbx` script that emulates the subcommands SbxRunner
// invokes, so the exec path is exercised without a real sandbox CLI.
func fakeSbx(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "sbx")
	// create prints a multi-line human banner (like the real sbx) to prove the
	// runner uses the assigned --name as the handle, not scraped stdout.
	script := `#!/usr/bin/env bash
case "$1" in
  create) echo "layer: Already exists"; echo "Created sandbox '$3'"; echo "  run: sbx run --name $3" ;;
  stop) echo "Sandbox '$2' stopped; state preserved. Restart with: sbx run --name $2" ;;
  exec) echo "Sandbox $2 started successfully" ;;   # Start = no-op exec; there is no sbx start (2026-10-12)
  rm) exit 0 ;;
  ls) echo '{"sandboxes":[{"name":"sb1","id":"id-1","status":"running"}]}' ;;  # ListStatuses parses ls --json
  clone) mkdir -p "$3" ;;             # $3 is dest
  *) echo "unknown $1" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestSbxRunnerLifecycle(t *testing.T) {
	r := &SbxRunner{Bin: fakeSbx(t)}
	ctx := context.Background()

	var logs []string
	ref, err := r.Launch(ctx, LaunchSpec{
		SandboxID:     "id-1",
		Name:          "sb1",
		WorkspacePath: "/tmp/ws/sb1",
		KitOptions:    map[string]string{"network": `"host"`, "cpus": "2"},
		SeedingMode:   pb.SeedingMode_SEEDING_MODE_DUPLICATE,
	}, func(l string) { logs = append(logs, l) })
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	// The handle is the assigned --name (the human name), not the uuid or anything
	// parsed from the banner.
	if ref != "sb1" {
		t.Errorf("ref = %q, want sb1", ref)
	}
	if len(logs) == 0 {
		t.Error("expected log output captured")
	}

	if err := r.Stop(ctx, ref); err != nil {
		t.Errorf("Stop: %v", err)
	}
	if err := r.Start(ctx, ref); err != nil {
		t.Errorf("Start: %v", err)
	}
	statuses, err := r.ListStatuses(ctx)
	if err != nil || statuses["sb1"] != "running" {
		t.Errorf("ListStatuses = %v, %v; want sb1 running", statuses, err)
	}
	if err := r.Destroy(ctx, ref); err != nil {
		t.Errorf("Destroy: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "clone-dest")
	if err := r.CloneRepo(ctx, "/some/repo", dest, nil); err != nil {
		t.Errorf("CloneRepo: %v", err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("clone dest not created: %v", err)
	}
}

func TestSbxRunnerErrorPropagation(t *testing.T) {
	// A non-existent binary makes every call fail.
	r := &SbxRunner{Bin: filepath.Join(t.TempDir(), "does-not-exist")}
	if _, err := r.Launch(context.Background(), LaunchSpec{SandboxID: "x"}, nil); err == nil {
		t.Error("expected Launch error with missing binary")
	}
	if err := r.Stop(context.Background(), "ref"); err == nil {
		t.Error("expected Stop error with missing binary")
	}
	// An unreadable runtime is an error, never an empty listing (SWI-13).
	if statuses, err := r.ListStatuses(context.Background()); err == nil {
		t.Errorf("ListStatuses on bad binary = %v, nil; want an error", statuses)
	}
}

// A failing sbx explains itself on stdout/stderr, not in its exit code; the error
// must carry the tail of that output so the client can show the cause.
func TestSbxRunnerErrorCarriesOutputTail(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sbx")
	script := `#!/usr/bin/env bash
echo "pulling image"
for i in 1 2 3 4 5 6; do echo "progress $i"; done
echo "npm ERR! install failed" >&2
exit 1
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &SbxRunner{Bin: bin}
	var logged []string
	err := r.AddKit(context.Background(), "sb", "/kits/x", func(l string) { logged = append(logged, l) })
	if err == nil {
		t.Fatal("expected an error from the failing stub")
	}
	msg := err.Error()
	for _, want := range []string{"kit add sb /kits/x", "exit status 1", "npm ERR! install failed", "progress 6"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q should contain %q", msg, want)
		}
	}
	// Only the tail travels in the error (the stream already carried the rest).
	if strings.Contains(msg, "pulling image") {
		t.Errorf("error %q should not include early output", msg)
	}
	if len(logged) != 8 {
		t.Errorf("streamed %d lines, want all 8", len(logged))
	}
}

func TestOutputTail(t *testing.T) {
	long := strings.Repeat("x", 500)
	cases := []struct {
		name, in string
		want     string // substring that must appear; "" means the result must be empty
		absent   string
	}{
		{name: "empty", in: "", want: ""},
		{name: "whitespace only", in: "\n  \n", want: ""},
		{name: "few lines joined", in: "a\nb\n", want: ": a | b"},
		{name: "last five kept", in: "1\n2\n3\n4\n5\n6\n7", want: ": 3 | 4 | 5 | 6 | 7", absent: "2"},
		{name: "long line truncated from the left", in: long + "END", want: "…", absent: strings.Repeat("x", 450)},
	}
	for _, tc := range cases {
		got := outputTail([]byte(tc.in))
		if tc.want == "" && got != "" {
			t.Errorf("%s: outputTail = %q, want empty", tc.name, got)
		}
		if tc.want != "" && !strings.Contains(got, tc.want) {
			t.Errorf("%s: outputTail = %q, want it to contain %q", tc.name, got, tc.want)
		}
		if tc.absent != "" && strings.Contains(got, tc.absent) {
			t.Errorf("%s: outputTail = %q should not contain %q", tc.name, got, tc.absent)
		}
		if tc.name == "long line truncated from the left" && !strings.HasSuffix(got, "END") {
			t.Errorf("%s: outputTail = %q should keep the end of the output", tc.name, got)
		}
	}
}

// sbxWithLs writes an sbx stub whose `ls` subcommand prints the given payload,
// so ListStatuses' ls --json parsing can be exercised across shapes.
func sbxWithLs(t *testing.T, lsPayload string) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "sbx")
	script := "#!/usr/bin/env bash\nif [ \"$1\" = ls ]; then cat <<'EOF'\n" + lsPayload + "\nEOF\nfi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestListStatuses(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		payload string
		want    map[string]string
	}{
		{"keyed by name and id", `{"sandboxes":[{"name":"sb1","id":"u1","status":"running"}]}`,
			map[string]string{"sb1": "running", "u1": "running"}},
		{"status lower-cased", `{"sandboxes":[{"name":"sb1","id":"u1","status":"Stopped"}]}`,
			map[string]string{"sb1": "stopped", "u1": "stopped"}},
		{"empty id is not a key", `{"sandboxes":[{"name":"sb1","status":"running"}]}`,
			map[string]string{"sb1": "running"}},
		// The real shape (sbx 0.47, 2026-10-12) carries extra fields the parser ignores.
		{"real listing", `{"sandboxes":[{"name":"probe-c","id":"d9739da9-2db2-48e7-b6ab-dacdbd0efb67","agent":"claude","status":"running","last_used_at":"2026-10-12T02:14:35.3107Z","workspaces":["/Users/x/probe-kit"],"created_at":"2026-10-12T02:08:34Z"},{"name":"shell-test","id":"eb65a68a","agent":"shell","status":"stopped","workspaces":["/Users/x/test"],"workspace_missing":true}]}`,
			map[string]string{"probe-c": "running", "d9739da9-2db2-48e7-b6ab-dacdbd0efb67": "running", "shell-test": "stopped", "eb65a68a": "stopped"}},
		{"empty list is a real answer", `{"sandboxes":[]}`, map[string]string{}},
		{"null list is an empty list", `{"sandboxes":null}`, map[string]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &SbxRunner{Bin: sbxWithLs(t, tc.payload)}
			got, err := r.ListStatuses(ctx)
			if err != nil {
				t.Fatalf("ListStatuses err = %v", err)
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("ListStatuses = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestListStatusesUnreadable pins SWI-13: output that is not a listing is an
// error, so reconciliation keeps the last-known state instead of reading it as
// "nothing is running".
func TestListStatusesUnreadable(t *testing.T) {
	for name, payload := range map[string]string{
		"not json":         `not json at all`,
		"no sandboxes key": `{"other":[]}`,
		"empty output":     ``,
	} {
		t.Run(name, func(t *testing.T) {
			r := &SbxRunner{Bin: sbxWithLs(t, payload)}
			if got, err := r.ListStatuses(context.Background()); err == nil {
				t.Errorf("ListStatuses = %v, nil; want an error", got)
			}
		})
	}
	// A list of the wrong shape is unreadable too.
	if got, err := (&SbxRunner{Bin: sbxWithLs(t, `{"sandboxes":{}}`)}).ListStatuses(context.Background()); err == nil {
		t.Errorf("ListStatuses on a non-list = %v, nil; want an error", got)
	}
	// A non-zero exit is an error too.
	dir := t.TempDir()
	bin := filepath.Join(dir, "sbx")
	if err := os.WriteFile(bin, []byte("#!/usr/bin/env bash\necho 'docker daemon not running' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := (&SbxRunner{Bin: bin}).ListStatuses(context.Background())
	if err == nil || !strings.Contains(err.Error(), "docker daemon not running") {
		t.Errorf("ListStatuses on failing sbx: err = %v; want one carrying its stderr", err)
	}
}

// A notice sbx prints on stderr does not spoil the JSON on stdout.
func TestListStatusesIgnoresStderr(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sbx")
	script := "#!/usr/bin/env bash\necho 'A new version of sbx is available' >&2\necho '{\"sandboxes\":[{\"name\":\"sb1\",\"id\":\"u1\",\"status\":\"running\"}]}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := (&SbxRunner{Bin: bin}).ListStatuses(context.Background())
	if err != nil || got["sb1"] != "running" {
		t.Errorf("ListStatuses = %v, %v; want sb1 running", got, err)
	}
}

// TestSbxRunnerAllowNetwork pins the argv for `sbx policy allow network <dest>`
// (the allow-list entry the daemon adds so sandboxes can reach its hook /
// escape-hatch callback port). sbx isn't installed in dev, so the argv is
// asserted against a recording stub rather than a real sbx.
func TestSbxRunnerAllowNetwork(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sbx")
	argsFile := filepath.Join(dir, "args")
	// The stub records its argv (one per line) so the test can assert it exactly.
	script := "#!/usr/bin/env bash\nprintf '%s\\n' \"$@\" > " + argsFile + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	r := &SbxRunner{Bin: bin}
	if err := r.AllowNetwork(context.Background(), "localhost:8765"); err != nil {
		t.Fatalf("AllowNetwork: %v", err)
	}

	got, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read recorded args: %v", err)
	}
	want := "policy\nallow\nnetwork\nlocalhost:8765\n"
	if string(got) != want {
		t.Errorf("AllowNetwork argv = %q, want %q", string(got), want)
	}
}

func TestSbxRunnerAllowNetworkErrorPropagation(t *testing.T) {
	r := &SbxRunner{Bin: filepath.Join(t.TempDir(), "does-not-exist")}
	if err := r.AllowNetwork(context.Background(), "localhost:8765"); err == nil {
		t.Error("expected AllowNetwork error with missing binary")
	}
}

func TestFlagsDeterministic(t *testing.T) {
	got := flags(map[string]string{"b": "2", "a": `"x"`, "c": "true"})
	want := []string{"--a", "x", "--b", "2", "--c", "true"}
	if len(got) != len(want) {
		t.Fatalf("flags len = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("flags[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// Start resumes a stopped sandbox with a no-op exec — `sbx start` does not exist
// (reconciled on a real host, sbx 0.47, 2026-10-12).
func TestSbxRunnerStartIsNoopExec(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "sbx.log")
	bin := filepath.Join(dir, "sbx")
	script := "#!/usr/bin/env bash\necho \"$*\" >> \"" + logPath + "\"\n" +
		"[ \"$1\" = start ] && { echo 'error: sbx: unknown command: sbx start' >&2; exit 1; }\n" +
		"echo \"Sandbox $2 started successfully\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &SbxRunner{Bin: bin}
	if err := r.Start(context.Background(), "sb"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	b, _ := os.ReadFile(logPath)
	if got := strings.TrimSpace(string(b)); got != "exec sb true" {
		t.Errorf("argv = %q, want %q", got, "exec sb true")
	}
}

// listStubSbx writes a stub `sbx` whose `ls --json` prints exactly payload, so
// ListStatuses' decoding is exercised against a fixed output shape (SWI-35:
// `sbx` is not installed in dev; the array sample is v0.50.1's real output).
func listStubSbx(t *testing.T, payload string) *SbxRunner {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "sbx")
	script := "#!/usr/bin/env bash\nif [ \"$1\" = ls ]; then cat <<'SBXEOF'\n" + payload + "\nSBXEOF\nfi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &SbxRunner{Bin: bin}
}

// SWI-35: sbx v0.50.1 switched `sbx ls --json` from the legacy
// {"sandboxes":[…]} object to a top-level array. Both shapes parse; an
// unreadable listing stays an error, never an empty listing (SWI-13); one
// unreadable entry fails only its own sandbox, recorded under
// statusUnparseable (with its decode error) so it reads as unknown rather
// than absent (= stopped) — but only if its name is readable, since records
// match by name: one without a readable name fails the whole listing.
func TestListStatusesShapes(t *testing.T) {
	// The v0.50.1 output sample from SWI-35 (trimmed, names redacted).
	array := `[
  {
    "name": "auto-fav-1",
    "id": "38f6e961-43de-4798-a960-7156db6634cf",
    "agent": "claude",
    "status": "running",
    "last_used_at": "2026-12-11T18:18:32.9481Z",
    "workspaces": ["/Users/u/switchboard/workspace/auto-fav-1"],
    "created_at": "2026-10-22T19:28:17Z"
  },
  {
    "name": "claude-favorited-studio-electron-2",
    "id": "2827a301-a97b-423f-9150-9f5663f6119c",
    "agent": "claude",
    "status": "stopped",
    "last_used_at": "2026-07-29T23:04:48Z",
    "workspaces": ["/Users/u/switchboard/workspace/desktop-2/favorited-studio-electron"],
    "created_at": "2026-07-29T23:04:48Z",
    "workspace_missing": true
  }
]`
	// The sentinel carries the entry's decode error (a number where a string
	// belongs), so a probe failing on it can say why.
	const badStatus = statusUnparseable + "json: cannot unmarshal number into Go struct field .status of type string"
	cases := []struct {
		name    string
		payload string
		want    map[string]string
		wantErr string
	}{
		{name: "v0.50 array", payload: array, want: map[string]string{
			"auto-fav-1": "running", "38f6e961-43de-4798-a960-7156db6634cf": "running",
			"claude-favorited-studio-electron-2": "stopped", "2827a301-a97b-423f-9150-9f5663f6119c": "stopped",
		}},
		{name: "legacy object", payload: `{"sandboxes":[{"name":"sb1","id":"id-1","status":" Running "}]}`,
			want: map[string]string{"sb1": "running", "id-1": "running"}},
		{name: "empty array", payload: `[]`, want: map[string]string{}},
		{name: "top-level null", payload: `null`, want: map[string]string{}},
		{name: "sandboxes null", payload: `{"sandboxes":null}`, want: map[string]string{}},
		{name: "object without sandboxes", payload: `{"vms":[]}`, wantErr: `no "sandboxes" list`},
		{name: "non-JSON", payload: `error: boom`, wantErr: "parse"},
		{name: "empty output", payload: ``, wantErr: "empty output"},
		{name: "one bad entry among good",
			payload: `[{"name":"ok1","id":"id-ok1","status":"running"},{"name":"bad","id":"id-bad","status":5},{"name":"ok2","id":"id-ok2","status":"stopped"}]`,
			want: map[string]string{
				"ok1": "running", "id-ok1": "running",
				"bad": badStatus, "id-bad": badStatus,
				"ok2": "stopped", "id-ok2": "stopped",
			}},
		{name: "bad entry with readable name only", payload: `[{"name":"n-x","id":7,"status":"running"}]`,
			want: map[string]string{"n-x": statusUnparseable + "json: cannot unmarshal number into Go struct field .id of type string"}},
		// sbx's id never matches a record (sbxRefs), so an entry readable only
		// by it would leave its sandbox absent: read as stopped (SWI-35 review).
		{name: "bad entry with readable id only", payload: `[{"name":7,"id":"id-x","status":5}]`,
			wantErr: "no readable name"},
		{name: "bad entry with no readable name or id", payload: `[{"name":1,"id":2,"status":5}]`,
			wantErr: "no readable name"},
		{name: "entry without name or id", payload: `[{"status":"running"}]`,
			wantErr: "no readable name"},
		// A renamed name field decodes cleanly with an empty name.
		{name: "decoded entry without a name", payload: `[{"sandbox_name":"sb1","id":"id-1","status":"running"}]`,
			wantErr: "no readable name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := listStubSbx(t, tc.payload).ListStatuses(context.Background())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ListStatuses: %v", err)
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("statuses = %v, want %v", got, tc.want)
			}
		})
	}
}

// An unreadable entry is logged once per sandbox and decode error, not once
// per listing: reconcile reads the listing every few seconds for as long as
// the entry lasts, and the entry's volatile fields (last_used_at, say) change
// between listings, so the dedupe must not key on the entry's text.
func TestListStatusesBadEntryLoggedOnce(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sbx")
	// Each ls prints a different last_used_at (a per-call counter), like a
	// live sandbox's listing would.
	script := "#!/usr/bin/env bash\nif [ \"$1\" = ls ]; then\n" +
		"  n=$(cat \"" + dir + "/n\" 2>/dev/null || echo 0); echo $((n+1)) > \"" + dir + "/n\"\n" +
		"  printf '[{\"name\":\"bad\",\"id\":\"id-bad\",\"status\":5,\"last_used_at\":\"t-%s\"}]' \"$n\"\nfi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &SbxRunner{Bin: bin}
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	for i := 0; i < 3; i++ {
		if statuses, err := r.ListStatuses(context.Background()); err != nil || !strings.HasPrefix(statuses["bad"], statusUnparseable) {
			t.Fatalf("ListStatuses = %v, %v", statuses, err)
		}
	}
	if n := strings.Count(buf.String(), "unreadable entry"); n != 1 {
		t.Errorf("bad entry logged %d times, want once:\n%s", n, buf.String())
	}
}
