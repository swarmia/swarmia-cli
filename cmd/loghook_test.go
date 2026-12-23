package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/fslock"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
	"github.com/swarmia/swarmia-cli/internal/report"
	"github.com/swarmia/swarmia-cli/internal/snapshot"
)

// fslock.Lock must exclude a second opener of the same file until released; that
// is what keeps concurrent log-hook invocations (parallel tool calls, subagents)
// from interleaving writes.
func TestLockFileExcludesSecondOpener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	open := func() *os.File {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}

	unlock, err := fslock.Lock(open())
	if err != nil {
		t.Fatal(err)
	}

	acquired := make(chan struct{})
	go func() {
		unlock2, err := fslock.Lock(open())
		if err != nil {
			t.Error(err)
			return
		}
		unlock2()
		close(acquired)
	}()

	select {
	case <-acquired:
		t.Fatal("second lock acquired while the first was held")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("second lock not acquired after release")
	}
}

// Committed hook commands run on binaries of every version in use: an older
// binary must log the event, and exit 0, when a newer install added a flag it
// doesn't know. A flag it can't parse must not fail the hook either.
func TestLogHookToleratesFlagsFromOtherVersions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	t.Cleanup(func() {
		logFile, logAgent, logSkipIfProjectHooks = "", agent.ClaudeCode.Name, false
		rootCmd.SetArgs(nil)
		rootCmd.SetIn(nil)
	})
	run := func(args ...string) {
		t.Helper()
		rootCmd.SetArgs(append([]string{"log-hook", "--file", path}, args...))
		rootCmd.SetIn(strings.NewReader(`{"hook_event_name":"Stop","session_id":"s1"}`))
		if err := rootCmd.Execute(); err != nil {
			t.Errorf("log-hook %v: %v, want no error (exit 0)", args, err)
		}
	}

	run("--from-the-future", "--with-value", "x", "--agent", "codex", "--and=this")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(`"agent":"codex"`)) || bytes.Count(data, []byte("\n")) != 1 {
		t.Errorf("want one codex event despite unknown flags, got:\n%s", data)
	}

	run("--skip-if-project-hooks=maybe") // a known flag with a bad value
}

func TestLogHookRecoversFromPanic(t *testing.T) {
	startBackgroundProcess = func(string, bool) { panic("boom") }
	state := t.TempDir()
	t.Setenv("SWARMIA_LOG_FILE", filepath.Join(state, "events.jsonl"))
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	t.Cleanup(func() {
		startBackgroundProcess = func(string, bool) {}
		errlog.Setup("", "", "")
		rootCmd.SetArgs(nil)
		rootCmd.SetIn(nil)
	})
	stdout, stderr := captureFile(t, &os.Stdout), captureFile(t, &os.Stderr)

	rootCmd.SetArgs([]string{"log-hook"})
	rootCmd.SetIn(strings.NewReader(`{"hook_event_name":"SessionEnd","session_id":"s"}`))
	if err := rootCmd.Execute(); err != nil {
		t.Errorf("log-hook: %v, want no error (exit 0)", err)
	}
	if out := stdout(); out != "" {
		t.Errorf("stdout = %q, want nothing", out)
	}
	if got, want := stderr(), "swarmia-cli log-hook: panic: boom\n"; got != want {
		t.Errorf("stderr = %q, want %q", got, want)
	}
	logged, err := os.ReadFile(errlog.Path(state))
	if err != nil {
		t.Fatal(err)
	}
	header, stack, _ := strings.Cut(string(logged), "\n")
	if !strings.HasSuffix(header, " log-hook "+version+" panic_log_hook: boom") || !strings.Contains(stack, "runLogHook(") {
		t.Errorf("error log =\n%s\nwant the panic with its stack", logged)
	}
}

func TestLogHookLogsAnError(t *testing.T) {
	state := filepath.Join(t.TempDir(), "not-created-yet")
	t.Setenv("SWARMIA_LOG_FILE", filepath.Join(state, "events.jsonl"))
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	t.Cleanup(func() {
		logAgent = agent.ClaudeCode.Name
		errlog.Setup("", "", "")
		rootCmd.SetArgs(nil)
		rootCmd.SetIn(nil)
	})
	stdout, stderr := captureFile(t, &os.Stdout), captureFile(t, &os.Stderr)

	rootCmd.SetArgs([]string{"log-hook", "--agent", "nope"})
	rootCmd.SetIn(strings.NewReader(`{"hook_event_name":"Stop","session_id":"s"}`))
	if err := rootCmd.Execute(); err != nil {
		t.Errorf("log-hook: %v, want no error (exit 0)", err)
	}
	if out := stdout(); out != "" {
		t.Errorf("stdout = %q, want nothing", out)
	}
	stderr()
	logged, _ := os.ReadFile(errlog.Path(state))
	if !strings.HasSuffix(string(logged), " log-hook "+version+" log_hook_failed: unknown --agent \"nope\"\n") {
		t.Errorf("error log = %q, want the error", logged)
	}
}

// captureFile points *f at a pipe until the returned function is called, which
// restores it and returns what was written.
func captureFile(t *testing.T, f **os.File) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := *f
	*f = w
	t.Cleanup(func() {
		*f = orig
		r.Close()
	})
	return func() string {
		*f = orig
		w.Close()
		data, _ := io.ReadAll(r)
		return string(data)
	}
}

func TestCodexSuggestionSessions(t *testing.T) {
	const header = "This is an app-generated request for a suggested next user message. The user did not write this message."
	state := t.TempDir()
	path := filepath.Join(state, "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	logAgent = agent.Codex.Name
	t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })

	// A periodic run can fold the start before the session ends.
	process := func() []*report.Session {
		t.Helper()
		res, err := report.Process(report.ProcessOptions{LogPath: path, StateDir: state, Now: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return res.Sessions
	}
	hook(t, map[string]any{"hook_event_name": "SessionStart"})
	process()
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": header + "\n\nGenerate a suggestion."})
	data, err := os.ReadFile(path)
	if err != nil || len(data) != 0 {
		t.Fatalf("suggestion hook wrote %q, err %v", data, err)
	}
	hook(t, map[string]any{"hook_event_name": "SessionEnd"})
	if got := process(); len(got) != 0 {
		t.Fatalf("kept %d sessions", len(got))
	}
	if _, err := os.Stat(filepath.Join(state, "sessions", "s.json")); !os.IsNotExist(err) {
		t.Fatalf("suggestion session file: %v", err)
	}

	prompt := "Can you explain this message?\n" + header
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": prompt})
	hook(t, map[string]any{"hook_event_name": "SessionEnd"})
	if got := process(); len(got) != 1 || len(got[0].Turns) != 1 || got[0].Turns[0].Text != prompt {
		t.Fatal("lost a developer's one-prompt session")
	}
}

func TestRunLogHookWrapsPayload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir()) // not a repo: no git field

	if err := runLogHook(strings.NewReader(`{"hook_event_name":"Stop","session_id":"s1"}`)); err != nil {
		t.Fatal(err)
	}
	if err := runLogHook(strings.NewReader("   \n")); err != nil { // blank input: no line
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(data, []byte("\n")); n != 1 {
		t.Fatalf("got %d lines, want 1:\n%s", n, data)
	}
	var rec struct {
		Format   int            `json:"format"`
		LoggedAt string         `json:"logged_at"`
		Event    map[string]any `json:"event"`
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"git"`)) {
		t.Errorf("git field written outside a repo: %s", data)
	}
	if rec.Format != 1 || rec.LoggedAt == "" || rec.Event["session_id"] != "s1" { // the oldest format that holds it
		t.Errorf("unexpected record: %s", data)
	}
}

// A user-scope hook stands down when the project wires log-hook itself, so the
// event isn't logged twice; elsewhere it logs as usual.
func TestLogHookSkipIfProjectHooks(t *testing.T) {
	logSkipIfProjectHooks = true
	t.Cleanup(func() { logSkipIfProjectHooks = false })
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)

	withHooks := t.TempDir()
	writeSettings(t, withHooks, map[string]any{"hooks": map[string]any{
		"Stop": []any{grp("", "${CLAUDE_PROJECT_DIR}/swarmia-cli log-hook")},
	}})
	t.Setenv("CLAUDE_PROJECT_DIR", withHooks)
	if err := runLogHook(strings.NewReader(`{"hook_event_name":"Stop"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("logged although the project has its own log-hook")
	}

	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	if err := runLogHook(strings.NewReader(`{"hook_event_name":"Stop"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("didn't log in a project without its own hooks: %v", err)
	}
}

// A Codex user-scope hook stands down when the enclosing repository's
// .codex/hooks.json runs log-hook, wherever below the root the session runs.
func TestLogHookSkipIfCodexProjectHooks(t *testing.T) {
	logSkipIfProjectHooks, logAgent = true, "codex"
	t.Cleanup(func() { logSkipIfProjectHooks, logAgent = false, "claude-code" })
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)

	repo := initRepo(t)
	sub := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(filepath.Join(repo, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	hooks, _ := json.Marshal(map[string]any{"hooks": map[string]any{
		"Stop": []any{grp("", "swarmia-cli log-hook --agent codex")},
	}})
	if err := os.WriteFile(filepath.Join(repo, ".codex", "hooks.json"), hooks, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PROJECT_DIR", sub) // stands in for the session's cwd
	t.Setenv("PATH", stubOnPath(t))
	if err := runLogHook(strings.NewReader(`{"hook_event_name":"Stop"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("logged although the repository has its own Codex log-hook")
	}
}

// stubOnPath is a directory holding an executable swarmia-cli, for $PATH.
func stubOnPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, binaryName), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Project hooks that run swarmia-cli through another command aren't $PATH
// hooks: a user-scope hook stands down for them whatever $PATH holds.
func TestLogHookSkipIfProjectWrapperHooks(t *testing.T) {
	logSkipIfProjectHooks = true
	t.Cleanup(func() { logSkipIfProjectHooks = false })
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	t.Setenv("PATH", t.TempDir())

	for _, command := range []string{"exec swarmia-cli log-hook", "pnpm exec swarmia-cli log-hook"} {
		project := t.TempDir()
		writeSettings(t, project, map[string]any{"hooks": map[string]any{
			"Stop": []any{grp("", command)},
		}})
		t.Setenv("CLAUDE_PROJECT_DIR", project)
		if err := runLogHook(strings.NewReader(`{"hook_event_name":"Stop"}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("%q: logged although the project has its own log-hook", command)
		}
	}
}

// A user-scope hook stands down for project hooks that run swarmia-cli from
// $PATH only when it's there: otherwise those hooks do nothing.
func TestLogHookSkipIfProjectPathHooks(t *testing.T) {
	logSkipIfProjectHooks = true
	t.Cleanup(func() { logSkipIfProjectHooks = false })
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)

	for _, command := range []string{pathHook, "swarmia-cli log-hook"} {
		project := t.TempDir()
		writeSettings(t, project, map[string]any{"hooks": map[string]any{
			"Stop": []any{grp("", command)},
		}})
		t.Setenv("CLAUDE_PROJECT_DIR", project)

		t.Setenv("PATH", stubOnPath(t))
		if err := runLogHook(strings.NewReader(`{"hook_event_name":"Stop"}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("%q, swarmia-cli on $PATH: logged although the project hook runs", command)
		}

		stub := stubOnPath(t)
		t.Chdir(filepath.Dir(stub))
		t.Setenv("PATH", filepath.Base(stub))
		if err := runLogHook(strings.NewReader(`{"hook_event_name":"Stop"}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("%q, swarmia-cli on a relative $PATH entry: logged although the project hook runs", command)
		}

		t.Setenv("PATH", t.TempDir())
		if err := runLogHook(strings.NewReader(`{"hook_event_name":"Stop"}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%q, swarmia-cli not on $PATH: didn't log: %v", command, err)
		}
		os.Remove(path)
	}
}

// A Bash tool call is bracketed: PreToolUse snapshots the worktree and the
// finishing event (here a failure) records what the command authored.
func TestLogHookRecordsShellCommandChanges(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)

	bash := func(event string) string {
		return `{"hook_event_name":"` + event + `","session_id":"s","tool_name":"Bash","tool_use_id":"toolu_42","tool_input":{"command":"./gen.sh"}}`
	}
	if err := runLogHook(strings.NewReader(bash("PreToolUse"))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "gen.go"), []byte("package gen\n\nfunc Generated() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runLogHook(strings.NewReader(bash("PostToolUseFailure"))); err != nil {
		t.Fatal(err)
	}

	recs, err := events.ReadFile(path)
	if err != nil || len(recs) != 2 {
		t.Fatalf("got %d records, %v", len(recs), err)
	}
	if recs[0].Changes != nil {
		t.Errorf("PreToolUse record has changes: %+v", recs[0].Changes)
	}
	want := []events.FileChange{{Path: "gen.go", Hunks: [][]string{{"+package gen", "+", "+func Generated() {}"}}}}
	if !reflect.DeepEqual(recs[1].Changes, want) {
		t.Errorf("changes = %+v, want %+v", recs[1].Changes, want)
	}
	if left, _ := os.ReadDir(filepath.Join(filepath.Dir(path), snapshotsDir, "pending")); len(left) != 0 {
		t.Errorf("the finished command's snapshot is still there: %v", left)
	}
}

// If a file's content from before the command is gone, its changes are unknown:
// the record says so, and keeps what the command authored in other files.
func TestLogHookMarksMissingSnapshotContent(t *testing.T) {
	repo := newRepoAt(t, filepath.Join(tempDir(t), "app"))
	projectIn(t, repo)
	writeFile(t, filepath.Join(repo, "dirty.go"), "package app\n\nfunc Human() {}\n")
	state, err := repoStateDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	rec := shellCommand(t, repo, "make", func() {
		if err := os.RemoveAll(filepath.Join(state, snapshotsDir, "blobs")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(repo, "dirty.go"), "package app\n\nfunc Human() {}\n\nfunc Agent() {}\n")
		writeFile(t, filepath.Join(repo, "new.go"), "package app\n")
	})
	if rec.Snapshot != events.SnapshotFailed {
		t.Errorf("snapshot marker = %q, want %q", rec.Snapshot, events.SnapshotFailed)
	}
	want := []events.FileChange{{Path: "new.go", Hunks: [][]string{{"+package app"}}}}
	if !reflect.DeepEqual(rec.Changes, want) {
		t.Errorf("changes = %+v, want %+v", rec.Changes, want)
	}
	if out := runReportFor(t, false); !strings.Contains(out, "1 shell command(s) may have edits that weren't recorded") {
		t.Errorf("report doesn't mention the command:\n%s", out)
	}
}

// With the hooks installed twice, the copy of a command's end that finds its
// snapshot claimed by the other leaves it be: the other still needs it.
func TestLogHookLeavesAClaimedSnapshot(t *testing.T) {
	repo := newRepoAt(t, filepath.Join(tempDir(t), "app"))
	projectIn(t, repo)
	state, err := repoStateDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	event := func(name string) map[string]any {
		return map[string]any{"hook_event_name": name, "tool_name": "Bash", "tool_use_id": "t",
			"cwd": repo, "tool_input": map[string]any{"command": "make"}}
	}
	hook(t, event("PreToolUse"))
	store := snapshot.Store{Dir: filepath.Join(state, snapshotsDir)}
	if _, ok := store.Load("t"); !ok { // the other copy, still finding the changes
		t.Fatal("no snapshot after PreToolUse")
	}
	hook(t, event("PostToolUse"))
	if left, _ := os.ReadDir(filepath.Join(state, snapshotsDir, "pending")); len(left) != 1 {
		t.Errorf("pending = %v, want the claimed snapshot", left)
	}
}

// appWithSlowLib makes sibling repositories app, the project, and lib, whose
// recent snapshots got nowhere in time, so commands skip it.
func appWithSlowLib(t *testing.T) (app, lib string) {
	t.Helper()
	parent := tempDir(t)
	app, lib = newRepoAt(t, filepath.Join(parent, "app")), newRepoAt(t, filepath.Join(parent, "lib"))
	projectIn(t, app)
	state, err := repoStateDir(app)
	if err != nil {
		t.Fatal(err)
	}
	slowLib, err := gitrepo.Find(lib)
	if err != nil {
		t.Fatal(err)
	}
	done, cancel := context.WithCancel(context.Background())
	cancel()
	store := snapshot.Store{Dir: filepath.Join(state, snapshotsDir)}
	for range 2 {
		if _, err := store.Before(done, []gitrepo.Repo{slowLib}); !errors.Is(err, snapshot.ErrBudget) {
			t.Fatalf("Before = %v, want ErrBudget", err)
		}
	}
	return app, lib
}

// A worktree whose snapshots got nowhere in time is skipped by later commands,
// which are still snapshotted in the others, until its index changes. Each
// skip is marked skipped, so report counts it, as one of the unrecorded.
func TestShellCommandSkipsSlowWorktree(t *testing.T) {
	app, lib := appWithSlowLib(t)

	write := func(name string) func() {
		return func() {
			writeFile(t, filepath.Join(app, name), "package app\n\nvar X = 1\n")
			writeFile(t, filepath.Join(lib, name), "package lib\n\nvar X = 1\n")
		}
	}
	rec := shellCommand(t, app, "make -C ../lib", write("a.go"))
	if want := []string{" a.go"}; !reflect.DeepEqual(changed(rec), want) || !reflect.DeepEqual(rec.Snapshotted, []string{app}) {
		t.Errorf("changes = %q, snapshotted = %q; want %q in app only", changed(rec), rec.Snapshotted, want)
	}
	path, err := eventsPath("")
	if err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if pre := recs[len(recs)-2]; pre.Snapshot != events.SnapshotSkipped || !reflect.DeepEqual(pre.Snapshotted, []string{app}) {
		t.Errorf("PreToolUse: snapshot = %q, snapshotted = %q; want %q, app only", pre.Snapshot, pre.Snapshotted, events.SnapshotSkipped)
	}
	if out := runReportFor(t, false); !strings.Contains(out, "1 shell command(s) may have edits that weren't recorded") || !strings.Contains(out, "1 of them skipped the snapshot") {
		t.Errorf("report doesn't count the command as skipped:\n%s", out)
	}

	git(t, lib, "add", "a.go")
	rec = shellCommand(t, app, "make -C ../lib", write("b.go"))
	if want := []string{" b.go", lib + " b.go"}; !reflect.DeepEqual(changed(rec), want) || rec.Snapshot != "" {
		t.Errorf("after lib's index changed: changes = %q, snapshot = %q; want %q", changed(rec), rec.Snapshot, want)
	}
}

// If saving the snapshots fails, the command goes unrecorded in every worktree:
// its start says it failed, not that one was skipped, and lists none as
// snapshotted.
func TestShellCommandSaveFailing(t *testing.T) {
	app, _ := appWithSlowLib(t)
	state, err := repoStateDir(app)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(state, snapshotsDir, "pending"), "") // where Save puts its directory

	rec := shellCommand(t, app, "make -C ../lib", func() { writeFile(t, filepath.Join(app, "a.go"), "package app\n") })
	if len(changed(rec)) != 0 {
		t.Errorf("changes = %q, want none", changed(rec))
	}
	path, err := eventsPath("")
	if err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if pre := recs[len(recs)-2]; pre.Snapshot != events.SnapshotFailed || len(pre.Snapshotted) != 0 {
		t.Errorf("PreToolUse: snapshot = %q, snapshotted = %q; want %q and none", pre.Snapshot, pre.Snapshotted, events.SnapshotFailed)
	}
}

// Finding which worktrees a command may write in comes out of the snapshot's
// time, so the agent waits no longer. A slow lookup (many paths on a slow
// mount, say) leaves the command unrecorded, but doesn't count against the
// worktree: later commands are snapshotted.
func TestSlowScopeDoesntCountAgainstTheWorktree(t *testing.T) {
	app := newRepoAt(t, filepath.Join(tempDir(t), "app"))
	projectIn(t, app)
	defer func(orig func(string, string, []string) []gitrepo.Repo) { scope = orig }(scope)
	scope = func(command, cwd string, workingSet []string) []gitrepo.Repo {
		time.Sleep(snapshot.Budget + 10*time.Millisecond)
		return snapshot.Scope(command, cwd, workingSet)
	}
	edit := func(name string) func() {
		return func() { writeFile(t, filepath.Join(app, name), "package app\n\nvar X = 1\n") }
	}
	for _, name := range []string{"a.go", "b.go"} { // enough to skip the worktree, were they counted
		if rec := shellCommand(t, app, "make "+name, edit(name)); len(changed(rec)) != 0 {
			t.Errorf("changes = %q, want none: the lookup used up the budget", changed(rec))
		}
	}
	scope = snapshot.Scope
	if rec := shellCommand(t, app, "make", edit("c.go")); !reflect.DeepEqual(changed(rec), []string{" c.go"}) || rec.Snapshot != "" {
		t.Errorf("changes = %q, snapshot = %q; want c.go recorded", changed(rec), rec.Snapshot)
	}
}

// A command that goes unrecorded both at its start, in a skipped worktree, and
// at its end, in the one it was snapshotted in, is one command for report.
func TestReportCountsAShellCommandUnrecordedTwiceOnce(t *testing.T) {
	app, _ := appWithSlowLib(t)

	// A rebase stopped without naming its commit: app's changes go unrecorded.
	rec := shellCommand(t, app, "make -C ../lib", func() {
		if err := os.Mkdir(filepath.Join(app, ".git", "rebase-merge"), 0o755); err != nil {
			t.Fatal(err)
		}
	})
	path, err := eventsPath("")
	if err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if pre := recs[len(recs)-2]; pre.Snapshot != events.SnapshotSkipped || rec.Snapshot != events.SnapshotGitOperation {
		t.Fatalf("snapshot markers = %q, %q; want %q, %q", pre.Snapshot, rec.Snapshot, events.SnapshotSkipped, events.SnapshotGitOperation)
	}
	// Once, and not as skipped: it went unrecorded in app too.
	if out := runReportFor(t, false); !strings.Contains(out, "1 shell command(s) may have edits that weren't recorded") || strings.Contains(out, "skipped the snapshot") {
		t.Errorf("report doesn't count the command once, as unrecorded:\n%s", out)
	}
}

// Read-only commands aren't snapshotted: a file changed meanwhile (by the
// developer) isn't recorded as the command's.
func TestLogHookSkipsReadOnlyShellCommands(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)

	bash := func(event string) string {
		return `{"hook_event_name":"` + event + `","session_id":"s","tool_name":"Bash","tool_use_id":"toolu_42","tool_input":{"command":"grep -n 'func' *.go | head"}}`
	}
	if err := runLogHook(strings.NewReader(bash("PreToolUse"))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "human.go"), []byte("package human\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runLogHook(strings.NewReader(bash("PostToolUse"))); err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil || len(recs) != 2 {
		t.Fatalf("got %d records, %v", len(recs), err)
	}
	if recs[1].Changes != nil {
		t.Errorf("read-only command has changes: %+v", recs[1].Changes)
	}
	if recs[0].Snapshot != events.SnapshotReadOnly || recs[1].Snapshot != "" {
		t.Errorf("snapshot markers = %q, %q; want %q, none", recs[0].Snapshot, recs[1].Snapshot, events.SnapshotReadOnly)
	}
}

// A full disk keeps the event from being logged, but the background run, which
// frees space, must start all the same.
func TestLogHookStartsBackgroundProcessWhenLoggingFails(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", initRepo(t))
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.Mkdir(path, 0o700); err != nil { // can't be written as a file
		t.Fatal(err)
	}
	t.Setenv("SWARMIA_LOG_FILE", path)
	started := 0
	start := startBackgroundProcess
	startBackgroundProcess = func(string, bool) { started++ }
	t.Cleanup(func() { startBackgroundProcess = start })
	if err := runLogHook(strings.NewReader(`{"hook_event_name":"SessionEnd","session_id":"s"}`)); err == nil {
		t.Error("no error for an event that wasn't logged")
	}
	if started != 1 {
		t.Errorf("started %d background runs, want 1", started)
	}
}

// Session end, or a log past the size threshold, starts a background fold;
// only session end's waits for a run in progress. A large log starts one at
// most every largeLogInterval after a run took the lock, and again at once if
// the run it started didn't get the lock.
func TestLogHookStartsBackgroundProcess(t *testing.T) {
	var started []string
	var waits []bool
	startBackgroundProcess = func(logPath string, wait bool) {
		started = append(started, logPath)
		waits = append(waits, wait)
	}
	t.Cleanup(func() { startBackgroundProcess = func(string, bool) {} })
	path := filepath.Join(t.TempDir(), "events.jsonl")
	stateDir := filepath.Dir(path)
	t.Setenv("SWARMIA_LOG_FILE", path)
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	hook := func(ev string) {
		t.Helper()
		if err := runLogHook(strings.NewReader(`{"hook_event_name":"` + ev + `","session_id":"s"}`)); err != nil {
			t.Fatal(err)
		}
	}
	// A run just took the lock, so the turn end below isn't due one.
	markRunStarted(stateDir, time.Now())

	hook("Stop")
	hook("PreToolUse")
	hook("SessionEnd")
	if len(started) != 1 || started[0] != path {
		t.Fatalf("started = %v, want one run for SessionEnd", started)
	}

	if err := os.Truncate(path, backgroundLogSize); err != nil {
		t.Fatal(err)
	}
	hook("PreToolUse")
	if len(started) != 1 {
		t.Fatalf("a large log started a run right after another took the lock: %v", started)
	}
	past := time.Now().Add(-largeLogInterval - time.Minute)
	markRunStarted(stateDir, past)
	hook("PreToolUse")
	if len(started) != 2 {
		t.Fatalf("a large log didn't start a run: %v", started)
	}
	if !waits[0] || waits[1] {
		t.Errorf("waits = %v, want session end's run to wait and the large log's not to", waits)
	}

	// That run never took the lock (another held it), so the next event
	// tries again.
	hook("PreToolUse")
	if len(started) != 3 {
		t.Errorf("a large log didn't retry after a run that skipped: %v", started)
	}
}

// A turn end folds the log when no run has taken the lock within
// MinResendInterval, so a session that never ends is still delivered.
func TestLogHookProcessesPeriodicallyAtTurnEnd(t *testing.T) {
	var started []string
	var waits []bool
	startBackgroundProcess = func(logPath string, wait bool) {
		started = append(started, logPath)
		waits = append(waits, wait)
	}
	t.Cleanup(func() { startBackgroundProcess = func(string, bool) {} })
	path := filepath.Join(t.TempDir(), "events.jsonl")
	stateDir := filepath.Dir(path)
	t.Setenv("SWARMIA_LOG_FILE", path)
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	stop := func() {
		t.Helper()
		if err := runLogHook(strings.NewReader(`{"hook_event_name":"Stop","session_id":"s"}`)); err != nil {
			t.Fatal(err)
		}
	}

	stop()
	if len(started) != 1 || started[0] != path {
		t.Fatalf("started = %v, want a run for the first turn end", started)
	}
	markRunStarted(stateDir, time.Now()) // that run took the lock
	stop()
	if len(started) != 1 {
		t.Fatalf("started = %v, want no run right after one took the lock", started)
	}

	markRunStarted(stateDir, time.Now().Add(-deliver.MinResendInterval-time.Minute))
	stop()
	if len(started) != 2 {
		t.Fatalf("started = %v, want a second run once the interval passed", started)
	}
	if waits[0] || waits[1] {
		t.Errorf("waits = %v, want turn-end runs to skip when one is in progress", waits)
	}
}

func TestMarkRunStartedKeepsFileContents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, runStartedStamp)
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	markRunStarted(dir, at)
	if data, _ := os.ReadFile(path); string(data) != "data" {
		t.Errorf("contents = %q, want them kept", data)
	}
	if since := sinceRunStarted(dir, at.Add(time.Minute)); since != time.Minute {
		t.Errorf("since = %v, want 1m", since)
	}
}

// A hook killed mid-write leaves a torn last line; the next append starts on
// a line of its own, so its event is folded. Later appends add no blank line.
func TestAppendLineStartsAfterTornLine(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, "events.jsonl")
	record := func(session string) []byte {
		event, _ := json.Marshal(map[string]any{"session_id": session, "hook_event_name": "SessionStart"})
		rec := events.Record{LoggedAt: time.Now().UTC().Format(time.RFC3339), Agent: agent.ClaudeCode.Name, Event: event}
		rec.Format = events.FormatOf(rec)
		line, _ := json.Marshal(rec)
		return append(line, '\n')
	}
	torn := record("torn")
	if err := os.WriteFile(path, torn[:len(torn)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendLine(path, record("good")); err != nil {
		t.Fatal(err)
	}
	if err := appendLine(path, record("next")); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); bytes.Contains(data, []byte("\n\n")) {
		t.Errorf("log has a blank line:\n%s", data)
	}
	res, err := report.Process(report.ProcessOptions{LogPath: path, StateDir: state, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if res.Folded != 2 || len(res.Sessions) != 2 {
		t.Errorf("folded %d into %v, want the good and the next event", res.Folded, res.Sessions)
	}
}

// GitHub Copilot runs a repository's Claude Code hooks too: their log-hook
// logs its events as Copilot's.
func TestLogHookCopilotThroughClaudeHooks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	repo := initRepo(t)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	copilotPayload := `{"hook_event_name":"UserPromptSubmit","session_id":"s","timestamp":"2026-11-15T19:26:27.957Z","cwd":"` + repo + `","prompt":"hi"}`

	agents := func() []string {
		t.Helper()
		recs, err := events.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range recs {
			out = append(out, r.Agent)
		}
		return out
	}
	for _, p := range []string{copilotPayload, `{"hook_event_name":"UserPromptSubmit","session_id":"c","prompt":"hi"}`} {
		if err := runLogHook(strings.NewReader(p)); err != nil {
			t.Fatal(err)
		}
	}
	if got := agents(); !reflect.DeepEqual(got, []string{"copilot", "claude-code"}) {
		t.Errorf("agents = %v", got)
	}

	logAgent = agent.Copilot.Name
	t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })
	for _, p := range []string{copilotPayload, strings.Replace(copilotPayload, "19:26:27", "19:26:28", 1)} {
		if err := runLogHook(strings.NewReader(p)); err != nil {
			t.Fatal(err)
		}
	}
	if got := agents(); !reflect.DeepEqual(got, []string{"copilot", "claude-code", "copilot"}) {
		t.Errorf("want the later identical prompt but not the duplicate delivery; got %v", got)
	}
}

func TestLogHookCopilotFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		event      string
		command    func(string) string
		executable bool
		active     bool
	}{
		{"different event", "PreToolUse", func(string) string { return "swarmia-cli log-hook --agent copilot" }, false, false},
		{"missing absolute binary", "UserPromptSubmit", func(path string) string { return failSafeCommand(shellQuote(path), "log-hook --agent copilot") }, false, false},
		{"available absolute binary", "UserPromptSubmit", func(path string) string { return failSafeCommand(shellQuote(path), "log-hook --agent copilot") }, true, true},
		{"missing project binary", "UserPromptSubmit", func(string) string { return copilotRootedCommand("bin/swarmia-cli", "log-hook --agent copilot") }, false, false},
		{"available project binary", "UserPromptSubmit", func(string) string { return copilotRootedCommand("bin/swarmia-cli", "log-hook --agent copilot") }, true, true},
		{"missing PATH binary", "UserPromptSubmit", func(string) string { return failSafeCommand("swarmia-cli", "log-hook --agent copilot") }, false, false},
		{"available PATH binary", "UserPromptSubmit", func(string) string { return failSafeCommand("swarmia-cli", "log-hook --agent copilot") }, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initRepo(t)
			t.Setenv("CLAUDE_PROJECT_DIR", repo)
			t.Setenv("COPILOT_PROJECT_DIR", repo)
			t.Setenv("COPILOT_HOME", t.TempDir())
			t.Setenv("PATH", filepath.Join(repo, "bin"))
			path := filepath.Join(t.TempDir(), "events.jsonl")
			t.Setenv("SWARMIA_LOG_FILE", path)
			binary := filepath.Join(repo, "bin", "swarmia-cli")
			if tc.executable {
				if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			hooks := filepath.Join(repo, ".github", "hooks", "swarmia.json")
			if err := os.MkdirAll(filepath.Dir(hooks), 0o755); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(map[string]any{"hooks": map[string]any{
				tc.event: []any{map[string]any{"type": "command", "bash": tc.command(binary)}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(hooks, data, 0o644); err != nil {
				t.Fatal(err)
			}
			payload := `{"hook_event_name":"UserPromptSubmit","session_id":"s","timestamp":"2026-11-15T19:26:27Z","prompt":"hello"}`
			logAgent = agent.ClaudeCode.Name
			t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })
			if err := runLogHook(strings.NewReader(payload)); err != nil {
				t.Fatal(err)
			}
			if tc.active {
				logAgent = agent.Copilot.Name
				if err := runLogHook(strings.NewReader(payload)); err != nil {
					t.Fatal(err)
				}
			}
			recs, err := events.ReadFile(path)
			if err != nil || len(recs) != 1 || recs[0].Agent != agent.Copilot.Name {
				t.Fatalf("want exactly one Copilot event; got %+v, %v", recs, err)
			}
		})
	}
}

func TestLogHookCopilotUserScopeFallback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		event   string
		present bool
	}{
		{"different event", "PreToolUse", true},
		{"missing binary", "UserPromptSubmit", false},
		{"matching hook", "UserPromptSubmit", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initRepo(t)
			t.Setenv("CLAUDE_PROJECT_DIR", repo)
			t.Setenv("COPILOT_PROJECT_DIR", repo)
			path := filepath.Join(t.TempDir(), "events.jsonl")
			t.Setenv("SWARMIA_LOG_FILE", path)
			binary := filepath.Join(repo, "swarmia-cli")
			if tc.present {
				if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			hooks := filepath.Join(repo, ".github", "hooks", "swarmia.json")
			if err := os.MkdirAll(filepath.Dir(hooks), 0o755); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(map[string]any{"hooks": map[string]any{
				tc.event: []any{map[string]any{"bash": copilotRootedCommand("swarmia-cli", "log-hook --agent copilot")}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(hooks, data, 0o644); err != nil {
				t.Fatal(err)
			}
			payload := `{"hook_event_name":"UserPromptSubmit","session_id":"s","timestamp":"2026-11-15T19:26:27Z","prompt":"hello"}`
			logAgent, logSkipIfProjectHooks = agent.Copilot.Name, true
			t.Cleanup(func() { logAgent, logSkipIfProjectHooks = agent.ClaudeCode.Name, false })
			if err := runLogHook(strings.NewReader(payload)); err != nil {
				t.Fatal(err)
			}
			if tc.present && tc.event == "UserPromptSubmit" {
				logSkipIfProjectHooks = false
				if err := runLogHook(strings.NewReader(payload)); err != nil {
					t.Fatal(err)
				}
			}
			recs, err := events.ReadFile(path)
			if err != nil || len(recs) != 1 {
				t.Fatalf("want exactly one event; got %+v, %v", recs, err)
			}
		})
	}
}

func TestLogHookCopilotDeduplicatesAcrossFolds(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("COPILOT_PROJECT_DIR", repo)
	state := t.TempDir()
	path := filepath.Join(state, "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	payload := `{"hook_event_name":"PostToolUse","session_id":"s","timestamp":"2026-11-15T19:26:27Z","tool_use_id":"tool-1","tool_name":"Read"}`
	logAgent = agent.Copilot.Name
	t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })
	if err := runLogHook(strings.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	opts := report.ProcessOptions{LogPath: path, StateDir: state, Now: time.Now()}
	if res, err := report.Process(opts); err != nil || res.Folded != 1 {
		t.Fatalf("folded=%d, err=%v; want one event", res.Folded, err)
	}
	logAgent = agent.ClaudeCode.Name
	for _, p := range []string{
		strings.Replace(payload, "19:26:27", "19:26:28", 1),
		strings.Replace(payload, "tool-1", "tool-2", 1),
	} {
		if err := runLogHook(strings.NewReader(p)); err != nil {
			t.Fatal(err)
		}
	}
	res, err := report.Process(opts)
	if err != nil || res.Folded != 1 || len(res.Sessions) != 1 || len(res.Sessions[0].Tools) != 2 {
		t.Fatalf("want two distinct tool calls across both folds; got %+v, %v", res, err)
	}
}

func TestLogHookCopilotConcurrentDeliveries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	t.Setenv("COPILOT_PROJECT_DIR", t.TempDir())
	const payload = `{"hook_event_name":"PostToolUse","session_id":"s","timestamp":"2026-11-15T19:26:27Z","tool_use_id":"tool-1","tool_name":"Read"}`
	const count = 8
	start, done := make(chan struct{}), make(chan error, count)
	for range count {
		go func() {
			<-start
			done <- runLogHook(strings.NewReader(payload))
		}()
	}
	close(start)
	for range count {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	recs, err := events.ReadFile(path)
	if err != nil || len(recs) != 1 || recs[0].Agent != agent.Copilot.Name {
		t.Fatalf("want exactly one Copilot event; got %+v, %v", recs, err)
	}
}

func TestLogHookCopilotRetriesFailedAppend(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	t.Setenv("COPILOT_PROJECT_DIR", t.TempDir())
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := `{"hook_event_name":"UserPromptSubmit","session_id":"s","timestamp":"2026-11-15T19:26:27Z","prompt":"hello"}`
	logAgent = agent.Copilot.Name
	t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })
	if err := runLogHook(strings.NewReader(payload)); err == nil {
		t.Fatal("wanted a failed append")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	logAgent = agent.ClaudeCode.Name
	if err := runLogHook(strings.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil || len(recs) != 1 || recs[0].Agent != agent.Copilot.Name {
		t.Fatalf("want the fallback to record the event; got %+v, %v", recs, err)
	}
}

// A shell command's end whose append fails gives its snapshot back, so the
// copy of the hook that logs it instead still records the command's edits.
func TestLogHookCopilotRetriesFailedAppendWithShellChanges(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("COPILOT_PROJECT_DIR", repo)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	logAgent = agent.Copilot.Name
	t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })

	call := `"session_id":"s","timestamp":"2026-11-15T19:26:27Z","cwd":"` + repo + `","tool_use_id":"toolu_1","tool_name":"Bash","tool_input":{"command":"printf 'x\\n' > new.txt"}`
	if err := runLogHook(strings.NewReader(`{"hook_event_name":"PreToolUse",` + call + `}`)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The log can't be appended to: it's a directory for now.
	moved := path + ".moved"
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	post := `{"hook_event_name":"PostToolUse",` + call + `,"tool_result":{"result_type":"success","text_result_for_llm":"\n<shellId: 0 completed with exit code 0>"}}`
	if err := runLogHook(strings.NewReader(post)); err == nil {
		t.Fatal("wanted a failed append")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, path); err != nil {
		t.Fatal(err)
	}
	logAgent = agent.ClaudeCode.Name // the copy in the repository's Claude Code hooks
	if err := runLogHook(strings.NewReader(post)); err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil || len(recs) != 2 {
		t.Fatalf("want the start and one end; got %+v, %v", recs, err)
	}
	if end := recs[1]; len(end.Changes) != 1 || end.Changes[0].Path != "new.txt" || end.Snapshot != "" {
		t.Errorf("want the end to record new.txt; got %+v", end)
	}
}

func TestLogHookCopilotUserScopeSubagentStop(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("COPILOT_PROJECT_DIR", repo)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	hooks := filepath.Join(repo, ".github", "hooks", "swarmia.json")
	if err := os.MkdirAll(filepath.Dir(hooks), 0o755); err != nil {
		t.Fatal(err)
	}
	data := `{"hooks":{"Stop":[{"bash":"swarmia-cli log-hook --agent copilot"}]}}`
	if err := os.WriteFile(hooks, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	payload := `{"hook_event_name":"Stop","session_id":"sub","parent_agent_id":"parent","timestamp":"2026-11-15T19:26:27Z"}`
	logAgent, logSkipIfProjectHooks = agent.Copilot.Name, true
	t.Cleanup(func() { logAgent, logSkipIfProjectHooks = agent.ClaudeCode.Name, false })
	if err := runLogHook(strings.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	logSkipIfProjectHooks = false
	if err := runLogHook(strings.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil || len(recs) != 1 {
		t.Fatalf("want exactly one subagent stop; got %+v, %v", recs, err)
	}
}

func TestLogHookSkipIfProjectMatcherDoesNotMatch(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	writeSettings(t, repo, map[string]any{"hooks": map[string]any{
		"PreToolUse": []any{grp("Bash", "swarmia-cli log-hook")},
	}})
	logSkipIfProjectHooks = true
	t.Cleanup(func() { logSkipIfProjectHooks = false })
	if err := runLogHook(strings.NewReader(`{"hook_event_name":"PreToolUse","session_id":"s","tool_name":"Edit"}`)); err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil || len(recs) != 1 {
		t.Fatalf("want the user hook to log an unmatched tool; got %+v, %v", recs, err)
	}
}

// A matcher with lookahead, which Go's regexp can't parse, counts as taking
// the tool: the project's hook may log it, so the user hook stands down.
func TestLogHookSkipIfProjectMatcherUnparseable(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	writeSettings(t, repo, map[string]any{"hooks": map[string]any{
		"PreToolUse": []any{grp("^(?!Read$).*", "swarmia-cli log-hook")},
	}})
	t.Setenv("PATH", stubOnPath(t))
	logSkipIfProjectHooks = true
	t.Cleanup(func() { logSkipIfProjectHooks = false })
	if err := runLogHook(strings.NewReader(`{"hook_event_name":"PreToolUse","session_id":"s","tool_name":"Edit"}`)); err != nil {
		t.Fatal(err)
	}
	if recs, err := events.ReadFile(path); err != nil || len(recs) != 0 {
		t.Fatalf("want the user hook to stand down; got %+v, %v", recs, err)
	}
}

func TestLogHookDoesNotAttributeEditsAfterBackgroundShell(t *testing.T) {
	logAgent = agent.Copilot.Name
	t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })
	repo := initRepo(t)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)

	start := `"session_id":"s","timestamp":"t","tool_use_id":"toolu_1","tool_name":"Bash","tool_input":{"command":"npm test","mode":"async","shellId":"bg1"}`
	for _, p := range []string{
		`{"hook_event_name":"PreToolUse",` + start + `}`,
		`{"hook_event_name":"PostToolUse",` + start + `,"tool_result":{"result_type":"success","text_result_for_llm":"<command started in background with shellId: bg1>"}}`,
	} {
		if err := runLogHook(strings.NewReader(p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "human.go"), []byte("package human\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	read := `{"hook_event_name":"PostToolUse","session_id":"s","timestamp":"t","tool_use_id":"toolu_2","tool_name":"read_bash","tool_input":{"shellId":"bg1"},"tool_result":{"result_type":"success","text_result_for_llm":"\n<shellId: bg1 completed with exit code 0>"}}`
	if err := runLogHook(strings.NewReader(read)); err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil || len(recs) != 3 {
		t.Fatalf("got %d records, %v", len(recs), err)
	}
	if recs[1].Snapshot != events.SnapshotBackground || len(recs[1].Changes)+len(recs[2].Changes) != 0 {
		t.Errorf("want an unattributed background command: start=%+v poll=%+v", recs[1], recs[2])
	}
}

// Copilot's Stop payload lacks the turn's reply, and when the hook runs, the
// session's events don't have it yet: log-hook doesn't wait for it, and
// process reads it from them later.
func TestCopilotReplyReadByProcess(t *testing.T) {
	logAgent = agent.Copilot.Name
	t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	state := t.TempDir()
	path := filepath.Join(state, "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	transcript := filepath.Join(t.TempDir(), "events.jsonl")
	lines := []string{
		`{"type":"user.message","data":{"content":"fix it"}}`,
		`{"type":"assistant.message","data":{"content":"Fixed."}}`,
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		`{"hook_event_name":"UserPromptSubmit","session_id":"s","timestamp":"2026-11-15T19:26:20.000Z","prompt":"fix it"}`,
		`{"hook_event_name":"Stop","session_id":"s","timestamp":"2026-11-15T19:26:27.957Z","transcript_path":"` + transcript + `","stop_reason":"end_turn"}`,
	} {
		if err := runLogHook(strings.NewReader(p)); err != nil {
			t.Fatal(err)
		}
	}
	opts := report.ProcessOptions{LogPath: path, StateDir: state, Now: time.Now()}
	res, err := report.Process(opts)
	if err != nil || len(res.Sessions) != 1 || len(res.Sessions[0].Turns) != 1 {
		t.Fatalf("got %+v, %v", res, err)
	}
	if turn := res.Sessions[0].Turns[0]; turn.EndedAt == nil || turn.Response != "" {
		t.Fatalf("before the turn's end is in the events: %+v", turn)
	}

	// Copilot writes the turn's end, with the Stop payload's timestamp.
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"type":"hook.start","data":{"hookType":"agentStop","input":{"sessionId":"s","timestamp":1794770787957}}}` + "\n")
	f.Close()
	if res, err = report.Process(opts); err != nil || len(res.Sessions) != 1 {
		t.Fatalf("got %+v, %v", res, err)
	}
	if turn := res.Sessions[0].Turns[0]; turn.Response != "Fixed." || turn.ReplyKey != "" {
		t.Errorf("after: %+v", turn)
	}
}

// Copilot's edit names the replaced text only, which may be part of a line.
func TestLogHookCopilotEditPartOfLine(t *testing.T) {
	repo, path := cursorLab(t)
	logAgent = agent.Copilot.Name
	t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })
	file := filepath.Join(repo, "a.py")
	call := func(event, id, old, replacement string) string {
		return fmt.Sprintf(`{"hook_event_name":%q,"session_id":"s","timestamp":"2026-12-22T15:31:04Z","cwd":%s,"tool_name":"Edit","tool_use_id":%q,"tool_input":{"path":%s,"old_str":%q,"new_str":%q}}`,
			event, quoted(repo), id, quoted(file), old, replacement)
	}
	writeFile(t, file, "a = 1\nbeta = one\n")
	logEvent(t, call("PreToolUse", "u1", "beta", "BETA"))
	writeFile(t, file, "a = 1\nBETA = one\n")
	logEvent(t, call("PostToolUse", "u1", "beta", "BETA"))
	// Without the content from before, the payload has to do.
	logEvent(t, call("PostToolUse", "u2", "a = 1", "a = 2"))

	recs := readLog(t, path)
	sessions := map[string]*report.Session{}
	report.Fold(sessions, recs, "")
	s := sessions["s"]
	want := [][][]string{{{" a = 1", "+BETA = one", "-beta = one"}}, {{"+a = 2", "-a = 1"}}}
	if len(s.Edits) != 2 || !reflect.DeepEqual(s.Edits[0].Hunks, want[0]) || !reflect.DeepEqual(s.Edits[1].Hunks, want[1]) {
		t.Errorf("edits = %+v", s.Edits)
	}
	if s.EditsUnrecorded != 0 || s.ShellEdits() != 0 {
		t.Errorf("%d unrecorded, %d by a shell", s.EditsUnrecorded, s.ShellEdits())
	}
}

func copilotEdit(event, file, old, text string) string {
	return fmt.Sprintf(`{"hook_event_name":%q,"session_id":"s","timestamp":"2026-12-22T15:31:04Z","tool_name":"Edit","tool_use_id":"u","tool_input":{"path":%s,"old_str":%q,"new_str":%q},"tool_result":{"result_type":"success"}}`,
		event, quoted(file), old, text)
}

// The hook can run before the edit is in the file. If the text it replaces isn't in the
// saved content as written either, the payload is all there is.
func TestLogHookCopilotEditNotInFileYet(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.js")
	writeFile(t, file, "x\r\na\r\nb\nz\r\n") // mixed line endings
	logEvent(t, copilotEdit("PreToolUse", file, "a\nb\n", "a\nb\nc\n"))
	logEvent(t, copilotEdit("PostToolUse", file, "a\nb\n", "a\nb\nc\n"))
	if s := foldLog(t, path); len(s.Edits) != 1 || s.AILines() != 1 {
		t.Errorf("edits %+v, %d AI lines, want c", s.Edits, s.AILines())
	}
}

// Of two hooks that can't write receipts, only one finds an edit's changes. That one's
// record counts.
func TestFoldCopiesOfAnEdit(t *testing.T) {
	const at = "2026-12-22T15:31:04Z"
	for name, event := range map[string]string{
		"copilot": copilotEdit("PostToolUse", "/r/a.js", "one", "two"),
		"cursor":  desktopWrite("postToolUse", "u", "/r/a.js", "foo(two)\n"),
	} {
		with := events.Record{LoggedAt: at, Agent: name, Format: 3, Event: json.RawMessage(event),
			Changes: []events.FileChange{{Path: "a.js", Hunks: [][]string{{"+foo(two)"}}}}}
		without := with
		without.Changes = nil
		if name == "cursor" {
			without.Snapshot = events.SnapshotNoOriginal
		}
		for _, recs := range [][]events.Record{{with, without}, {without, with}} {
			sessions := map[string]*report.Session{}
			report.Fold(sessions, recs, "/r")
			if s := sessions["s"]; len(s.Tools) != 1 || len(s.Edits) != 1 || s.AILines() != 1 || s.EditsUnrecorded != 0 {
				t.Errorf("%s: %d tool calls, %d unrecorded, edits %+v", name, len(s.Tools), s.EditsUnrecorded, s.Edits)
			}
		}
	}
}
