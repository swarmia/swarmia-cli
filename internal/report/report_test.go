package report

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
)

var t0 = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

// fixture is a repository plus a log of one agent session in it.
type fixture struct {
	t    *testing.T
	root string
	recs []events.Record
}

func newFixture(t *testing.T) *fixture {
	return newFixtureAt(t, t.TempDir())
}

// newFixtureAt makes the repository in dir, creating it if needed.
func newFixtureAt(t *testing.T, dir string) *fixture {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, root: dir}
	f.git(t0.Add(-time.Hour), "me@example.com", "init", "-q", "-b", "main")
	return f
}

// git runs git with author/committer identity and dates pinned to at.
func (f *fixture) git(at time.Time, email string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", f.root}, args...)...)
	date := at.Format(time.RFC3339)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=dev", "GIT_AUTHOR_EMAIL="+email, "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME=dev", "GIT_COMMITTER_EMAIL="+email, "GIT_COMMITTER_DATE="+date,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) write(path, content string) {
	f.t.Helper()
	full := filepath.Join(f.root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) commit(at time.Time, email, msg string, files map[string]string) string {
	f.t.Helper()
	for p, c := range files {
		f.write(p, c)
		f.git(at, email, "add", p)
	}
	f.git(at, email, "commit", "-q", "-m", msg)
	return f.git(at, email, "rev-parse", "HEAD")
}

// log appends a hook event to the session log.
func (f *fixture) log(at time.Time, event map[string]any) {
	f.t.Helper()
	event["session_id"] = "sess-1"
	raw, err := json.Marshal(event)
	if err != nil {
		f.t.Fatal(err)
	}
	f.recs = append(f.recs, events.Record{
		LoggedAt: at.Format(time.RFC3339),
		Git:      &events.Git{Root: f.root},
		Event:    raw,
	})
}

func (f *fixture) agentWrite(at time.Time, path, content string, original any) {
	f.log(at, map[string]any{
		"hook_event_name": "PostToolUse", "tool_name": "Write",
		"tool_input":    map[string]any{"file_path": filepath.Join(f.root, path), "content": content},
		"tool_response": map[string]any{"originalFile": original},
	})
}

func lines(n int, format string) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, format+"\n", i)
	}
	return b.String()
}

func classesOf(file File) map[attribution.Class]int {
	return map[attribution.Class]int{
		attribution.Exact:      file.Count(attribution.Exact),
		attribution.Normalized: file.Count(attribution.Normalized),
		attribution.Modified:   file.Count(attribution.Modified),
	}
}

func TestBuildAttributesSessionToCommits(t *testing.T) {
	f := newFixture(t)
	base := lines(10, "var existing%d = compute(%d)")
	f.commit(t0.Add(-30*time.Minute), "me@example.com", "base", map[string]string{"app.go": base})
	// An older commit by me, before the session: must not be considered.
	f.commit(t0.Add(-10*time.Minute), "me@example.com", "before session", map[string]string{"old.go": "package old\n"})

	f.log(t0, map[string]any{"hook_event_name": "SessionStart", "model": "claude-test"})
	f.log(t0.Add(time.Second), map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "add helpers"})
	// Claude Code submits a background task's notification as a prompt: not
	// the person's.
	f.log(t0.Add(2*time.Second), map[string]any{"hook_event_name": "UserPromptSubmit",
		"prompt": "<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n</task-notification>"})

	// The agent appends five functions to app.go...
	agentCode := lines(5, "func helper%d() string { return \"helper result\" }")
	f.agentWrite(t0.Add(10*time.Second), "app.go", base+agentCode, base)
	// ...creates new.go...
	newFile := "package app\n\nfunc NewThing(name string) *Thing {\n\treturn &Thing{Name: name, Created: time.Now()}\n}\n"
	f.agentWrite(t0.Add(20*time.Second), "new.go", newFile, nil)
	// ...and writes wip.go, which is never committed.
	f.agentWrite(t0.Add(30*time.Second), "wip.go", lines(3, "func unfinished%d() { panic(\"todo: finish this\") }"), nil)
	// It ends the turn with a reply. A stop hook makes it go on, so the turn
	// ends at the next Stop, which (as from older agents) has no reply.
	f.log(t0.Add(40*time.Second), map[string]any{"hook_event_name": "Stop", "last_assistant_message": "Added five helpers."})
	f.log(t0.Add(41*time.Second), map[string]any{"hook_event_name": "Stop", "stop_hook_active": true})
	// A background task finishing after the turn starts one of its own.
	f.log(t0.Add(45*time.Second), map[string]any{"hook_event_name": "UserPromptSubmit",
		"prompt": "<task-notification>\n<task-id>b2</task-id>\n<status>completed</status>\n</task-notification>"})
	f.log(t0.Add(50*time.Second), map[string]any{"hook_event_name": "Stop", "last_assistant_message": "The build passed."})

	// I commit app.go with one helper tweaked, plus new.go reformatted; then
	// push it.
	tweaked := strings.Replace(agentCode, `func helper3() string { return "helper result" }`, `func helper3() string { return "helper result, tweaked" }`, 1)
	reformatted := strings.Replace(newFile, "\treturn", "    return", 1)
	first := f.commit(t0.Add(time.Minute), "me@example.com", "Add helpers", map[string]string{
		"app.go": base + tweaked,
		"new.go": reformatted,
	})
	remote := filepath.Join(t.TempDir(), "remote.git")
	f.git(t0, "me@example.com", "init", "-q", "--bare", remote)
	f.git(t0, "me@example.com", "remote", "add", "origin", remote)
	f.git(t0, "me@example.com", "push", "-q", "origin", "main")

	// A teammate's commit touching app.go: filtered out by author.
	f.commit(t0.Add(2*time.Minute), "other@example.com", "teammate", map[string]string{"app.go": base + tweaked + "var teammate = 1\n"})
	// My later local commit re-touching app.go only adds a line of my own; the
	// agent's lines it carries along were introduced earlier, not here.
	second := f.commit(t0.Add(3*time.Minute), "me@example.com", "Mine", map[string]string{"app.go": base + tweaked + "var teammate = 1\nvar mine = 2\n"})

	sessions, err := Build(f.recs, Options{FallbackRoot: f.root, AuthorEmail: emailIs("me@example.com")})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("got %d sessions, want 1", len(sessions))
	}
	s := sessions[0]
	if s.Model != "claude-test" || s.PromptCount() != 1 || len(s.Edits) != 3 {
		t.Errorf("session metadata: model=%q prompts=%d edits=%d", s.Model, s.PromptCount(), len(s.Edits))
	}
	// The first background task's notification arrives mid-turn: part of it.
	end, end2 := t0.Add(41*time.Second), t0.Add(50*time.Second)
	if want := []Turn{
		{At: t0.Add(time.Second), Text: "add helpers", EndedAt: &end, Response: "Added five helpers."},
		{At: t0.Add(45 * time.Second), Automatic: true, EndedAt: &end2, Response: "The build passed."},
	}; !reflect.DeepEqual(s.Turns, want) {
		t.Errorf("turns = %+v, want %+v", s.Turns, want)
	}
	if want := 5 + 4 + 3; s.AILines() != want { // new.go has 4 non-blank lines
		t.Errorf("AILines = %d, want %d", s.AILines(), want)
	}

	if len(s.Commits()) != 1 {
		t.Fatalf("commits = %+v; want only %s (not %s, the teammate's, or pre-session ones)", s.Commits(), first[:7], second[:7])
	}
	c := s.Commits()[0]
	if c.SHA != first || !c.Pushed {
		t.Errorf("commit %s pushed=%v, want %s pushed", c.SHA[:7], c.Pushed, first[:7])
	}
	got := map[string]map[attribution.Class]int{}
	for _, file := range c.Files {
		got[file.Path] = classesOf(file)
	}
	want := map[string]map[attribution.Class]int{
		"app.go": {attribution.Exact: 4, attribution.Normalized: 0, attribution.Modified: 1},
		"new.go": {attribution.Exact: 3, attribution.Normalized: 1, attribution.Modified: 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("attribution = %v, want %v", got, want)
	}
	// The agent's app.go lines are 11–15 in the commit.
	if lines := c.Files[0].Lines; lines[0].Start != 11 || lines[len(lines)-1].End != 15 {
		t.Errorf("app.go lines = %v, want 11..15", lines)
	}
	if c.Survived() != 4+4 {
		t.Errorf("Survived = %d, want 8", c.Survived())
	}

	// Without the author filter, the later commits are scanned but still get
	// nothing: they didn't introduce the agent's lines.
	all, err := Build(f.recs, Options{FallbackRoot: f.root})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(all[0].Commits()); n != 1 {
		t.Errorf("without author filter: %d commits, want 1", n)
	}
}

// A commit and its rebased copy, both reachable, each hold the agent's lines,
// but the session's survived total counts each line once.
func TestSurvivedCountsLinesOnceAcrossCommits(t *testing.T) {
	f := newFixture(t)
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	content := "package x\n\nfunc A() string { return compute(\"a\") }\nfunc B() string { return compute(\"b\") }\n"
	f.agentWrite(t0, "x.go", content, nil)
	first := f.commit(t0.Add(time.Minute), "me@example.com", "Add x", map[string]string{"x.go": content})
	f.git(t0.Add(2*time.Minute), "me@example.com", "checkout", "-q", "-b", "rebased", "HEAD~1")
	f.commit(t0.Add(2*time.Minute), "me@example.com", "Unrelated", map[string]string{"README": "hello\n"})
	second := f.commit(t0.Add(2*time.Minute), "me@example.com", "Add x", map[string]string{"x.go": content})

	sessions, err := Build(f.recs, Options{FallbackRoot: f.root})
	if err != nil {
		t.Fatal(err)
	}
	s := sessions[0]
	if len(s.Commits()) != 2 {
		t.Fatalf("commits = %+v, want %s and %s", s.Commits(), first[:7], second[:7])
	}
	for _, c := range s.Commits() {
		if c.Survived() != 3 {
			t.Errorf("%s: Survived = %d, want 3", c.SHA[:7], c.Survived())
		}
	}
	all := s.Survived(func(Commit) bool { return true })
	if all != 3 || s.AILines() != 3 {
		t.Errorf("session survived = %d of %d AI lines, want 3 of 3", all, s.AILines())
	}
	if got := s.Survived(func(c Commit) bool { return c.SHA == second }); got != 3 {
		t.Errorf("survived in %s alone = %d, want 3", second[:7], got)
	}
}

// Lines the agent wrote and then replaced itself don't count toward AILines.
func TestAILinesExcludesSelfReplacedLines(t *testing.T) {
	f := newFixture(t)
	f.agentWrite(t0, "x.go", "func a() { return firstVersion() }\nfunc b() { return keep() }\n", nil)
	f.agentWrite(t0.Add(time.Second), "x.go", "func a() { return secondVersion() }\nfunc b() { return keep() }\n",
		"func a() { return firstVersion() }\nfunc b() { return keep() }\n")
	sessions, err := Build(f.recs, Options{FallbackRoot: f.root})
	if err != nil {
		t.Fatal(err)
	}
	if got := sessions[0].AILines(); got != 2 {
		t.Errorf("AILines = %d, want 2 (secondVersion + keep)", got)
	}
}

// A shell command that reformats the agent's lines doesn't take them off the count.
func TestShellReformatKeepsAILines(t *testing.T) {
	s := &Session{AILinesByRoot: map[string]map[string]int{}}
	add := func(shell bool, hunk ...string) {
		s.addEdit(Edit{Root: "/r", Path: "a.js", Hunks: [][]string{hunk}, ViaShell: shell}, "", false)
	}
	add(false, "+a=1", "+b=1")
	add(true, " a = 1;", " b = 1;", "+extra = 1;", "-a=1", "-b=1")
	if n := s.AILines(); n != 3 {
		t.Errorf("AI lines = %d, want 3", n)
	}
	add(false, "+extra = 2;", "-extra = 1;")
	if n := s.AILines(); n != 3 {
		t.Errorf("after the agent replaced one: %d, want 3", n)
	}
	add(false, "+a = 2;", "-a = 1;") // as the formatter left it
	if n := s.AILines(); n != 3 {
		t.Errorf("after the agent replaced a reformatted one: %d, want 3", n)
	}
	add(false, "+a = 3;", "-a = 2;", "-human = 1")
	if n := s.AILines(); n != 3 {
		t.Errorf("after the agent replaced its own and another's: %d, want 3", n)
	}
}

func TestRanges(t *testing.T) {
	in := []attribution.LineMatch{
		{Line: 1, Class: attribution.Exact}, {Line: 2, Class: attribution.Exact},
		{Line: 3, Class: attribution.Modified}, {Line: 5, Class: attribution.Modified},
	}
	want := []Range{{1, 2, attribution.Exact}, {3, 3, attribution.Modified}, {5, 5, attribution.Modified}}
	if got := Ranges(in); !reflect.DeepEqual(got, want) {
		t.Errorf("Ranges = %v, want %v", got, want)
	}
}

// Lines a shell command wrote (recorded as changes on the record that ended
// it) are attributed like the agent's own edits.
func TestBuildAttributesShellCommandChanges(t *testing.T) {
	f := newFixture(t)
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	raw, _ := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUse", "session_id": "sess-1", "tool_name": "Bash",
		"tool_input": map[string]any{"command": "./codegen.sh"},
	})
	f.recs = append(f.recs, events.Record{
		LoggedAt: t0.Format(time.RFC3339),
		Git:      &events.Git{Root: f.root},
		Event:    raw,
		Changes: []events.FileChange{{Path: "gen/api.go", Hunks: [][]string{
			{"+package gen", "+", "+func Generated() string { return \"generated value\" }"},
		}}},
	})
	sha := f.commit(t0.Add(time.Minute), "me@example.com", "codegen", map[string]string{
		"gen/api.go": "package gen\n\nfunc Generated() string { return \"generated value\" }\n",
	})

	sessions, err := Build(f.recs, Options{FallbackRoot: f.root})
	if err != nil {
		t.Fatal(err)
	}
	s := sessions[0]
	if len(s.Edits) != 1 || s.ShellEdits() != 1 || s.AILines() != 2 {
		t.Errorf("edits=%d shell=%d ailines=%d, want 1, 1, 2", len(s.Edits), s.ShellEdits(), s.AILines())
	}
	if len(s.Commits()) != 1 || s.Commits()[0].SHA != sha || s.Commits()[0].Survived() != 2 {
		t.Errorf("commits = %+v, want %s with 2 lines", s.Commits(), sha[:7])
	}
}

// The reflog makes a commit made here under a different email the user's,
// while a fetched commit by someone else with the very same content isn't.
func TestOwnCommitsUseTheReflog(t *testing.T) {
	f := newFixture(t)
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	code := lines(3, "func reflogged%d() string { return \"written by the agent\" }")
	f.agentWrite(t0, "mine.go", code, nil)
	f.agentWrite(t0, "theirs.go", code, nil)

	// I commit mine.go with my work email in this repo's config.
	local := f.commit(t0.Add(time.Minute), "me@work.example.com", "with another email", map[string]string{"mine.go": code})

	// A teammate commits theirs.go in their own clone; I fetch it.
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	theirs := &fixture{t: t, root: filepath.Join(dir, "theirs")}
	f.git(t0, "me@example.com", "clone", "-q", f.root, theirs.root)
	fetched := theirs.commit(t0.Add(2*time.Minute), "teammate@example.com", "teammate", map[string]string{"theirs.go": code})
	f.git(t0, "me@example.com", "fetch", "-q", theirs.root, "main:refs/remotes/teammate/main")

	sessions, err := Build(f.recs, Options{FallbackRoot: f.root, AuthorEmail: emailIs("me@example.com")})
	if err != nil {
		t.Fatal(err)
	}
	var shas []string
	for _, c := range sessions[0].Commits() {
		shas = append(shas, c.SHA)
	}
	if len(shas) != 1 || shas[0] != local {
		t.Errorf("commits = %v, want only the local one %s (not fetched %s)", shas, local[:7], fetched[:7])
	}
}

// A commit rebased after a later session's edit holds the pre-edit lines;
// the later session (which only renamed them) must not be credited with them.
func TestRebasedCommitIsNotCreditedToALaterEditor(t *testing.T) {
	f := newFixture(t)
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	original := strings.Join([]string{
		`import { describe, expect, it } from "vitest";`,
		`import { isSecureURL } from "../src";`,
		``,
		`describe("isSecureURL", () => {`,
		`  it("accepts https and wss URLs", () => {`,
		`    expect(isSecureURL("https://example.com")).toBe(true);`,
		`    expect(isSecureURL("wss://example.com/socket")).toBe(true);`,
		`  });`,
		`  it("rejects other protocols", () => {`,
		`    expect(isSecureURL("http://example.com")).toBe(false);`,
		`    expect(isSecureURL("ftp://files.example.com")).toBe(false);`,
		`  });`,
		`});`,
	}, "\n") + "\n"
	renamed := strings.ReplaceAll(original, "isSecureURL", "hasSecureProtocol")

	// Session 1 writes it; the developer commits it.
	f.agentWrite(t0, "utils.ts", original, nil)
	f.commit(t0.Add(time.Minute), "me@example.com", "Add isSecureURL", map[string]string{"utils.ts": original})

	// Session 2 renames it (edits after that commit).
	raw, _ := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUse", "session_id": "sess-2", "tool_name": "Write",
		"tool_input":    map[string]any{"file_path": filepath.Join(f.root, "utils.ts"), "content": renamed},
		"tool_response": map[string]any{"originalFile": original},
	})
	f.recs = append(f.recs, events.Record{LoggedAt: t0.Add(2 * time.Minute).Format(time.RFC3339), Git: &events.Git{Root: f.root}, Event: raw})

	// The developer rebases the first commit onto a teammate's work, which
	// gives it a committer date after session 2's edit.
	f.git(t0.Add(3*time.Minute), "me@example.com", "checkout", "-q", "-b", "teammate", "HEAD~1")
	f.commit(t0.Add(3*time.Minute), "teammate@example.com", "teammate", map[string]string{"team.txt": "x\n"})
	f.git(t0.Add(4*time.Minute), "me@example.com", "checkout", "-q", "main")
	f.git(t0.Add(4*time.Minute), "me@example.com", "rebase", "-q", "teammate")
	rebased := f.git(t0, "me@example.com", "rev-parse", "HEAD")

	sessions, err := Build(f.recs, Options{FallbackRoot: f.root, AuthorEmail: emailIs("me@example.com")})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		for _, c := range s.Commits() {
			if s.ID == "sess-2" && c.SHA == rebased {
				t.Errorf("session 2 credited with %v in the rebased commit, which predates its rename", c.Files)
			}
		}
	}
}

// A Codex session: the agent comes from the record, the model from any event,
// and apply_patch edits (paths relative to the session's cwd) are attributed.
func TestBuildAttributesCodexPatch(t *testing.T) {
	f := newFixture(t)
	base := lines(10, "export const existing%d = compute(%d);")
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"src/app.ts": base})
	logCodex := func(at time.Time, event map[string]any) {
		f.log(at, event)
		f.recs[len(f.recs)-1].Agent = agent.Codex.Name
	}
	logCodex(t0, map[string]any{"hook_event_name": "SessionStart", "model": "gpt-test", "cwd": f.root})
	logCodex(t0.Add(time.Second), map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "add helpers", "model": "gpt-test"})
	patch := "*** Begin Patch\n*** Update File: app.ts\n@@\n export const existing9 = compute(9);\n export const existing10 = compute(10);\n+export function helperOne(name: string) { return name.trim(); }\n+export function helperTwo(n: number) { return n * 2 + 1; }\n*** Add File: util/new.ts\n+export const created = makeThing('created by codex');\n*** End Patch"
	logCodex(t0.Add(10*time.Second), map[string]any{
		"hook_event_name": "PostToolUse", "tool_name": "apply_patch", "cwd": filepath.Join(f.root, "src"),
		"tool_input": map[string]any{"command": patch},
	})
	f.commit(t0.Add(time.Minute), "me@example.com", "helpers", map[string]string{
		"src/app.ts":      base + "export function helperOne(name: string) { return name.trim(); }\nexport function helperTwo(n: number) { return n * 2 + 1; }\n",
		"src/util/new.ts": "export const created = makeThing(\"created by codex\");\n",
	})

	sessions, err := Build(f.recs, Options{FallbackRoot: f.root})
	if err != nil {
		t.Fatal(err)
	}
	s := sessions[0]
	if s.Agent != "codex" || s.Model != "gpt-test" {
		t.Errorf("agent %q, model %q", s.Agent, s.Model)
	}
	if len(s.Tools) != 1 || s.Tools[0].Command != "" || s.Tools[0].File != filepath.Join(f.root, "src", "app.ts") {
		t.Errorf("tools = %+v", s.Tools)
	}
	if s.AILines() != 3 {
		t.Errorf("ai lines = %d, want 3", s.AILines())
	}
	if len(s.Commits()) != 1 || s.Commits()[0].Survived() != 3 {
		t.Errorf("commits = %+v, want one with 3 lines", s.Commits())
	}
}

// shellRecord is a record of a shell command's start or end (event), marked
// with why its changes weren't looked for, if they weren't.
func shellRecord(event, id, marker string) events.Record {
	return events.Record{LoggedAt: t0.Format(time.RFC3339), Snapshot: marker,
		Event: json.RawMessage(`{"hook_event_name":"` + event + `","session_id":"s","tool_name":"Bash","tool_use_id":"` + id + `"}`)}
}

// Shell commands whose snapshot ran out of time or failed are counted, so a
// gap in a session's shell edits shows; read-only ones aren't gaps.
func TestFoldCountsUnrecordedShellCommands(t *testing.T) {
	sessions := map[string]*Session{}
	Fold(sessions, []events.Record{
		shellRecord("PreToolUse", "toolu_1", events.SnapshotReadOnly),
		shellRecord("PreToolUse", "toolu_2", events.SnapshotOverBudget),
		shellRecord("PostToolUse", "toolu_3", events.SnapshotFailed),
		shellRecord("PreToolUse", "toolu_4", events.SnapshotSkipped),
	}, "")
	if s := sessions["s"]; s.ShellUnrecorded != 3 || s.ShellSkipped != 1 {
		t.Errorf("ShellUnrecorded = %d, ShellSkipped = %d; want 3, 1", s.ShellUnrecorded, s.ShellSkipped)
	}
}

// A command whose start and end both went unrecorded, in different worktrees
// (see snapshot.Scope), counts once, as does one logged by two copies of the
// hooks; one whose end never comes counts all the same. One skipped at its
// start counts as skipped only if it went unrecorded nowhere else. (Ends
// folded in a later run: see TestProcessCountsAShellCommandOnceAcrossRuns.)
func TestFoldCountsAShellCommandOnce(t *testing.T) {
	at := func(rec events.Record, sec int) events.Record {
		rec.LoggedAt = t0.Add(time.Duration(sec) * time.Second).Format(time.RFC3339)
		return rec
	}
	sessions := map[string]*Session{}
	Fold(sessions, []events.Record{
		shellRecord("PreToolUse", "toolu_1", events.SnapshotOverBudget),
		shellRecord("PostToolUse", "toolu_1", events.SnapshotGitOperation),
		shellRecord("PreToolUse", "toolu_2", events.SnapshotFailed),
		// Two copies of the hooks: each logs the start, and the one that
		// didn't claim the snapshot logs the end first, unmarked.
		at(shellRecord("PreToolUse", "toolu_3", events.SnapshotOverBudget), 1),
		at(shellRecord("PreToolUse", "toolu_3", events.SnapshotOverBudget), 2),
		at(shellRecord("PostToolUse", "toolu_3", ""), 3),
		at(shellRecord("PostToolUse", "toolu_3", events.SnapshotFailed), 4),
		// Skipped in one worktree, then failed in the other.
		at(shellRecord("PreToolUse", "toolu_4", events.SnapshotSkipped), 5),
		at(shellRecord("PostToolUse", "toolu_4", events.SnapshotFailed), 6),
		// Skipped, and recorded in the other.
		at(shellRecord("PreToolUse", "toolu_5", events.SnapshotSkipped), 7),
		at(shellRecord("PostToolUse", "toolu_5", ""), 8),
	}, "")
	want := []UnrecordedCommand{{ID: "toolu_1"}, {ID: "toolu_2"}, {ID: "toolu_3"}, {ID: "toolu_4"}, {ID: "toolu_5", Skipped: true}}
	if s := sessions["s"]; s.ShellUnrecorded != 5 || s.ShellSkipped != 1 || !reflect.DeepEqual(s.ShellUnrecordedRecent, want) {
		t.Errorf("ShellUnrecorded = %d, ShellSkipped = %d, recent %+v; want 5, 1, %+v", s.ShellUnrecorded, s.ShellSkipped, s.ShellUnrecordedRecent, want)
	}

	// A command's end logged after the session's (quit while its hook ran)
	// isn't counted again.
	Fold(sessions, []events.Record{
		at(shellRecord("PreToolUse", "toolu_6", events.SnapshotOverBudget), 9),
		at(shellRecord("SessionEnd", "", ""), 10),
	}, "")
	Fold(sessions, []events.Record{at(shellRecord("PostToolUse", "toolu_6", events.SnapshotFailed), 11)}, "")
	if s := sessions["s"]; s.ShellUnrecorded != 6 {
		t.Errorf("end after the session's: ShellUnrecorded = %d, want 6", s.ShellUnrecorded)
	}

	// The latest are kept up to the cap, newest last.
	sessions = map[string]*Session{}
	var starts []events.Record
	want = nil
	for i := range maxShellUnrecordedRecent + 3 {
		id := fmt.Sprintf("toolu_%d", i)
		starts = append(starts, shellRecord("PreToolUse", id, events.SnapshotOverBudget))
		if i >= 3 {
			want = append(want, UnrecordedCommand{ID: id})
		}
	}
	Fold(sessions, starts, "")
	if s := sessions["s"]; s.ShellUnrecorded != len(starts) || !reflect.DeepEqual(s.ShellUnrecordedRecent, want) {
		t.Errorf("ShellUnrecorded = %d, recent %+v; want %d, %+v", s.ShellUnrecorded, s.ShellUnrecordedRecent, len(starts), want)
	}
}

// A session keeps the model it started with when it's resumed with another,
// also when the resume is folded in a later run.
func TestFoldKeepsTheModelTheSessionStartedWith(t *testing.T) {
	start := func(at time.Time, model string) events.Record {
		return events.Record{LoggedAt: at.Format(time.RFC3339),
			Event: json.RawMessage(`{"hook_event_name":"SessionStart","session_id":"s","model":"` + model + `"}`)}
	}
	end := events.Record{LoggedAt: t0.Add(time.Minute).Format(time.RFC3339),
		Event: json.RawMessage(`{"hook_event_name":"SessionEnd","session_id":"s"}`)}
	sessions := map[string]*Session{}
	Fold(sessions, []events.Record{start(t0, "claude-first"), end}, "")
	Fold(sessions, []events.Record{start(t0.Add(time.Hour), "claude-second")}, "")
	if s := sessions["s"]; s.Model != "claude-first" || s.Ended {
		t.Errorf("model %q, ended %v; want claude-first, not ended", s.Model, s.Ended)
	}
}

// A session keeps the first wrapper seen, like its model.
// Records without one (from older binaries) change nothing.
func TestFoldKeepsTheFirstWrapper(t *testing.T) {
	prompt := func(at time.Time, wrapper string) events.Record {
		return events.Record{LoggedAt: at.Format(time.RFC3339), AgentWrapper: wrapper,
			Event: json.RawMessage(`{"hook_event_name":"UserPromptSubmit","session_id":"s","prompt":"p"}`)}
	}
	sessions := map[string]*Session{}
	Fold(sessions, []events.Record{prompt(t0, ""), prompt(t0.Add(time.Second), "herdr")}, "")
	Fold(sessions, []events.Record{prompt(t0.Add(time.Hour), "orca"), prompt(t0.Add(2*time.Hour), "")}, "")
	if got := sessions["s"].AgentWrapper; got != "herdr" {
		t.Errorf("agent_wrapper = %q, want herdr", got)
	}
}

// Folding a batch again, followed by new records, adds nothing to the sessions
// saved from it, even with records logged twice, and all of it to the others.
func TestFoldSkipsRecordsSessionsAlreadyHave(t *testing.T) {
	rec := func(at int, session, event string) events.Record {
		return events.Record{LoggedAt: t0.Add(time.Duration(at) * time.Second).Format(time.RFC3339),
			Event: json.RawMessage(`{"hook_event_name":"` + event + `","session_id":"` + session +
				`","prompt":"p","tool_name":"Bash"}`)}
	}
	prompt, last := rec(1, "a", "UserPromptSubmit"), rec(3, "a", "PostToolUse")
	batch := []events.Record{rec(0, "a", "SessionStart"), prompt, rec(2, "b", "UserPromptSubmit"),
		last, prompt, rec(4, "b", "PostToolUse")}
	next := rec(5, "a", "UserPromptSubmit")
	once := map[string]*Session{}
	Fold(once, batch, "")
	Fold(once, []events.Record{next}, "")
	refolded := map[string]*Session{}
	Fold(refolded, batch, "")
	delete(refolded, "b") // the run saved a's file and died before b's
	Fold(refolded, slices.Concat(batch, []events.Record{next, last}), "")
	want, _ := json.Marshal(once)
	got, _ := json.Marshal(refolded)
	if string(got) != string(want) {
		t.Errorf("refolded sessions differ from a single fold:\n%s\n%s", got, want)
	}
}

// emailIs is Options.AuthorEmail for a user with the same email everywhere.
func emailIs(email string) func(string) string {
	return func(string) string { return email }
}

// A removed worktree's edits belong to its clone only in a session that can still read the
// clone through another worktree. Another session keeps the commits it has.
func TestRepoKeysOfRemovedWorktree(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	repo, err := gitrepo.Find(root)
	if err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "gone")
	noted := map[string]Worktree{gone: {CommonDir: repo.CommonDir}}
	known := map[string]string{}
	for _, tc := range []struct {
		name  string
		s     Session
		roots []string
		want  string
	}{
		{"with another worktree", Session{Worktrees: noted}, []string{gone, repo.Root}, repo.CommonDir},
		{"alone", Session{Worktrees: noted}, []string{gone}, gone},
		{"not noted", Session{}, []string{gone, repo.Root}, gone},
	} {
		for _, r := range tc.roots {
			tc.s.Edits = append(tc.s.Edits, Edit{Root: r})
		}
		if got := tc.s.repoKeys(known)[gone]; got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A worktree that can't be described doesn't stop the run for the other sessions.
func TestNoteWorktreesPanic(t *testing.T) {
	bad, good := &Session{Root: "/bad"}, &Session{Root: "/good"}
	noteWorktrees([]*Session{bad, good}, Options{Worktree: func(root string) (Worktree, bool) {
		if root == "/bad" {
			panic("no")
		}
		return Worktree{Slug: "x"}, true
	}})
	if len(bad.Worktrees) != 0 || good.Worktrees["/good"].Slug != "x" {
		t.Errorf("noted %v and %v", bad.Worktrees, good.Worktrees)
	}
}

func TestNoteWorktrees(t *testing.T) {
	noted := Worktree{CommonDir: "/c/.git", Slug: "h/noted", Prompts: true}
	for _, tc := range []struct {
		name   string
		before *Worktree // noted earlier
		now    *Worktree // nil if it was removed, or git can't read it
		optOut string    // read without git
		origin string    // the clone's
		want   Worktree
	}{
		{name: "first seen", now: &noted, want: noted},
		{name: "seen again", before: &noted, now: &noted, want: noted},
		{name: "SSH host not resolved", before: &noted, now: &Worktree{CommonDir: "/c/.git", Slug: "alias/noted", Prompts: true, SlugUnsure: true}, want: noted},
		{name: "removed", before: &noted, want: noted},
		{name: "removed, origin changed", before: &noted, origin: "h/new", want: Worktree{CommonDir: "/c/.git", Slug: "h/new", Prompts: true}},
		{name: "opted out, git can't read it", before: &noted, optOut: "/w/f", want: Worktree{CommonDir: "/c/.git", Slug: "h/noted", OptOut: "/w/f"}},
		{name: "never seen", want: Worktree{CommonDir: "/clone/.git", Slug: "h/clone"}},
		{name: "never seen, opted out", before: &Worktree{OptOut: "/w/f"}, want: Worktree{CommonDir: "/clone/.git", Slug: "h/clone", OptOut: "/w/f"}},
	} {
		s := &Session{Root: "/w"}
		if tc.before != nil {
			s.Worktrees = map[string]Worktree{"/w": *tc.before}
		}
		noteWorktrees([]*Session{s}, Options{
			Worktree: func(string) (Worktree, bool) {
				if tc.now == nil {
					return Worktree{OptOut: tc.optOut}, false
				}
				return *tc.now, true
			},
			Removed: func(string) (Worktree, bool) {
				return Worktree{CommonDir: "/clone/.git", Slug: "h/clone"}, tc.now == nil
			},
			Origin: func(string) string { return tc.origin },
		})
		if got := s.Worktrees["/w"]; got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// Edits in a removed worktree stay in it, also if it was inside another one.
func TestLocateInRemovedWorktree(t *testing.T) {
	app, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", app).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	inside, outside, unseen := filepath.Join(app, "wt", "in"), filepath.Join(filepath.Dir(app), "out"), filepath.Join(app, "wt", "unseen")
	s := &Session{Worktrees: map[string]Worktree{app: {CommonDir: "/c"}, inside: {CommonDir: "/c"}, outside: {CommonDir: "/c"}, unseen: {OptOut: "/f"}}}
	for file, want := range map[string]string{
		filepath.Join(app, "a.go"):           app,
		filepath.Join(inside, "sub", "a.go"): inside,
		filepath.Join(app, "wt", "in2", "a"): app,
		filepath.Join(outside, "a.go"):       outside,
		filepath.Join(unseen, "a.go"):        app,
		filepath.Join(outside+"-other", "a"): "",
	} {
		if root, _, _ := newLocator().locateIn(s)(file); root != want {
			t.Errorf("%s is in %q, want %q", file, root, want)
		}
	}
}

// A replaced line that equals one of the agent's is only taken for it if the file has too
// few copies left.
func TestReplacedCopyOfOwnLine(t *testing.T) {
	const nilLine, errLine = "\treturn nil", "\treturn err"
	for name, tc := range map[string]struct {
		left map[string]int
		want int
	}{
		"the agent's is left": {map[string]int{"returnnil": 1}, 2},
		"none is left":        {nil, 1},
	} {
		s := &Session{AILinesByRoot: map[string]map[string]int{}}
		add := func(left map[string]int, hunk ...string) {
			s.addEdit(Edit{Root: "/r", Path: "a.go", Hunks: [][]string{hunk}, Left: left}, "", false)
		}
		add(nil, "+"+nilLine)
		add(tc.left, "+"+errLine, "-"+nilLine)
		if n := s.AILines(); n != tc.want {
			t.Errorf("%s: %d AI lines, want %d", name, n, tc.want)
		}
	}

	// An agent that reindents its own line has written one line, not two.
	s := &Session{AILinesByRoot: map[string]map[string]int{}}
	s.addEdit(Edit{Root: "/r", Path: "a.go", Hunks: [][]string{{"+x()"}}}, "", false)
	s.addEdit(Edit{Root: "/r", Path: "a.go", Hunks: [][]string{{"+\tx()", "-x()"}}, Left: map[string]int{"x()": 1}}, "", false)
	if n := s.AILines(); n != 1 {
		t.Errorf("reindented: %d AI lines, want 1", n)
	}
}

// The counts kept during a fold are those the stored edits give.
func TestAddEditCountsAsStored(t *testing.T) {
	kept := &Session{AILinesByRoot: map[string]map[string]int{}}
	fresh := &Session{AILinesByRoot: map[string]map[string]int{}}
	for i := range 60 {
		e := Edit{Root: "/r", Path: fmt.Sprintf("f%d", i%2), ViaShell: i%7 == 0, Hunks: [][]string{
			{" x", fmt.Sprintf("+line %d", i), fmt.Sprintf("+line %d", i%5), fmt.Sprintf("-line %d", i-2), fmt.Sprintf("-line %d ", i%5)}}}
		if i%3 == 0 {
			e.Left = map[string]int{fmt.Sprintf("line%d", i%5): 1}
		}
		after, known := fmt.Sprintf("line %d\r\nline %d\r\n", i, i%5), i%11 == 0
		kept.addEdit(e, after, known)
		fresh.own = nil
		fresh.addEdit(e, after, known)
		if !reflect.DeepEqual(kept.AILinesByRoot, fresh.AILinesByRoot) {
			t.Fatalf("after edit %d: %v, want %v", i, kept.AILinesByRoot, fresh.AILinesByRoot)
		}
	}
}
