package cmd

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/fslock"
	"github.com/swarmia/swarmia-cli/internal/payload"
)

// agentWritesAndCommits logs, through log-hook, a Claude Code Write of file
// (absolute) in session s, then writes it and commits it in repo. It returns
// the commit.
func agentWritesAndCommits(t *testing.T, repo, file, content string) string {
	t.Helper()
	event, _ := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUse", "session_id": "s", "tool_name": "Write",
		"tool_input": map[string]any{"file_path": file, "content": content},
	})
	if err := runLogHook(bytes.NewReader(event)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "agent's work")
	return git(t, repo, "rev-parse", "HEAD")
}

// newRepoAt is initRepo in a given directory, with origin at
// https://github.com/acme/<name>.
func newRepoAt(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, dir, "remote", "add", "origin", "https://github.com/acme/"+filepath.Base(dir)+".git")
	return dir
}

// pushed marks main as pushed: origin's remote-tracking branch holds it.
func pushed(t *testing.T, repo string) {
	t.Helper()
	git(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
}

func runReportFor(t *testing.T, json bool) string {
	t.Helper()
	reportJSON = json
	t.Cleanup(func() {
		reportJSON = false
		errlog.Setup("", "", "")
	})
	var out bytes.Buffer
	if err := runReport(&out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func reportPayloads(t *testing.T) []payload.Payload {
	t.Helper()
	var payloads []payload.Payload
	if err := json.Unmarshal([]byte(runReportFor(t, true)), &payloads); err != nil {
		t.Fatal(err)
	}
	return payloads
}

// projectIn sets the project directory and gives the test its own state.
func projectIn(t *testing.T, dir string) {
	t.Setenv("CLAUDE_PROJECT_DIR", dir)
	t.Setenv("SWARMIA_STATE_DIR", t.TempDir())
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
}

func tempDir(t *testing.T) string {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// Started in a directory holding two repositories, which isn't one itself:
// log-hook logs the session, report attributes its edits in both, and its
// payload lists both, each file relative to its own repository.
func TestReportFromDirectoryOfRepositories(t *testing.T) {
	parent := tempDir(t)
	a, b := newRepoAt(t, filepath.Join(parent, "a")), newRepoAt(t, filepath.Join(parent, "b"))
	projectIn(t, parent)

	shaA := agentWritesAndCommits(t, a, filepath.Join(a, "a.go"), "var a1 = \"from the agent\"\nvar a2 = \"from the agent\"\n")
	shaB := agentWritesAndCommits(t, b, filepath.Join(b, "b.go"), "var b1 = \"from the agent\"\n")
	pushed(t, a)
	pushed(t, b)

	out := runReportFor(t, false)
	for _, want := range []string{shaA[:7], shaB[:7], "a.go", "b.go", "3 of 3 AI line(s) committed"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}

	payloads := reportPayloads(t)
	if len(payloads) != 1 {
		t.Fatalf("payloads = %+v, want one", payloads)
	}
	p := payloads[0]
	wantRepos := []payload.Repo{
		{Repo: "github.com/acme/a", AILines: 2, AILinesKept: 2},
		{Repo: "github.com/acme/b", AILines: 1, AILinesKept: 1},
	}
	if !reflect.DeepEqual(p.Repos, wantRepos) {
		t.Errorf("repos = %+v, want %+v", p.Repos, wantRepos)
	}
	var tools, commits []string
	for _, tl := range p.Tools {
		tools = append(tools, tl.Repo+" "+tl.File)
	}
	for _, c := range p.Commits {
		commits = append(commits, c.Repo+" "+c.SHA+" "+c.Path)
	}
	if want := []string{"github.com/acme/a a.go", "github.com/acme/b b.go"}; !reflect.DeepEqual(tools, want) {
		t.Errorf("tools = %q, want %q", tools, want)
	}
	if want := []string{"github.com/acme/a " + shaA + " a.go", "github.com/acme/b " + shaB + " b.go"}; !reflect.DeepEqual(commits, want) {
		t.Errorf("commits = %q, want %q", commits, want)
	}
}

// Started in one repository, editing a sibling: both are in the payload, the
// one it was started in first.
func TestReportOfSessionEditingSibling(t *testing.T) {
	parent := tempDir(t)
	app, lib := newRepoAt(t, filepath.Join(parent, "app")), newRepoAt(t, filepath.Join(parent, "lib"))
	projectIn(t, app)

	shaApp := agentWritesAndCommits(t, app, filepath.Join(app, "app.go"), "var app = \"from the agent\"\n")
	shaLib := agentWritesAndCommits(t, lib, filepath.Join(lib, "lib.go"), "var lib1 = \"from the agent\"\nvar lib2 = \"from the agent\"\n")
	pushed(t, lib)

	out := runReportFor(t, false)
	if !strings.Contains(out, shaApp[:7]) || !strings.Contains(out, shaLib[:7]) {
		t.Errorf("report lacks a repository's commit:\n%s", out)
	}
	payloads := reportPayloads(t)
	if len(payloads) != 1 {
		t.Fatalf("payloads = %+v, want one", payloads)
	}
	p := payloads[0]
	wantRepos := []payload.Repo{
		{Repo: "github.com/acme/app", AILines: 1}, // not pushed
		{Repo: "github.com/acme/lib", AILines: 2, AILinesKept: 2},
	}
	if !reflect.DeepEqual(p.Repos, wantRepos) || len(p.Commits) != 1 || p.Commits[0].SHA != shaLib {
		t.Errorf("repos = %+v, commits = %+v; want %+v and lib's commit", p.Repos, p.Commits, wantRepos)
	}
}

// ingest is a fake ingest endpoint that records each request's token and the
// repositories of the sessions in it.
type ingest struct {
	mu  sync.Mutex
	got map[string][]string // token -> repos, per session
	// sent are the payloads, in order.
	sent []payload.Payload
	srv  *httptest.Server
}

func newIngest(t *testing.T) *ingest {
	in := &ingest{got: map[string][]string{}}
	in.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var req deliver.Request
		if err := json.NewDecoder(zr).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		in.mu.Lock()
		defer in.mu.Unlock()
		for _, s := range req.Sessions {
			var repos []string
			for _, repo := range s.Repos {
				repos = append(repos, repo.Repo)
			}
			in.got[token] = append(in.got[token], strings.Join(repos, ","))
			in.sent = append(in.sent, s)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(in.srv.Close)
	return in
}

// configure commits a .swarmia.json with token to repo.
func configure(t *testing.T, repo, endpoint, token string) {
	t.Helper()
	data, _ := json.Marshal(map[string]string{"token": token, "endpoint": endpoint})
	if err := os.WriteFile(filepath.Join(repo, ".swarmia.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", ".swarmia.json")
	git(t, repo, "commit", "-q", "-m", "configure swarmia-cli")
}

// A session is sent whole, with the configuration where the agent was
// started: the repositories' own tokens don't route parts of it elsewhere.
// Started in a directory with none, it isn't sent.
func TestSendUsesTheProjectsConfiguration(t *testing.T) {
	in := newIngest(t)
	parent := tempDir(t)
	app, client, oss := newRepoAt(t, filepath.Join(parent, "app")), newRepoAt(t, filepath.Join(parent, "client")), newRepoAt(t, filepath.Join(parent, "oss"))
	configure(t, app, in.srv.URL, "swm_cli_"+strings.Repeat("a", 64))
	configure(t, client, in.srv.URL, "swm_cli_"+strings.Repeat("c", 64))
	projectIn(t, parent)

	agentWritesAndCommits(t, app, filepath.Join(app, "app.go"), "var app = \"from the agent\"\n")
	agentWritesAndCommits(t, client, filepath.Join(client, "c.go"), "var c = \"from the agent\"\n")
	agentWritesAndCommits(t, oss, filepath.Join(oss, "o.go"), "var o = \"from the agent\"\n")

	if err := sendCmd.RunE(sendCmd, nil); err == nil || !strings.Contains(err.Error(), "no token configured") {
		t.Errorf("send = %v, want no token configured", err)
	}
	if len(in.got) != 0 {
		t.Errorf("sent %v, want nothing", in.got)
	}

	// report --json shows the one payload, with all three repositories.
	payloads := reportPayloads(t)
	if len(payloads) != 1 || len(payloads[0].Repos) != 3 {
		t.Errorf("report --json printed %+v, want one payload with three repositories", payloads)
	}
}

// A .swarmia.json in the directory holding the repositories configures a
// session started there: all of it goes with that token, including a
// repository that commits a token of its own.
func TestSendWithTokenInParentDirectory(t *testing.T) {
	in := newIngest(t)
	parent := tempDir(t)
	dirToken, clientToken := "swm_cli_"+strings.Repeat("d", 64), "swm_cli_"+strings.Repeat("c", 64)
	data, _ := json.Marshal(map[string]string{"token": dirToken, "endpoint": in.srv.URL})
	if err := os.WriteFile(filepath.Join(parent, ".swarmia.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	a, b, client := newRepoAt(t, filepath.Join(parent, "a")), newRepoAt(t, filepath.Join(parent, "b")), newRepoAt(t, filepath.Join(parent, "client"))
	configure(t, client, in.srv.URL, clientToken)
	projectIn(t, parent)

	agentWritesAndCommits(t, a, filepath.Join(a, "a.go"), "var a = \"from the agent\"\n")
	agentWritesAndCommits(t, b, filepath.Join(b, "b.go"), "var b = \"from the agent\"\n")
	agentWritesAndCommits(t, client, filepath.Join(client, "c.go"), "var c = \"from the agent\"\n")

	opts, _, err := processOptions("", false, false)
	if err != nil {
		t.Fatal(err)
	}
	sendDryRun = true
	t.Cleanup(func() { sendDryRun = false })
	if err := sendCmd.RunE(sendCmd, nil); err != nil || !resendDue(opts.StateDir, time.Now()) {
		t.Fatalf("a dry run counts as a run that sent (%v)", err)
	}
	sendDryRun = false
	if err := sendCmd.RunE(sendCmd, nil); err != nil {
		t.Fatal(err)
	}
	if resendDue(opts.StateDir, time.Now()) {
		t.Error("a run is due right after send, which would hold back the sessions just sent")
	}
	want := map[string][]string{dirToken: {"github.com/acme/a,github.com/acme/b,github.com/acme/client"}}
	if !reflect.DeepEqual(in.got, want) {
		t.Errorf("sent %v, want %v", in.got, want)
	}

	// config, run in the directory, shows its file.
	var out bytes.Buffer
	configCmd.SetOut(&out)
	t.Cleanup(func() { configCmd.SetOut(nil) })
	if err := configCmd.RunE(configCmd, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), filepath.Join(parent, ".swarmia.json")) {
		t.Errorf("config output doesn't name the directory's file:\n%s", out.String())
	}
}

// hook sends log-hook a Claude Code tool event of session s.
func hook(t *testing.T, event map[string]any) {
	t.Helper()
	event["session_id"] = "s"
	data, _ := json.Marshal(event)
	if err := runLogHook(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
}

// shellCommand runs a Bash tool call through log-hook: PreToolUse, then
// effect (what the command does), then PostToolUse. It returns the
// PostToolUse record.
func shellCommand(t *testing.T, cwd, command string, effect func()) events.Record {
	t.Helper()
	event := func(name string) map[string]any {
		return map[string]any{"hook_event_name": name, "tool_name": "Bash", "tool_use_id": "toolu_" + command,
			"cwd": cwd, "tool_input": map[string]any{"command": command}}
	}
	hook(t, event("PreToolUse"))
	time.Sleep(10 * time.Millisecond) // distinct mtimes on coarse filesystems
	effect()
	hook(t, event("PostToolUse"))
	path, err := eventsPath("")
	if err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil || len(recs) == 0 {
		t.Fatalf("records: %v, %v", recs, err)
	}
	return recs[len(recs)-1]
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func changed(rec events.Record) []string {
	var out []string
	for _, c := range rec.Changes {
		out = append(out, c.Root+" "+c.Path)
	}
	return out
}

// A shell command that names a sibling repository is snapshotted there too:
// what it writes there is recorded in that repository (as format 2, which
// older binaries leave alone), and attributed to its commits.
func TestShellCommandNamingSibling(t *testing.T) {
	parent := tempDir(t)
	app, lib := newRepoAt(t, filepath.Join(parent, "app")), newRepoAt(t, filepath.Join(parent, "lib"))
	projectIn(t, app)

	code := "package lib\n\nfunc Generated() string { return \"from the generator\" }\n"
	rec := shellCommand(t, app, "cd ../lib && ./gen.sh", func() { writeFile(t, filepath.Join(lib, "gen.go"), code) })
	if want := []string{lib + " gen.go"}; !reflect.DeepEqual(changed(rec), want) || rec.Format != 2 {
		t.Errorf("changes = %q (format %d), want %q in format 2", changed(rec), rec.Format, want)
	}
	if want := []string{app, lib}; !reflect.DeepEqual(rec.Snapshotted, want) {
		t.Errorf("snapshotted = %q, want %q", rec.Snapshotted, want)
	}

	git(t, lib, "add", ".")
	git(t, lib, "commit", "-q", "-m", "generate")
	sha := git(t, lib, "rev-parse", "HEAD")
	if out := runReportFor(t, false); !strings.Contains(out, sha[:7]) || !strings.Contains(out, "gen.go") || !strings.Contains(out, "(1 via shell)") {
		t.Errorf("report lacks the generated file's commit:\n%s", out)
	}
}

// A repository the session worked in before is snapshotted for later
// commands, even ones that don't name it; one it never worked in isn't, and
// what a command writes there goes unrecorded (the gap docs/multirepo.md
// accepts and measures).
func TestShellCommandInWorkingSet(t *testing.T) {
	parent := tempDir(t)
	app, lib, other := newRepoAt(t, filepath.Join(parent, "app")), newRepoAt(t, filepath.Join(parent, "lib")), newRepoAt(t, filepath.Join(parent, "other"))
	projectIn(t, app)

	hook(t, map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Read", "cwd": app,
		"tool_input": map[string]any{"file_path": filepath.Join(lib, "README.md")}})
	rec := shellCommand(t, app, "./sync-all.sh", func() {
		writeFile(t, filepath.Join(lib, "synced.go"), "package lib\n\nvar Synced = true\n")
		writeFile(t, filepath.Join(other, "synced.go"), "package other\n\nvar Synced = true\n")
	})
	if want := []string{lib + " synced.go"}; !reflect.DeepEqual(changed(rec), want) {
		t.Errorf("changes = %q, want %q", changed(rec), want)
	}
	if want := []string{app, lib}; !reflect.DeepEqual(rec.Snapshotted, want) {
		t.Errorf("snapshotted = %q, want %q (not other)", rec.Snapshotted, want)
	}
}

// Started in a directory holding repositories, which isn't one: a command
// run there is snapshotted in the repository it names, and its changes carry
// their root, there being no record's own. A command run there before the
// session worked anywhere has nothing to snapshot.
func TestShellCommandOutsideRepository(t *testing.T) {
	parent := tempDir(t)
	a := newRepoAt(t, filepath.Join(parent, "a"))
	projectIn(t, parent)

	if rec := shellCommand(t, parent, "make", func() {}); len(rec.Snapshotted) != 0 || rec.Snapshot != "" {
		t.Errorf("record = %+v, want nothing snapshotted", rec)
	}
	rec := shellCommand(t, parent, "cd a && make", func() { writeFile(t, filepath.Join(a, "built.go"), "package a\n\nvar Built = 1\n") })
	if want := []string{a + " built.go"}; rec.Git != nil || !reflect.DeepEqual(changed(rec), want) || rec.Format != 2 {
		t.Errorf("git = %+v, changes = %q, format %d; want no git, %q, format 2", rec.Git, changed(rec), rec.Format, want)
	}
	// The command it changed is now in the working set: a later command that
	// doesn't name it is snapshotted there too.
	rec = shellCommand(t, parent, "make", func() { writeFile(t, filepath.Join(a, "again.go"), "package a\n\nvar Again = 1\n") })
	if want := []string{a + " again.go"}; !reflect.DeepEqual(rec.Snapshotted, []string{a}) || !reflect.DeepEqual(changed(rec), want) {
		t.Errorf("snapshotted = %q, changes = %q; want a and %q", rec.Snapshotted, changed(rec), want)
	}
}

// report --json leaves out partial sessions, as delivery does.
func TestReportLeavesOutPartialSessions(t *testing.T) {
	repo := newRepoAt(t, filepath.Join(tempDir(t), "a"))
	projectIn(t, repo)
	agentWritesAndCommits(t, repo, filepath.Join(repo, "a.go"), "var a1 = \"from the agent\"\n")
	pushed(t, repo)
	if payloads := reportPayloads(t); len(payloads) != 1 {
		t.Fatalf("payloads = %+v, want one", payloads)
	}

	files, _ := filepath.Glob(filepath.Join(os.Getenv("SWARMIA_STATE_DIR"), "repos", "*", "sessions", "s.json"))
	if len(files) != 1 {
		t.Fatalf("session files = %v, want one", files)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte(`{`), []byte(`{"partial":true,`), 1)
	if err := os.WriteFile(files[0], data, 0o600); err != nil {
		t.Fatal(err)
	}
	if payloads := reportPayloads(t); len(payloads) != 0 {
		t.Errorf("payloads = %+v, want none", payloads)
	}
	if text := runReportFor(t, false); !strings.Contains(text, "partial: an earlier session file") {
		t.Errorf("report without a token doesn't say the session is partial:\n%s", text)
	}
}

// A background run has nowhere to print a failed delivery, so it goes to the
// error log, and report says so.
func TestBackgroundRunLogsFailedDelivery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	repo := newRepoAt(t, filepath.Join(tempDir(t), "app"))
	configure(t, repo, srv.URL, "swm_cli_"+strings.Repeat("a", 64))
	projectIn(t, repo)
	agentWritesAndCommits(t, repo, filepath.Join(repo, "app.go"), "var app = \"from the agent\"\n")
	pushed(t, repo)

	processBackground = true
	t.Cleanup(func() {
		processBackground = false
		errlog.Setup("", "", "")
		debug.SetCrashOutput(nil, debug.CrashOptions{})
	})
	if err := processCmd.RunE(processCmd, nil); err != nil {
		t.Fatalf("process --background = %v, want nil", err)
	}
	state, err := repoStateDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	logged, _ := os.ReadFile(errlog.Path(state))
	if !strings.Contains(string(logged), " process "+version+" deliver_failed: HTTP 503: unavailable\n") {
		t.Errorf("error log =\n%s\nwant the failed delivery", logged)
	}

	processBackground = false
	reportPayloads(t) // the JSON stays clean of the note
	if out := runReportFor(t, false); !strings.HasPrefix(out, "1 error(s) logged in the last 7 days, the latest deliver_failed at ") ||
		!strings.Contains(out, errlog.Path(state)) {
		t.Errorf("report =\n%s\nwant a note about the error", out)
	}
}

// A process run prunes the snapshots, even when the rest of it fails, as it
// would on a full disk, or finds another run in progress. Hooks don't: the
// agent waits for them.
func TestProcessPrunesSnapshots(t *testing.T) {
	repo := newRepoAt(t, filepath.Join(tempDir(t), "app"))
	projectIn(t, repo)
	state, err := repoStateDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	// A pending snapshot, as Prune would wait for hooks before deleting a blob.
	abandoned := filepath.Join(state, snapshotsDir, "pending", "abandoned")
	abandon := func() {
		writeFile(t, abandoned, "{}")
		old := time.Now().Add(-8 * 24 * time.Hour)
		if err := os.Chtimes(abandoned, old, old); err != nil {
			t.Fatal(err)
		}
	}
	abandon()
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_use_id": "t",
		"tool_input": map[string]any{"command": "make"}})
	if _, err := os.Stat(abandoned); err != nil {
		t.Errorf("a hook pruned: %v", err)
	}

	// The run holding the lock may be report or send, which don't prune.
	lock, err := os.OpenFile(filepath.Join(state, "process.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := fslock.TryLock(lock)
	if err != nil || !ok {
		t.Fatalf("locking: %v, %v", ok, err)
	}
	processBackground = true
	t.Cleanup(func() {
		processBackground = false
		errlog.Setup("", "", "")
		debug.SetCrashOutput(nil, debug.CrashOptions{})
	})
	err = processCmd.RunE(processCmd, nil)
	processBackground = false
	unlock()
	lock.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abandoned); err == nil {
		t.Error("a run that found another in progress kept the abandoned snapshot")
	}

	abandon()
	writeFile(t, filepath.Join(state, "sessions"), "") // not a directory, so the run fails
	if err := processCmd.RunE(processCmd, nil); err == nil {
		t.Error("process succeeded, want it to fail")
	}
	if _, err := os.Stat(abandoned); err == nil {
		t.Error("abandoned snapshot kept")
	}
}

// A broken configuration stops delivery on every run; the error log gets one
// entry for it, and none for a configuration that is just missing.
func TestBackgroundRunLogsBrokenConfigOnce(t *testing.T) {
	repo := newRepoAt(t, filepath.Join(tempDir(t), "app"))
	projectIn(t, repo)
	agentWritesAndCommits(t, repo, filepath.Join(repo, "app.go"), "var app = 1\n")
	processBackground = true
	t.Cleanup(func() {
		processBackground = false
		errlog.Setup("", "", "")
		debug.SetCrashOutput(nil, debug.CrashOptions{})
	})
	state, err := repoStateDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	run := func() string {
		t.Helper()
		if err := processCmd.RunE(processCmd, nil); err != nil {
			t.Fatalf("process --background = %v, want nil", err)
		}
		logged, _ := os.ReadFile(errlog.Path(state))
		return string(logged)
	}
	if logged := run(); logged != "" {
		t.Errorf("error log = %q without a configuration, want nothing", logged)
	}

	if err := os.WriteFile(filepath.Join(repo, ".swarmia.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	run()
	if n := strings.Count(run(), " config_unreadable: "); n != 1 {
		t.Errorf("config_unreadable logged %d times over two runs, want once", n)
	}
}

// inBackground makes the test's process runs background ones, and hooks start none.
func inBackground(t *testing.T) {
	background := startBackgroundProcess
	startBackgroundProcess = func(string, bool) {}
	processBackground = true
	t.Cleanup(func() {
		startBackgroundProcess, processBackground = background, false
		errlog.Setup("", "", "")
		debug.SetCrashOutput(nil, debug.CrashOptions{})
	})
}

// A worktree's repository and its prompt setting are known from before it was removed:
// what was withheld stays so, and the session keeps what the agent did there.
func TestSessionOfRemovedWorktrees(t *testing.T) {
	for _, tc := range []struct {
		name            string
		started, edited string // worktrees: "app" is the main one
		optedOut        string // whose own configuration withholds prompts
		withheld        bool
	}{
		{"both removed", "w1", "w2", "", false},
		{"the one it edited in removed", "app", "w2", "", false},
		{"the one it started in had opted out", "w1", "w1", "w1", true},
		{"the one it edited in had opted out", "app", "w2", "w2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, base := newIngest(t), tempDir(t)
			repo := newRepoAt(t, filepath.Join(base, "app"))
			configure(t, repo, in.srv.URL, "tok")
			for _, w := range []string{"w1", "w2"} {
				git(t, repo, "worktree", "add", "-q", filepath.Join(base, w))
			}
			if tc.optedOut != "" {
				writeFile(t, filepath.Join(base, tc.optedOut, ".swarmia.json"), fmt.Sprintf(`{"token":"tok","endpoint":%q,"prompts":false}`, in.srv.URL))
			}
			inBackground(t)
			started, edited := filepath.Join(base, tc.started), filepath.Join(base, tc.edited)
			projectIn(t, started)
			hook(t, map[string]any{"session_id": "s", "hook_event_name": "UserPromptSubmit", "cwd": started, "prompt": "the prompt"})
			file := filepath.Join(edited, "a.go")
			hook(t, map[string]any{"session_id": "s", "hook_event_name": "PostToolUse", "cwd": started, "tool_name": "Write", "tool_use_id": "u",
				"tool_input": map[string]any{"file_path": file, "content": "var a = 1\nvar b = 2\n"}, "tool_response": map[string]any{"filePath": file}})
			hook(t, map[string]any{"session_id": "s", "hook_event_name": "SessionEnd", "cwd": started})
			run := func() payload.Payload {
				t.Helper()
				if err := processCmd.RunE(processCmd, nil); err != nil {
					t.Fatal(err)
				}
				if len(in.sent) == 0 {
					t.Fatal("nothing sent")
				}
				return in.sent[len(in.sent)-1]
			}
			run()
			for _, w := range []string{"w1", "w2"} {
				git(t, repo, "worktree", "remove", "--force", filepath.Join(base, w))
			}
			t.Setenv("CLAUDE_PROJECT_DIR", repo)
			for _, when := range []string{"before", "after"} { // before and after the session goes on
				sent := len(in.sent)
				p := run()
				if when == "after" && len(in.sent) == sent {
					t.Error("not sent again")
				}
				if len(p.Repos) != 1 || p.Repos[0].AILines != 2 || p.PromptsWithheld != tc.withheld || (p.Turns[0].Prompt == "") != tc.withheld {
					t.Errorf("%s more events: repos %+v, withheld %v, prompt %q", when, p.Repos, p.PromptsWithheld, p.Turns[0].Prompt)
				}
				hook(t, map[string]any{"session_id": "s", "hook_event_name": "UserPromptSubmit", "cwd": repo, "prompt": "another"})
				hook(t, map[string]any{"session_id": "s", "hook_event_name": "SessionEnd", "cwd": repo})
			}
		})
	}
}

// endAndRun ends the session in dir, runs process there, and returns what that sent.
func endAndRun(t *testing.T, in *ingest, dir string) []payload.Payload {
	t.Helper()
	t.Setenv("CLAUDE_PROJECT_DIR", dir)
	sent := len(in.sent)
	// Unlike any other within the same second, which would count as a copy.
	hook(t, map[string]any{"hook_event_name": "SessionEnd", "cwd": dir, "reason": fmt.Sprint(time.Now().UnixNano())})
	if err := processCmd.RunE(processCmd, nil); err != nil {
		t.Fatal(err)
	}
	return in.sent[sent:]
}

func prompt(t *testing.T, dir, text string) {
	t.Helper()
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "cwd": dir, "prompt": text})
}

// writes is the agent writing a file, also in a worktree that is about to be removed.
func writes(t *testing.T, cwd, file, content string) {
	t.Helper()
	hook(t, map[string]any{"hook_event_name": "PostToolUse", "cwd": cwd, "tool_name": "Write",
		"tool_input": map[string]any{"file_path": file, "content": content}, "tool_response": map[string]any{"filePath": file}})
}

// A session whose worktree was removed before any run goes on in the main one, and each
// run sends what is new.
func TestSessionGoesOnAfterItsWorktreeWasRemoved(t *testing.T) {
	for _, bare := range []bool{false, true} {
		t.Run(fmt.Sprintf("bare %v", bare), func(t *testing.T) {
			in, base := newIngest(t), tempDir(t)
			repo, first, next := newRepoAt(t, filepath.Join(base, "app")), filepath.Join(base, "first"), filepath.Join(base, "app")
			configure(t, repo, in.srv.URL, "tok")
			if bare {
				repo, next = filepath.Join(base, "bare"), filepath.Join(base, "next")
				git(t, base, "clone", "-q", "--bare", filepath.Join(base, "app"), repo)
				git(t, repo, "remote", "set-url", "origin", "https://github.com/acme/app.git")
				git(t, repo, "worktree", "add", "-q", next)
			}
			git(t, repo, "worktree", "add", "-q", first)
			inBackground(t)
			projectIn(t, first)
			prompt(t, first, "one")
			writes(t, first, filepath.Join(next, "a.go"), "var a = 1\n")
			git(t, repo, "worktree", "remove", "--force", first)
			for n := 1; n <= 3; n++ {
				p := endAndRun(t, in, next)
				if len(p) != 1 || len(p[0].Turns) != n || !p[0].PromptsWithheld || len(p[0].Repos) != 1 || p[0].Repos[0].Repo != "github.com/acme/app" {
					t.Fatalf("run %d sent %+v, want %d turn(s) in one repository, without prompts", n, p, n)
				}
				prompt(t, next, "more")
			}
		})
	}
}

// What the agent rewrote in a worktree inside the clone, after the last run that saw it,
// counts once.
func TestEditInRemovedWorktreeInsideTheClone(t *testing.T) {
	for _, dir := range []string{"app/.claude/worktrees/wt", "wt"} {
		t.Run(dir, func(t *testing.T) {
			in, base := newIngest(t), tempDir(t)
			repo, worktree := newRepoAt(t, filepath.Join(base, "app")), filepath.Join(base, dir)
			configure(t, repo, in.srv.URL, "tok")
			git(t, repo, "worktree", "add", "-q", worktree)
			inBackground(t)
			projectIn(t, repo)
			file := filepath.Join(worktree, "a.go")
			prompt(t, repo, "write it")
			writes(t, repo, file, "a := 1\nb := 2\n")
			endAndRun(t, in, repo)
			writes(t, repo, file, "a := 1\nb := 2\nc := 3\n")
			git(t, repo, "worktree", "remove", "--force", worktree)
			if p := endAndRun(t, in, repo); len(p) != 1 || p[0].Repos[0].AILines != 3 || p[0].Tools[1].File != "a.go" {
				t.Errorf("sent %+v, want 3 lines", p)
			}
		})
	}
}

// The developer's own setting applies while it is set, not to a worktree removed later.
func TestOwnOptOutIsNotTheWorktrees(t *testing.T) {
	in, base := newIngest(t), tempDir(t)
	repo, worktree := newRepoAt(t, filepath.Join(base, "app")), filepath.Join(base, "wt")
	configure(t, repo, in.srv.URL, "tok")
	git(t, repo, "worktree", "add", "-q", worktree)
	inBackground(t)
	projectIn(t, repo)
	prompt(t, repo, "the prompt")
	writes(t, repo, filepath.Join(worktree, "a.go"), "var a = 1\n")
	t.Setenv("SWARMIA_PROMPTS", "0")
	if p := endAndRun(t, in, repo); len(p) != 1 || !p[0].PromptsWithheld {
		t.Errorf("with SWARMIA_PROMPTS=0: %+v", p)
	}
	os.Unsetenv("SWARMIA_PROMPTS")
	git(t, repo, "worktree", "remove", "--force", worktree)
	if p := endAndRun(t, in, repo); len(p) != 1 || p[0].PromptsWithheld {
		t.Errorf("without it: %+v", p)
	}
}

// A clone's origin can be added after a worktree of it is removed.
func TestOriginAddedAfterWorktreeRemoved(t *testing.T) {
	in, base := newIngest(t), tempDir(t)
	repo, worktree := newRepoAt(t, filepath.Join(base, "app")), filepath.Join(base, "wt")
	configure(t, repo, in.srv.URL, "tok")
	origin := git(t, repo, "remote", "get-url", "origin")
	git(t, repo, "remote", "remove", "origin")
	git(t, repo, "worktree", "add", "-q", worktree)
	inBackground(t)
	projectIn(t, worktree)
	prompt(t, worktree, "the prompt")
	if p := endAndRun(t, in, worktree); len(p) != 0 {
		t.Errorf("sent %+v without an origin", p)
	}
	git(t, repo, "worktree", "remove", "--force", worktree)
	git(t, repo, "remote", "add", "origin", origin)
	if p := endAndRun(t, in, repo); len(p) != 1 || p[0].PromptsWithheld || p[0].Repos[0].Repo != "github.com/acme/app" {
		t.Errorf("sent %+v", p)
	}
}

// A file left in the directory of the removed worktree doesn't keep a run there from
// finding the configuration.
func TestRunWhereAWorktreeWasRemoved(t *testing.T) {
	in, base := newIngest(t), tempDir(t)
	repo, worktree := newRepoAt(t, filepath.Join(base, "app")), filepath.Join(base, "wt")
	configure(t, repo, in.srv.URL, "tok")
	git(t, repo, "worktree", "add", "-q", worktree)
	inBackground(t)
	projectIn(t, worktree)
	prompt(t, worktree, "the prompt")
	hook(t, map[string]any{"hook_event_name": "SessionEnd", "cwd": worktree})
	log, err := eventsPath("")
	if err != nil {
		t.Fatal(err)
	}
	git(t, repo, "worktree", "remove", "--force", worktree)
	writeFile(t, filepath.Join(worktree, "server.log"), "")
	processFile = log
	t.Cleanup(func() { processFile = "" })
	if err := processCmd.RunE(processCmd, nil); err != nil || len(in.sent) != 1 {
		t.Errorf("sent %+v, %v", in.sent, err)
	}
}

// A session that committed in two worktrees of a clone keeps both commits, once each, when
// one of them is removed, and when the other is too.
func TestCommitsOfRemovedWorktree(t *testing.T) {
	for _, order := range [][]string{{"w1", "w2"}, {"w2", "w1"}} {
		t.Run(order[0]+" removed first", func(t *testing.T) {
			in, base := newIngest(t), tempDir(t)
			repo := newRepoAt(t, filepath.Join(base, "app"))
			configure(t, repo, in.srv.URL, "tok")
			inBackground(t)
			projectIn(t, repo)
			for _, w := range []string{"w1", "w2"} {
				dir := filepath.Join(base, w)
				git(t, repo, "worktree", "add", "-q", dir)
				agentWritesAndCommits(t, dir, filepath.Join(dir, w+".go"), "var "+w+" = \"from the agent\"\n")
				git(t, dir, "update-ref", "refs/remotes/origin/"+w, "HEAD")
			}
			hook(t, map[string]any{"hook_event_name": "SessionEnd", "cwd": repo})
			for n := range 3 { // worktrees removed
				if n > 0 {
					git(t, repo, "worktree", "remove", "--force", filepath.Join(base, order[n-1]))
				}
				for _, when := range []string{"before", "after"} { // before and after the session goes on
					if err := processCmd.RunE(processCmd, nil); err != nil {
						t.Fatal(err)
					}
					if len(in.sent) == 0 {
						t.Fatal("nothing sent")
					}
					p := in.sent[len(in.sent)-1]
					var paths []string
					for _, c := range p.Commits {
						paths = append(paths, c.Path)
					}
					slices.Sort(paths)
					if !slices.Equal(paths, []string{"w1.go", "w2.go"}) || p.Repos[0].AILinesKept != 2 {
						t.Errorf("%d removed, %s more events: committed %v, repos %+v", n, when, paths, p.Repos)
					}
					hook(t, map[string]any{"session_id": "s", "hook_event_name": "UserPromptSubmit", "cwd": repo, "prompt": "another"})
					hook(t, map[string]any{"session_id": "s", "hook_event_name": "SessionEnd", "cwd": repo})
				}
			}
		})
	}
}

// Every run notes the worktrees' prompt settings, also one that can't deliver.
func TestOptOutSeenWhileNotDelivering(t *testing.T) {
	for _, why := range []string{"backing off", "no token"} {
		t.Run(why, func(t *testing.T) {
			in, base := newIngest(t), tempDir(t)
			repo, worktree := newRepoAt(t, filepath.Join(base, "app")), filepath.Join(base, "wt")
			configure(t, repo, in.srv.URL, "tok")
			git(t, repo, "worktree", "add", "-q", worktree)
			writeFile(t, filepath.Join(worktree, ".swarmia.json"), fmt.Sprintf(`{"token":"tok","endpoint":%q,"prompts":false}`, in.srv.URL))
			inBackground(t)
			projectIn(t, repo)
			file := filepath.Join(worktree, "a.go")
			hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "cwd": repo, "prompt": "the prompt"})
			hook(t, map[string]any{"hook_event_name": "PostToolUse", "cwd": repo, "tool_name": "Write", "tool_use_id": "u",
				"tool_input": map[string]any{"file_path": file, "content": "var a = 1\n"}, "tool_response": map[string]any{"filePath": file}})
			hook(t, map[string]any{"hook_event_name": "SessionEnd", "cwd": repo})
			log, err := eventsPath("")
			if err != nil {
				t.Fatal(err)
			}
			undo := func() { os.Remove(filepath.Join(filepath.Dir(log), "delivery.json")) }
			if why == "backing off" {
				writeFile(t, filepath.Join(filepath.Dir(log), "delivery.json"),
					fmt.Sprintf(`{"failures":3,"next_attempt":%q,"last_error":"x"}`, time.Now().Add(time.Hour).Format(time.RFC3339)))
			} else {
				config, err := os.ReadFile(filepath.Join(repo, ".swarmia.json"))
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(repo, ".swarmia.json"), "{}")
				undo = func() { writeFile(t, filepath.Join(repo, ".swarmia.json"), string(config)) }
			}
			run := func() {
				if err := processCmd.RunE(processCmd, nil); err != nil {
					t.Fatal(err)
				}
			}
			if run(); len(in.sent) != 0 {
				t.Fatalf("sent %+v", in.sent)
			}
			git(t, repo, "worktree", "remove", "--force", worktree)
			undo()
			if run(); len(in.sent) != 1 || !in.sent[0].PromptsWithheld || in.sent[0].Turns[0].Prompt != "" {
				t.Errorf("sent %+v, want one session with its prompts withheld", in.sent)
			}
		})
	}
}

// A commit pushed after the last run that saw its worktree is still sent, and stays sent
// when the remote branch is deleted.
func TestCommitPushedBeforeWorktreeRemoved(t *testing.T) {
	in, base := newIngest(t), tempDir(t)
	repo, worktree := newRepoAt(t, filepath.Join(base, "app")), filepath.Join(base, "wt")
	configure(t, repo, in.srv.URL, "tok")
	inBackground(t)
	projectIn(t, repo)
	git(t, repo, "worktree", "add", "-q", worktree)
	agentWritesAndCommits(t, worktree, filepath.Join(worktree, "a.go"), "var a = 1\n")
	for _, step := range []struct {
		name    string
		do      func()
		commits int
	}{
		{"not pushed", func() {}, 0},
		{"pushed, worktree removed", func() {
			git(t, worktree, "update-ref", "refs/remotes/origin/wt", "HEAD")
			git(t, repo, "worktree", "remove", "--force", worktree)
		}, 1},
		{"remote branch deleted", func() { git(t, repo, "update-ref", "-d", "refs/remotes/origin/wt") }, 1},
	} {
		step.do()
		hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "cwd": repo, "prompt": step.name})
		hook(t, map[string]any{"hook_event_name": "SessionEnd", "cwd": repo})
		if err := processCmd.RunE(processCmd, nil); err != nil {
			t.Fatal(err)
		}
		if len(in.sent) == 0 {
			t.Fatalf("%s: nothing sent", step.name)
		}
		if p := in.sent[len(in.sent)-1]; len(p.Commits) != step.commits {
			t.Errorf("%s: commits %+v, want %d", step.name, p.Commits, step.commits)
		}
	}
}

// A hook notes that a worktree opted out, as it may be removed before a run sees it.
func TestOptOutOfWorktreeRemovedBeforeAnyRun(t *testing.T) {
	for _, tc := range []struct{ tool, in string }{{"Write", "wt"}, {"Read", "wt"}, {"Write", "."}} {
		t.Run(tc.tool+" with the file in "+tc.in, func(t *testing.T) {
			tool, base, dir := tc.tool, tempDir(t), tempDir(t)
			app, lib := newRepoAt(t, filepath.Join(base, "app")), newRepoAt(t, filepath.Join(base, "lib"))
			projectIn(t, app)
			worktree := filepath.Join(dir, "wt")
			git(t, lib, "worktree", "add", "-q", worktree)
			writeFile(t, filepath.Join(dir, tc.in, ".swarmia.json"), `{"prompts":false}`)
			hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "cwd": app, "prompt": "the prompt"})
			hook(t, map[string]any{"hook_event_name": "PostToolUse", "cwd": app, "tool_name": tool, "tool_use_id": "u",
				"tool_input": map[string]any{"file_path": filepath.Join(worktree, "a.go"), "content": "var a = 1\n"}})
			git(t, lib, "worktree", "remove", "--force", worktree)
			if p := reportPayloads(t); len(p) != 1 || !p[0].PromptsWithheld || p[0].Turns[0].Prompt != "" {
				t.Errorf("payloads %+v", p)
			}
		})
	}
}

// A patch names its files inside.
func TestOptOutOfWorktreeAPatchChanges(t *testing.T) {
	for agentName, input := range map[string]func(patch string) any{
		"codex":   func(patch string) any { return map[string]any{"command": patch} },
		"copilot": func(patch string) any { return patch },
	} {
		t.Run(agentName, func(t *testing.T) {
			base := tempDir(t)
			app, worktree := newRepoAt(t, filepath.Join(base, "app")), filepath.Join(base, "wt")
			projectIn(t, app)
			git(t, app, "worktree", "add", "-q", worktree)
			writeFile(t, filepath.Join(worktree, ".swarmia.json"), `{"prompts":false}`)
			logAgent = agentName
			t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })
			tool := map[string]string{"codex": "apply_patch", "copilot": "Edit"}[agentName]
			hook(t, map[string]any{"hook_event_name": "PostToolUse", "cwd": app, "tool_name": tool, "tool_use_id": "u",
				"tool_input": input("*** Begin Patch\n*** Add File: ../wt/a.go\n+var a = 1\n*** End Patch\n")})
			log, err := eventsPath("")
			if err != nil {
				t.Fatal(err)
			}
			recs, err := events.ReadFile(log)
			if err != nil || len(recs) != 1 || recs[0].PromptsOff[worktree] == "" {
				t.Errorf("logged %+v, %v", recs, err)
			}
		})
	}
}

// What is known about a worktree isn't replaced by what a run sees while it is being removed.
func TestWorktreeHalfRemoved(t *testing.T) {
	base := tempDir(t)
	app, lib := newRepoAt(t, filepath.Join(base, "app")), newRepoAt(t, filepath.Join(base, "lib"))
	projectIn(t, app)
	worktree := filepath.Join(base, "wt")
	git(t, lib, "worktree", "add", "-q", worktree)
	writeFile(t, filepath.Join(worktree, ".swarmia.json"), `{"prompts":false}`)
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "cwd": app, "prompt": "the prompt"})
	agentWritesAndCommits(t, app, filepath.Join(app, "app.go"), "var app = \"from the agent\"\n")
	pushed(t, app)
	agentWritesAndCommits(t, worktree, filepath.Join(worktree, "lib.go"), "var lib = \"from the agent\"\n")
	git(t, worktree, "update-ref", "refs/remotes/origin/wt", "HEAD")
	check := func(when string) {
		t.Helper()
		p := reportPayloads(t)
		if len(p) != 1 || len(p[0].Repos) != 2 || len(p[0].Commits) != 2 || !p[0].PromptsWithheld || p[0].Turns[0].Prompt != "" {
			t.Errorf("%s: %+v", when, p)
		}
	}
	check("complete")
	if err := os.Remove(filepath.Join(worktree, ".swarmia.json")); err != nil {
		t.Fatal(err)
	}
	check("its configuration removed")
	admin := filepath.Join(lib, ".git", "worktrees", "wt")
	if err := os.Rename(admin, admin+".gone"); err != nil {
		t.Fatal(err)
	}
	check("unreadable for git")
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatal(err)
	}
	check("removed")
}

// The developer can opt back in while the worktree is there.
func TestWorktreeOptsBackIn(t *testing.T) {
	for _, in := range []string{"app", "."} {
		t.Run("file in "+in, func(t *testing.T) {
			base := tempDir(t)
			repo := newRepoAt(t, filepath.Join(base, "app"))
			projectIn(t, repo)
			for _, withheld := range []bool{true, false} {
				writeFile(t, filepath.Join(base, in, ".swarmia.json"), fmt.Sprintf(`{"prompts":%v}`, !withheld))
				hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "cwd": repo, "prompt": "the prompt"})
				hook(t, map[string]any{"hook_event_name": "PostToolUse", "cwd": repo, "tool_name": "Read", "tool_use_id": "u",
					"tool_input": map[string]any{"file_path": filepath.Join(repo, "a.go")}})
				if p := reportPayloads(t); len(p) != 1 || p[0].PromptsWithheld != withheld {
					t.Errorf("withheld should be %v: %+v", withheld, p)
				}
			}
		})
	}
}
