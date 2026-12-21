package agent

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/swarmia/swarmia-cli/internal/gitrepo"
)

func TestLookup(t *testing.T) {
	if Lookup("codex") != Codex || Lookup("claude-code") != ClaudeCode || Lookup("cursor") != nil {
		t.Error("Lookup")
	}
	if OfRecord("") != ClaudeCode || OfRecord("codex") != Codex || OfRecord("cursor") != nil {
		t.Error("OfRecord")
	}
}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		agent   *Agent
		payload string
		want    Event
	}{
		{"claude prompt", ClaudeCode,
			`{"hook_event_name":"UserPromptSubmit","session_id":"s","transcript_path":"/t.jsonl","prompt":"hi"}`,
			Event{Name: "UserPromptSubmit", SessionID: "s", TranscriptPath: "/t.jsonl", Prompt: "hi"}},
		{"claude task notification", ClaudeCode,
			`{"hook_event_name":"UserPromptSubmit","prompt":"<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n</task-notification>\n"}`,
			Event{Name: "UserPromptSubmit", Prompt: "<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n</task-notification>\n", Injected: true}},
		{"claude subagent report, then a notification", ClaudeCode,
			`{"hook_event_name":"UserPromptSubmit","prompt":"<agent-message from=\"a1\">\n  done\n</agent-message>\n<task-notification>x</task-notification>"}`,
			Event{Name: "UserPromptSubmit", Prompt: "<agent-message from=\"a1\">\n  done\n</agent-message>\n<task-notification>x</task-notification>", Injected: true}},
		{"claude prompt quoting a notification", ClaudeCode,
			`{"hook_event_name":"UserPromptSubmit","prompt":"why this?\n<task-notification>x</task-notification>"}`,
			Event{Name: "UserPromptSubmit", Prompt: "why this?\n<task-notification>x</task-notification>"}},
		{"codex has no injected prompts", Codex,
			`{"hook_event_name":"UserPromptSubmit","prompt":"<task-notification>x</task-notification>"}`,
			Event{Name: "UserPromptSubmit", Prompt: "<task-notification>x</task-notification>"}},
		{"system reminder cut from a prompt", ClaudeCode,
			`{"hook_event_name":"UserPromptSubmit","prompt":"\n<system-reminder>\nYou are operating in an isolated workspace.\nWorkspace path: /src/app-wt\n</system-reminder>\nfix the send failures"}`,
			Event{Name: "UserPromptSubmit", Prompt: "fix the send failures"}},
		{"system reminders cut from the middle, in any agent", Codex,
			`{"hook_event_name":"UserPromptSubmit","prompt":"look at this:\n<system-reminder>a</system-reminder>\n<system-reminder id=\"2\">b</system-reminder> and fix it"}`,
			Event{Name: "UserPromptSubmit", Prompt: "look at this:\nand fix it"}},
		{"a prompt of system reminders alone is injected", ClaudeCode,
			`{"hook_event_name":"UserPromptSubmit","prompt":"<system-reminder>\nWorkspace path: /src/app-wt\n</system-reminder>\n"}`,
			Event{Name: "UserPromptSubmit", Injected: true}},
		{"an unclosed system reminder is kept", ClaudeCode,
			`{"hook_event_name":"UserPromptSubmit","prompt":"what does <system-reminder> do?"}`,
			Event{Name: "UserPromptSubmit", Prompt: "what does <system-reminder> do?"}},
		{"claude edit", ClaudeCode,
			`{"hook_event_name":"PostToolUse","session_id":"s","tool_name":"Edit","tool_use_id":"t1","tool_input":{"file_path":"/r/a.go"}}`,
			Event{Name: "PostToolUse", SessionID: "s", Tool: Tool{Name: "Edit", UseID: "t1", File: "/r/a.go", Edits: true, Status: StatusOK}}},
		{"claude shell", ClaudeCode,
			`{"hook_event_name":"PreToolUse","session_id":"s","tool_name":"Bash","tool_use_id":"t2","tool_input":{"command":"ls"}}`,
			Event{Name: "PreToolUse", SessionID: "s", Tool: Tool{Name: "Bash", UseID: "t2", Command: "ls", Shell: true}}},
		{"claude shell, nonzero exit counted as success", ClaudeCode,
			`{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"grep x f"},"tool_response":{"stdout":"","interrupted":false,"returnCodeInterpretation":"No matches found"}}`,
			Event{Name: "PostToolUse", Tool: Tool{Name: "Bash", Command: "grep x f", Shell: true, Status: StatusOK}}},
		{"claude shell interrupted", ClaudeCode,
			`{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"sleep 9"},"tool_response":{"stdout":"","interrupted":true}}`,
			Event{Name: "PostToolUse", Tool: Tool{Name: "Bash", Command: "sleep 9", Shell: true, Status: StatusInterrupted}}},
		{"claude shell failed", ClaudeCode,
			`{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_input":{"command":"make"},"error":"Exit code 2\nmake: *** [test] Error 1","is_interrupt":false}`,
			Event{Name: "PostToolUseFailure", Tool: Tool{Name: "Bash", Command: "make", Shell: true, Status: StatusFailed, ExitCode: ptr(2)}}},
		{"claude shell failed without an exit code", ClaudeCode,
			`{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_input":{"command":"make"},"error":"Command timed out"}`,
			Event{Name: "PostToolUseFailure", Tool: Tool{Name: "Bash", Command: "make", Shell: true, Status: StatusFailed}}},
		{"claude shell interrupted by the user", ClaudeCode,
			`{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_input":{"command":"make"},"error":"Exit code 130","is_interrupt":true}`,
			Event{Name: "PostToolUseFailure", Tool: Tool{Name: "Bash", Command: "make", Shell: true, Status: StatusInterrupted, ExitCode: ptr(130)}}},
		{"claude edit failed: not a shell, so no exit code", ClaudeCode,
			`{"hook_event_name":"PostToolUseFailure","tool_name":"Edit","tool_input":{"file_path":"/r/a.go"},"error":"Exit code 1"}`,
			Event{Name: "PostToolUseFailure", Tool: Tool{Name: "Edit", File: "/r/a.go", Edits: true, Status: StatusFailed}}},
		{"claude skill: its name, not its arguments", ClaudeCode,
			`{"hook_event_name":"PostToolUse","tool_name":"Skill","tool_input":{"skill":"db-migration","args":"add a column"},"tool_response":{"success":true,"commandName":"db-migration"}}`,
			Event{Name: "PostToolUse", Tool: Tool{Name: "Skill", Skill: "db-migration", Status: StatusOK}}},
		{"claude skill named in command (earlier versions)", ClaudeCode,
			`{"hook_event_name":"PostToolUse","tool_name":"Skill","tool_input":{"command":"pdf"},"tool_response":{"success":true}}`,
			Event{Name: "PostToolUse", Tool: Tool{Name: "Skill", Skill: "pdf", Status: StatusOK}}},
		{"another agent's tool named Skill isn't a skill", Codex,
			`{"hook_event_name":"PostToolUse","tool_name":"Skill","tool_input":{"skill":"x","command":"y"}}`,
			Event{Name: "PostToolUse", Tool: Tool{Name: "Skill", Command: "y"}}},
		{"a skill field on another tool isn't a skill", ClaudeCode,
			`{"hook_event_name":"PostToolUse","tool_name":"mcp__x__y","tool_input":{"skill":"z"}}`,
			Event{Name: "PostToolUse", Tool: Tool{Name: "mcp__x__y", Status: StatusOK}}},
		{"codex patch: its command is the patch", Codex,
			`{"hook_event_name":"PostToolUse","session_id":"s","model":"gpt","tool_name":"apply_patch","tool_input":{"command":"*** Begin Patch"}}`,
			Event{Name: "PostToolUse", SessionID: "s", Model: "gpt", Tool: Tool{Name: "apply_patch", Edits: true}}},
		{"codex argv command", Codex,
			`{"hook_event_name":"PostToolUse","session_id":"s","tool_name":"mcp","tool_input":{"command":["a","b"]}}`,
			Event{Name: "PostToolUse", SessionID: "s", Tool: Tool{Name: "mcp"}}},
	} {
		got, ok := tc.agent.Parse([]byte(tc.payload))
		if !ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, %v; want %+v", tc.name, got, ok, tc.want)
		}
	}
	if _, ok := ClaudeCode.Parse([]byte(`"not an object"`)); ok {
		t.Error("parsed a JSON string")
	}
}

func ptr(n int) *int { return &n }

// Claude Code's project is the directory it passes, with its local file at
// the repository root too; Codex's is the enclosing repository, wherever in it
// the session runs.
func TestProjectHooksFiles(t *testing.T) {
	root := fakeRepo(t)
	sub := mkdir(t, root, "pkg")
	repo, err := gitrepo.Find(sub)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		filepath.Join(sub, ".claude", "settings.json"),
		filepath.Join(root, ".claude", "settings.local.json"),
		filepath.Join(sub, ".claude", "settings.local.json"),
	}
	if got := ClaudeCode.ProjectHooksFiles(sub, repo); !reflect.DeepEqual(got, want) {
		t.Errorf("Claude Code, in a subdirectory: %q", got)
	}
	want = []string{filepath.Join(root, ".claude", "settings.json"), filepath.Join(root, ".claude", "settings.local.json")}
	if got := ClaudeCode.ProjectHooksFiles(root, repo); !reflect.DeepEqual(got, want) {
		t.Errorf("Claude Code, at the root: %q", got)
	}
	if got := Codex.ProjectHooksFiles(sub, repo); !reflect.DeepEqual(got, []string{filepath.Join(root, ".codex", "hooks.json")}) {
		t.Errorf("Codex: %q", got)
	}
	if got := Codex.ProjectHooksFiles("/r/pkg", gitrepo.Repo{}); got != nil {
		t.Errorf("Codex outside a repository: %q", got)
	}
}

// Claude Code keeps the local file at the repository root, and in a linked
// worktree at the main checkout's root, except outside a repository and when
// that root is the home directory.
func TestLocalHooksDir(t *testing.T) {
	main := fakeRepo(t)
	sub := mkdir(t, main, "pkg")
	wt := fakeWorktree(t, main, "wt")
	wtSub := mkdir(t, wt, "pkg")
	plain := canonical(t, t.TempDir())
	for _, dir := range []string{main, sub, wt, wtSub} {
		repo, err := gitrepo.Find(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := LocalHooksDir(dir, repo); got != main {
			t.Errorf("%s: %s, want %s", dir, got, main)
		}
	}
	if got := LocalHooksDir(plain, gitrepo.Repo{}); got != plain {
		t.Errorf("outside a repository: %s", got)
	}
	if got, want := ClaudeCode.LocalHooksFiles(wtSub), []string{
		filepath.Join(main, ".claude", "settings.local.json"),
		filepath.Join(wtSub, ".claude", "settings.local.json"),
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("LocalHooksFiles in a worktree: %q", got)
	}
	if got, _ := ClaudeCode.HooksFile(wtSub, ScopeLocal); got != filepath.Join(main, ".claude", "settings.local.json") {
		t.Errorf("HooksFile local in a worktree: %s", got)
	}

	t.Setenv("HOME", main)
	repo, _ := gitrepo.Find(sub)
	if got := LocalHooksDir(sub, repo); got != sub {
		t.Errorf("repository at home: %s", got)
	}
}

func TestOwnedByUser(t *testing.T) {
	if !ownedByUser(t.TempDir()) || !ownedByUser(filepath.Join(t.TempDir(), "missing")) {
		t.Error("own directory or missing entry not counted as the user's")
	}
	if os.Getuid() != 0 && ownedByUser("/") {
		t.Error("/ counted as the user's")
	}
}

// fakeRepo is a directory with an empty .git directory, which is all
// gitrepo.Find looks for.
func fakeRepo(t *testing.T) string {
	t.Helper()
	root := canonical(t, t.TempDir())
	mkdir(t, root, ".git")
	return root
}

// fakeWorktree is a linked worktree of main, laid out as git worktree add does.
func fakeWorktree(t *testing.T, main, name string) string {
	t.Helper()
	gitDir := mkdir(t, main, ".git", "worktrees", name)
	if err := os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wt := canonical(t, t.TempDir())
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return wt
}

func mkdir(t *testing.T, parts ...string) string {
	t.Helper()
	dir := filepath.Join(parts...)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func canonical(t *testing.T, dir string) string {
	t.Helper()
	c, err := gitrepo.Canonical(dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestHooksFile(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "/home/me/.claude")
	t.Setenv("CODEX_HOME", "/home/me/.codex")
	for _, tc := range []struct {
		agent *Agent
		scope Scope
		want  string
	}{
		{ClaudeCode, ScopeProject, "/r/.claude/settings.json"},
		{ClaudeCode, ScopeLocal, "/r/.claude/settings.local.json"},
		{ClaudeCode, ScopeUser, "/home/me/.claude/settings.json"},
		{Codex, ScopeProject, "/r/.codex/hooks.json"},
		{Codex, ScopeUser, "/home/me/.codex/hooks.json"},
	} {
		if got, err := tc.agent.HooksFile("/r", tc.scope); err != nil || got != tc.want {
			t.Errorf("%s %s: %q, %v", tc.agent.Name, tc.scope, got, err)
		}
	}
	var noScope *NoScopeError
	if _, err := Codex.HooksFile("/r", ScopeLocal); !errors.As(err, &noScope) {
		t.Errorf("Codex local scope: %v", err)
	}
}
