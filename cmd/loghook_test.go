package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/fslock"
	"github.com/swarmia/swarmia-cli/internal/report"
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
	t.Setenv("SWARMIA_LOG_FILE", filepath.Join(t.TempDir(), "events.jsonl"))
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	t.Cleanup(func() {
		startBackgroundProcess = func(string, bool) {}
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
	if err := runLogHook(strings.NewReader(`{"hook_event_name":"Stop"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("logged although the repository has its own Codex log-hook")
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

// Copilot's Stop payload lacks the turn's reply; log-hook reads it from the
// session's events.
func TestLogHookReadsCopilotReply(t *testing.T) {
	logAgent = agent.Copilot.Name
	t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	transcript := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(transcript, []byte(strings.Join([]string{
		`{"type":"user.message","data":{"content":"fix it"}}`,
		`{"type":"assistant.message","data":{"content":"Fixed."}}`,
		`{"type":"hook.start","data":{"hookType":"agentStop"}}`,
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stop := `{"hook_event_name":"Stop","session_id":"s","timestamp":"t","transcript_path":"` + transcript + `","stop_reason":"end_turn"}`
	if err := runLogHook(strings.NewReader(stop)); err != nil {
		t.Fatal(err)
	}
	recs, err := events.ReadFile(path)
	if err != nil || len(recs) != 1 || recs[0].Response != "Fixed." {
		t.Fatalf("records = %+v, %v", recs, err)
	}
}
