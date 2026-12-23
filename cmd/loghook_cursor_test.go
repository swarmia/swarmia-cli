package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/fslock"
	"github.com/swarmia/swarmia-cli/internal/report"
	"github.com/swarmia/swarmia-cli/internal/snapshot"
)

// cursorLab is a repository whose hooks log to path.
func cursorLab(t *testing.T) (repo, path string) {
	t.Helper()
	repo = initRepo(t)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	path = filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("SWARMIA_LOG_FILE", path)
	return repo, path
}

func logEvent(t *testing.T, payload string) {
	t.Helper()
	if err := runLogHook(strings.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
}

func readLog(t *testing.T, path string) []events.Record {
	t.Helper()
	recs, err := events.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func quoted(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// desktopTool is a Grok Build desktop app's payload for a tool call.
func desktopTool(event, tool, id, input, output string) string {
	return fmt.Sprintf(`{"session_id":"s","generation_id":"s","hook_event_name":%q,"cursor_version":"headless","model":"headless","tool_name":%q,"tool_use_id":%s,"tool_input":%s,"tool_output":%s}`,
		event, tool, quoted(id), input, quoted(output))
}

func desktopWrite(event, id, file, content string) string {
	return desktopTool(event, "Write", id, fmt.Sprintf(`{"file_path":%s,"content":%s}`, quoted(file), quoted(content)), `{"success":true}`)
}

// The desktop app's Write says only what a file holds afterwards. The lines that
// were there before, committed or not, aren't the agent's.
func TestLogHookCursorDesktopWrite(t *testing.T) {
	repo, path := cursorLab(t)
	file, id := filepath.Join(repo, "a.py"), "call-10\nfc_0"
	writeFile(t, file, "human = 1\n")
	after := "human = 1\nagent = 2\n"

	read := func(event string) string {
		return desktopTool(event, "Read", id, `{"file_path":`+quoted(file)+`}`, `{}`)
	}
	logEvent(t, read("preToolUse")) // the app reads the file first, under the same id
	logEvent(t, read("postToolUse"))
	logEvent(t, desktopWrite("preToolUse", id, file, after))
	writeFile(t, file, after)
	logEvent(t, desktopWrite("postToolUse", id, file, after))

	recs := readLog(t, path)
	if len(recs) != 4 {
		t.Fatalf("got %d records, want 4", len(recs))
	}
	end := recs[3]
	want := []events.FileChange{{Path: "a.py", Hunks: [][]string{{" human = 1", "+agent = 2"}}}}
	if end.Agent != "cursor" || end.Format != 3 || end.Snapshot != "" || !reflect.DeepEqual(end.Changes, want) {
		t.Errorf("end = %+v\nwant changes %+v", end, want)
	}
	if left, _ := os.ReadDir(filepath.Join(filepath.Dir(path), snapshotsDir, "pending")); len(left) != 0 {
		t.Errorf("the finished write's snapshot is still there: %v", left)
	}

	sessions := map[string]*report.Session{}
	report.Fold(sessions, recs, "")
	s := sessions["s"]
	if s == nil || s.AILines() != 1 || s.ShellEdits() != 0 || s.EditsUnrecorded != 0 || len(s.Edits) != 1 {
		t.Errorf("session = %+v", s)
	}
}

func TestLogHookCursorDesktopWriteNewFile(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "new", "b.py")
	logEvent(t, desktopWrite("preToolUse", "u", file, "one\ntwo\n"))
	writeFile(t, file, "one\ntwo\n")
	logEvent(t, desktopWrite("postToolUse", "u", file, "one\ntwo\n"))
	want := []events.FileChange{{Path: "new/b.py", Hunks: [][]string{{"+one", "+two"}}}}
	if got := readLog(t, path)[1]; !reflect.DeepEqual(got.Changes, want) {
		t.Errorf("changes = %+v, want %+v", got.Changes, want)
	}
}

// Without the file's earlier content, the edit is counted as unrecorded: the whole
// file mustn't be credited to the agent.
func TestLogHookCursorDesktopWriteWithoutOriginal(t *testing.T) {
	large := strings.Repeat("human = 1\n", 1<<17)
	for name, before := range map[string]string{"no start logged": "", "too large": large} {
		t.Run(name, func(t *testing.T) {
			repo, path := cursorLab(t)
			file := filepath.Join(repo, "a.py")
			writeFile(t, file, "human = 1\n")
			if before != "" {
				writeFile(t, file, before)
				logEvent(t, desktopWrite("preToolUse", "u", file, "x\n"))
			}
			logEvent(t, desktopWrite("postToolUse", "u", file, "x\n"))
			recs := readLog(t, path)
			if end := recs[len(recs)-1]; end.Snapshot != events.SnapshotNoOriginal || end.Changes != nil {
				t.Errorf("snapshot = %q, changes = %+v", end.Snapshot, end.Changes)
			}
			sessions := map[string]*report.Session{}
			report.Fold(sessions, recs, "")
			if s := sessions["s"]; s.EditsUnrecorded != 1 || len(s.Edits) != 0 {
				t.Errorf("unrecorded = %d, edits = %+v", s.EditsUnrecorded, s.Edits)
			}
		})
	}
}

// A grok CLI write says what it replaced, unless the payload was too large.
func TestLogHookGrokWrite(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.py")
	call := func(event, id, response string) string {
		return fmt.Sprintf(`{"hookEventName":"x","session_id":"s","hook_event_name":%q,"timestamp":"2026-12-22T15:31:04Z","cwd":%s,"tool_name":"write","tool_use_id":%q,"tool_input":{"file_path":%s,"content":"cut [truncated]"},"toolInputTruncated":true%s}`,
			event, quoted(repo), id, quoted(file), response)
	}
	writeFile(t, file, "human = 1\n")
	logEvent(t, call("PreToolUse", "u1", ""))
	writeFile(t, file, "human = 1\nagent = 2\n")
	logEvent(t, call("PostToolUse", "u1", `,"tool_response":"Wrote file","toolResultTruncated":true`))
	logEvent(t, call("PreToolUse", "u2", ""))
	writeFile(t, file, "human = 1\nagent = 3\n")
	logEvent(t, call("PostToolUse", "u2", `,"tool_response":{"EditsApplied":{"old_string":"agent = 2\n","new_string":"agent = 3\n","absolute_path":`+quoted(file)+`}}`))

	recs := readLog(t, path)
	want := []events.FileChange{{Path: "a.py", Hunks: [][]string{{" human = 1", "+agent = 2"}}}}
	if !reflect.DeepEqual(recs[1].Changes, want) {
		t.Errorf("changes = %+v, want %+v", recs[1].Changes, want)
	}
	if recs[3].Changes != nil || recs[3].Snapshot != "" {
		t.Errorf("an edit its payload describes has changes too: %+v", recs[3])
	}
	if left, _ := os.ReadDir(filepath.Join(filepath.Dir(path), snapshotsDir, "pending")); len(left) != 0 {
		t.Errorf("snapshots left: %v", left)
	}
}

func TestLogHookCursorShellChanges(t *testing.T) {
	repo, path := cursorLab(t)
	shell := func(event string) string {
		return desktopTool(event, "Shell", "u", `{"command":"./gen.sh","cwd":`+quoted(repo)+`}`, `{"output":"","exitCode":0}`)
	}
	logEvent(t, shell("preToolUse"))
	writeFile(t, filepath.Join(repo, "gen.go"), "package gen\n")
	logEvent(t, shell("postToolUse"))
	want := []events.FileChange{{Path: "gen.go", Hunks: [][]string{{"+package gen"}}}}
	if got := readLog(t, path)[1]; !reflect.DeepEqual(got.Changes, want) {
		t.Errorf("changes = %+v, want %+v", got.Changes, want)
	}
}

// Several hooks can deliver one event. A copy is logged once, also after a fold, and
// a turn's usage counts once.
func TestLogHookCursorDeduplicates(t *testing.T) {
	_, path := cursorLab(t)
	stop := func(turn string) string {
		return `{"session_id":"s","generation_id":"` + turn + `","hook_event_name":"stop","cursor_version":"headless","model":"m","status":"completed","input_tokens":10,"output_tokens":2,"cache_read_tokens":4}`
	}
	logEvent(t, stop("t1"))
	logEvent(t, stop("t1"))
	opts := report.ProcessOptions{LogPath: path, StateDir: filepath.Dir(path), Now: time.Now()}
	if res, err := report.Process(opts); err != nil || res.Folded != 1 {
		t.Fatalf("folded %d, %v; want 1", res.Folded, err)
	}
	logEvent(t, stop("t1"))
	logEvent(t, stop("t2"))
	res, err := report.Process(opts)
	if err != nil || res.Folded != 1 || len(res.Sessions) != 1 {
		t.Fatalf("folded %d into %d sessions, %v", res.Folded, len(res.Sessions), err)
	}
	if u := res.Sessions[0].Usage.Totals(); len(u) != 1 || u[0].Requests != 2 || u[0].InputTokens != 12 || u[0].CacheReadInputTokens != 8 || u[0].OutputTokens != 4 {
		t.Errorf("usage = %+v", u)
	}
}

// A user-scope hook logs Grok Build's events even if the project has hooks too: which
// of them ran isn't known, and the receipt drops the copies.
func TestLogHookCursorUserScope(t *testing.T) {
	repo, path := cursorLab(t)
	writeFile(t, filepath.Join(repo, ".claude", "settings.json"), `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"/bin/swarmia-cli log-hook"}]}]}}`)
	logSkipIfProjectHooks = true
	t.Cleanup(func() { logSkipIfProjectHooks = false })
	prompt := `{"hookEventName":"user_prompt_submit","hook_event_name":"UserPromptSubmit","session_id":"s","timestamp":"2026-12-22T15:31:00Z","prompt":"hi"}`
	logEvent(t, prompt)
	logSkipIfProjectHooks = false
	logEvent(t, prompt)
	if recs := readLog(t, path); len(recs) != 1 || recs[0].Agent != "cursor" {
		t.Errorf("records = %+v", recs)
	}
}

// An edit that ends inside a line is recorded with the whole line, which its payload
// doesn't have. If the file has none of an edit's lines, whatever its payload says, no
// edit is recorded: another call's record may have them.
func TestLogHookGrokReplacePartOfLine(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.py")
	call := func(event, id, old, replacement, response string) string {
		return fmt.Sprintf(`{"hookEventName":"x","session_id":"s","hook_event_name":%q,"timestamp":"2026-12-22T15:31:04Z","cwd":%s,"tool_name":"search_replace","tool_use_id":%q,"tool_input":{"file_path":%s,"old_string":%q,"new_string":%q}%s}`,
			event, quoted(repo), id, quoted(file), old, replacement, response)
	}
	applied := func(old, replacement string) string {
		return fmt.Sprintf(`,"tool_response":{"EditsApplied":{"old_string":%q,"new_string":%q,"absolute_path":%s}}`, old, replacement, quoted(file))
	}
	writeFile(t, file, "a = 1\nbeta = one\n")
	logEvent(t, call("PreToolUse", "u1", "beta", "BETA", ""))
	logEvent(t, call("PreToolUse", "u2", "gone", "x", ""))
	writeFile(t, file, "a = 1\nBETA = one\n")
	logEvent(t, call("PostToolUse", "u1", "beta", "BETA", applied("beta", "BETA")))
	logEvent(t, call("PostToolUse", "u2", "gone", "x", applied("gone", "x")))

	recs := readLog(t, path)
	want := []events.FileChange{{Path: "a.py", Hunks: [][]string{{" a = 1", "+BETA = one", "-beta = one"}}}}
	if !reflect.DeepEqual(recs[2].Changes, want) {
		t.Errorf("changes = %+v, want %+v", recs[2].Changes, want)
	}
	if recs[3].Changes != nil || recs[3].Snapshot != events.SnapshotUnchanged {
		t.Errorf("the other edit's record = %+v", recs[3])
	}
	sessions := map[string]*report.Session{}
	report.Fold(sessions, recs, "")
	if s := sessions["s"]; len(s.Edits) != 1 || !reflect.DeepEqual(s.Edits[0].Hunks, want[0].Hunks) || s.EditsUnrecorded != 0 || s.ShellEdits() != 0 {
		t.Errorf("edits = %+v", s.Edits)
	}
}

// The desktop app doesn't report a session's end, so a turn's end starts a run that
// waits until one is due, and tries again if it can't deliver.
func TestLogHookCursorDesktopTurnEndIsDelivered(t *testing.T) {
	_, path := cursorLab(t)
	var started []string
	background, delayed := startBackgroundProcess, startDelayedProcess
	startBackgroundProcess = func(_ string, wait bool) { started = append(started, fmt.Sprintf("now, wait %v", wait)) }
	startDelayedProcess = func(string) { started = append(started, "delayed") }
	t.Cleanup(func() { startBackgroundProcess, startDelayedProcess = background, delayed })

	generation := 0
	stop := func(status string) string {
		generation++
		return fmt.Sprintf(`{"session_id":"s","generation_id":"%d","hook_event_name":"stop","cursor_version":"3","status":%q}`, generation, status)
	}
	recent, old := time.Now(), time.Now().Add(-deliver.MinResendInterval-time.Second)
	for _, tc := range []struct {
		name    string
		lastRun time.Time
		payload string
		want    []string
	}{
		{"due", old, stop("completed"), []string{"delayed"}},
		{"cancelled, due", old, stop("aborted"), []string{"delayed"}},
		{"not due", recent, stop("completed"), []string{"delayed"}},
		{"cancelled, not due", recent, stop("aborted"), []string{"delayed"}},
		{"the clock was set back", recent.Add(time.Hour), stop("completed"), []string{"delayed"}},
		{"a tool call", recent, desktopTool("postToolUse", "Read", "c", `{}`, `{}`), nil},
		{"the CLI, which reports session ends", recent, `{"hookEventName":"stop","hook_event_name":"Stop","session_id":"g","reason":"end_turn"}`, nil},
	} {
		started = nil
		markRunStarted(filepath.Dir(path), tc.lastRun)
		logEvent(t, tc.payload)
		if !reflect.DeepEqual(started, tc.want) {
			t.Errorf("%s: started %v, want %v", tc.name, started, tc.want)
		}
	}
}

// One run waits at a time, for as long as another ran recently.
func TestAwaitResendDue(t *testing.T) {
	poll := resendPoll
	resendPoll = 5 * time.Millisecond
	t.Cleanup(func() { resendPoll = poll })
	dir := t.TempDir()
	if !awaitResendDue(dir) {
		t.Fatal("didn't proceed though nothing has run yet")
	}

	f, err := os.OpenFile(filepath.Join(dir, delayedRunLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	unlock, err := fslock.Lock(f)
	if err != nil {
		t.Fatal(err)
	}
	if awaitResendDue(dir) {
		t.Error("proceeded while another run waits")
	}
	unlock()

	markRunStarted(dir, time.Now())
	done := make(chan bool, 1)
	go func() { done <- awaitResendDue(dir) }()
	select {
	case <-done:
		t.Fatal("proceeded right after a run")
	case <-time.After(50 * time.Millisecond):
	}
	markRunStarted(dir, time.Now().Add(-deliver.MinResendInterval))
	select {
	case ok := <-done:
		if !ok {
			t.Error("didn't proceed once due")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting though a run is due")
	}
}

// Grok Build has edit tools whose payloads we haven't seen. The changed lines are found
// in the file, whatever the payload says of them, and an edit that can't be is counted.
func TestLogHookCursorOtherEditTools(t *testing.T) {
	const before, after = "human = 1\n", "human = 1\nagent = 2\n"
	desktop := func(event, tool, input string) string { return desktopTool(event, tool, "u", input, `{}`) }
	cli := func(event, tool, input string) string {
		name := map[string]string{"preToolUse": "PreToolUse", "postToolUse": "PostToolUse"}[event]
		return fmt.Sprintf(`{"hookEventName":%q,"hook_event_name":%q,"session_id":"s","tool_name":%q,"tool_use_id":"u","tool_input":%s,"tool_response":"Done"}`,
			event, name, tool, input)
	}
	for _, tc := range []struct {
		name       string
		payload    func(event, tool, input string) string
		tool       string
		input      string // FILE is the file's path
		unchanged  bool   // the call doesn't touch the file
		noStart    bool   // its preToolUse hook didn't run
		edited     bool
		unrecorded int
	}{
		{name: "StrReplace", payload: desktop, tool: "StrReplace", input: `{"path":FILE,"old_string":"x","new_string":"y"}`, edited: true},
		{name: "EditNotebook", payload: desktop, tool: "EditNotebook", input: `{"target_notebook":FILE}`, edited: true},
		{name: "the CLI's hashline_edit", payload: cli, tool: "hashline_edit", input: `{"path":FILE,"edits":[]}`, edited: true},
		{name: "the CLI's Write", payload: cli, tool: "Write", input: `{"path":FILE,"contents":"cut"}`, edited: true},
		{name: "failed", payload: cli, tool: "StrReplace", input: `{"path":FILE}`, unchanged: true},
		{name: "start missed", payload: desktop, tool: "StrReplace", input: `{"path":FILE}`, noStart: true, unrecorded: 1},
		{name: "names no file", payload: desktop, tool: "ApplyPatch", input: `"*** Begin Patch"`, unrecorded: 1},
		{name: "unknown tool that edits", payload: desktop, tool: "Rework", input: `{"path":FILE}`, edited: true},
		{name: "unknown tool that doesn't", payload: desktop, tool: "Inspect", input: `{"path":FILE}`, unchanged: true},
		{name: "unknown tool, start missed", payload: desktop, tool: "Rework", input: `{"path":FILE}`, noStart: true},
		{name: "unknown tool that names no file", payload: desktop, tool: "Rework", input: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, path := cursorLab(t)
			file := filepath.Join(repo, "a.py")
			writeFile(t, file, before)
			input := strings.ReplaceAll(tc.input, "FILE", quoted(file))
			if !tc.noStart {
				logEvent(t, tc.payload("preToolUse", tc.tool, input))
			}
			if !tc.unchanged {
				writeFile(t, file, after)
			}
			logEvent(t, tc.payload("postToolUse", tc.tool, input))

			sessions := map[string]*report.Session{}
			report.Fold(sessions, readLog(t, path), "")
			s := sessions["s"]
			if s.EditsUnrecorded != tc.unrecorded {
				t.Errorf("unrecorded = %d, want %d", s.EditsUnrecorded, tc.unrecorded)
			}
			if !tc.edited {
				if len(s.Edits) != 0 {
					t.Errorf("edits = %+v, want none", s.Edits)
				}
				return
			}
			if len(s.Edits) != 1 || s.AILines() != 1 || s.ShellEdits() != 0 {
				t.Errorf("edits = %+v, %d AI lines, want agent = 2 alone", s.Edits, s.AILines())
			}
		})
	}
}

// grokTool is a grok CLI payload for a tool call; extra holds further fields.
func grokTool(event, tool, id, input, extra string) string {
	return fmt.Sprintf(`{"hookEventName":"x","session_id":"s","hook_event_name":%q,"timestamp":"2026-12-22T15:31:04Z","tool_name":%q,"tool_use_id":%q,"tool_input":%s%s}`,
		event, tool, id, input, extra)
}

func foldLog(t *testing.T, path string) *report.Session {
	t.Helper()
	sessions := map[string]*report.Session{}
	report.Fold(sessions, readLog(t, path), "")
	if sessions["s"] == nil {
		t.Fatal("no session")
	}
	return sessions["s"]
}

// Lines the agent replaced itself don't count as its lines any more.
func TestLogHookGrokRewritesItsOwnLine(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.py")
	writeFile(t, file, "x = 0\nhuman = 1\n")
	for i := range 5 {
		id := fmt.Sprint("u", i)
		in := fmt.Sprintf(`{"file_path":%s,"old_string":"x = %d","new_string":"x = %d"}`, quoted(file), i, i+1)
		logEvent(t, grokTool("PreToolUse", "search_replace", id, in, ""))
		writeFile(t, file, fmt.Sprintf("x = %d\nhuman = 1\n", i+1))
		logEvent(t, grokTool("PostToolUse", "search_replace", id, in, `,"tool_response":{"EditsApplied":{"absolute_path":`+quoted(file)+`}}`))
	}
	if n := foldLog(t, path).AILines(); n != 1 {
		t.Errorf("AI lines = %d, want 1", n)
	}
}

// Replacing the developer's copy of a line doesn't take the agent's off the count.
func TestLogHookReplacesCopyOfOwnLine(t *testing.T) {
	for _, name := range []string{agent.Cursor.Name, agent.Copilot.Name} {
		t.Run(name, func(t *testing.T) {
			repo, path := cursorLab(t)
			if name == agent.Copilot.Name {
				logAgent = name
				t.Cleanup(func() { logAgent = agent.ClaudeCode.Name })
			}
			file := filepath.Join(repo, "a.go")
			content := "func a() {\n}\n\nfunc b() {\n\treturn nil\n}\n"
			writeFile(t, file, content)
			for i, r := range [][2]string{
				{"func a() {\n", "func a() {\n\treturn nil\n"},
				{"func b() {\n\treturn nil\n", "func b() {\n\treturn err\n"},
			} {
				call := func(event string) string {
					if name == agent.Copilot.Name {
						return strings.Replace(copilotEdit(event, file, r[0], r[1]), `"tool_use_id":"u"`, fmt.Sprintf(`"tool_use_id":"u%d"`, i), 1)
					}
					in := fmt.Sprintf(`{"file_path":%s,"old_string":%s,"new_string":%s}`, quoted(file), quoted(r[0]), quoted(r[1]))
					extra := ""
					if event == "PostToolUse" {
						extra = `,"tool_response":{"EditsApplied":{"absolute_path":` + quoted(file) + `}}`
					}
					return grokTool(event, "search_replace", fmt.Sprint("u", i), in, extra)
				}
				logEvent(t, call("PreToolUse"))
				content = strings.Replace(content, r[0], r[1], 1)
				writeFile(t, file, content)
				logEvent(t, call("PostToolUse"))
			}
			if s := foldLog(t, path); s.AILines() != 2 {
				t.Errorf("AI lines = %d, want 2; edits = %+v", s.AILines(), s.Edits)
			}
		})
	}
}

func TestLogHookGrokReplaceAll(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.py")
	between := strings.Repeat("human\n", 20)
	writeFile(t, file, "a old\n"+between+"b old\n")
	in := `{"file_path":` + quoted(file) + `,"old_string":"old","new_string":"new","replace_all":true}`
	logEvent(t, grokTool("PreToolUse", "search_replace", "u", in, ""))
	writeFile(t, file, "a new\n"+between+"b new\n")
	logEvent(t, grokTool("PostToolUse", "search_replace", "u", in, `,"tool_response":{"EditsApplied":{"absolute_path":`+quoted(file)+`}}`))

	s := foldLog(t, path)
	if s.AILines() != 2 || len(s.Edits) != 1 || !strings.HasSuffix(strings.Join(s.Edits[0].Hunks[1], "|"), "-a old|-b old") {
		t.Errorf("%d AI lines, edits = %+v", s.AILines(), s.Edits)
	}
}

// Calls on one file can overlap: a change counts for the one that finishes first.
func TestLogHookCursorOverlappingEdits(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.py")
	other := func(tool, event, id string) string {
		return desktopTool(event, tool, id, `{"path":`+quoted(file)+`}`, `{}`)
	}
	const after = "a = 2\nb = 2\n"
	write := func(event string) string { return desktopWrite(event, "w", file, after) }
	for name, events := range map[string][]string{
		"two edits": {other("StrReplace", "preToolUse", "u1"), other("StrReplace", "preToolUse", "u2"), "write",
			other("StrReplace", "postToolUse", "u1"), other("StrReplace", "postToolUse", "u2")},
		"a reader we don't know, last":  {other("View", "preToolUse", "r"), write("preToolUse"), "write", write("postToolUse"), other("View", "postToolUse", "r")},
		"a reader we don't know, first": {other("View", "preToolUse", "r"), write("preToolUse"), "write", other("View", "postToolUse", "r"), write("postToolUse")},
	} {
		os.Remove(path)
		writeFile(t, file, "a = 1\nb = 1\n")
		for _, e := range events {
			if e == "write" {
				writeFile(t, file, after)
			} else {
				logEvent(t, strings.Replace(e, `"session_id":"s"`, `"session_id":"s","case":`+quoted(name), 1))
			}
		}
		if s := foldLog(t, path); s.AILines() != 2 || len(s.Edits) != 1 || s.EditsUnrecorded != 0 {
			t.Errorf("%s: %d AI lines in %d edits, %d unrecorded; want 2 lines in one", name, s.AILines(), len(s.Edits), s.EditsUnrecorded)
		}
	}
}

// Hooks of parallel calls run at once.
func TestLogHookCursorParallelEdits(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.py")
	const calls = 8
	writeFile(t, file, "x\n")
	call := func(event string, i int) string {
		return desktopTool(event, "StrReplace", fmt.Sprint("u", i), `{"path":`+quoted(file)+`}`, `{}`)
	}
	var after strings.Builder
	for i := range calls {
		logEvent(t, call("preToolUse", i))
		fmt.Fprintf(&after, "line %d\n", i)
	}
	writeFile(t, file, after.String())
	var wg sync.WaitGroup
	for i := range calls {
		wg.Go(func() {
			if err := runLogHook(strings.NewReader(call("postToolUse", i))); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if s := foldLog(t, path); s.AILines() != calls || s.EditsUnrecorded != 0 {
		t.Errorf("%d AI lines, %d unrecorded; want %d", s.AILines(), s.EditsUnrecorded, calls)
	}
}

// Content that differs from the file's in its line endings leaves the other lines alone.
func TestLogHookCursorWriteLineEndings(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.py")
	writeFile(t, file, "human = 1\r\nb = 1\r\n")
	after := "human = 1\nb = 2\n"
	logEvent(t, desktopWrite("preToolUse", "u", file, after))
	writeFile(t, file, after)
	logEvent(t, desktopWrite("postToolUse", "u", file, after))
	if n := foldLog(t, path).AILines(); n != 1 {
		t.Errorf("AI lines = %d, want 1", n)
	}
}

// What can't be recorded whole is counted, and report says so.
func TestLogHookCursorUnrecordedEdits(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.py")
	large := strings.Repeat("human = 1\n", 1<<17)
	for i, tc := range []struct{ before, after, tool, input, extra string }{
		{large + "v = f(alpha, 1)\n", large + "v = f(BETA, 1)\n", "search_replace", `{"file_path":FILE,"old_string":"alpha","new_string":"BETA"}`,
			`,"tool_response":{"EditsApplied":{"old_string":"alpha","new_string":"BETA","line_prefix":"v = f(","absolute_path":FILE}}`},
		{"x\n", "x\x00\n", "Write", `{"file_path":FILE,"content":"x\u0000\n"}`, `,"cursor_version":"3"`},
		{"x\n", large, "Write", `{"file_path":FILE,"content":` + quoted(large) + `}`, `,"cursor_version":"3"`},
	} {
		writeFile(t, file, tc.before)
		fill := strings.NewReplacer("FILE", quoted(file))
		id := fmt.Sprint("u", i)
		logEvent(t, grokTool("PreToolUse", tc.tool, id, fill.Replace(tc.input), ""))
		writeFile(t, file, tc.after)
		logEvent(t, grokTool("PostToolUse", tc.tool, id, fill.Replace(tc.input), fill.Replace(tc.extra)))
		if s := foldLog(t, path); s.EditsUnrecorded != i+1 || len(s.Edits) != 0 {
			t.Errorf("case %d: %d unrecorded, %d edits", i, s.EditsUnrecorded, len(s.Edits))
		}
	}
	if out := runReportFor(t, false); !strings.Contains(out, "3 edit(s) weren't recorded") {
		t.Errorf("report = %s", out)
	}
}

// A failed edit is no edit. If only the file tells, its status is left open.
func TestLogHookCursorFailedEdits(t *testing.T) {
	for name, tc := range map[string]struct{ start, end, status string }{
		"desktop write": {desktopWrite("preToolUse", "u", "FILE", "y\n"), strings.Replace(desktopWrite("postToolUse", "u", "FILE", "y\n"), `\"success\":true`, `\"success\":false`, 1), "failed"},
		"CLI replace": {grokTool("PreToolUse", "search_replace", "u", `{"file_path":"FILE","old_string":"x","new_string":"y"}`, ""),
			grokTool("PostToolUse", "search_replace", "u", `{"file_path":"FILE","old_string":"x","new_string":"y"}`, `,"tool_response":"Not found"`), "failed"},
		"CLI preset tool": {grokTool("PreToolUse", "StrReplace", "u", `{"path":"FILE"}`, ""),
			grokTool("PostToolUse", "StrReplace", "u", `{"path":"FILE"}`, `,"tool_response":"Not found"`), ""},
	} {
		repo, path := cursorLab(t)
		file := filepath.Join(repo, "a.py")
		writeFile(t, file, "x\n")
		logEvent(t, strings.ReplaceAll(tc.start, "FILE", file))
		logEvent(t, strings.ReplaceAll(tc.end, "FILE", file))
		s := foldLog(t, path)
		if len(s.Edits) != 0 || s.EditsUnrecorded != 0 || len(s.Tools) != 1 || s.Tools[0].Status != tc.status {
			t.Errorf("%s: edits %+v, %d unrecorded, tools %+v", name, s.Edits, s.EditsUnrecorded, s.Tools)
		}
	}
}

// An edit in another repository, named through a symlink, is placed there.
func TestLogHookCursorEditInAnotherRepository(t *testing.T) {
	_, path := cursorLab(t)
	other := initRepo(t)
	file := filepath.Join(other, "a.py")
	writeFile(t, file, "human\n")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(other, link); err != nil {
		t.Skip(err)
	}
	logEvent(t, desktopWrite("preToolUse", "u", filepath.Join(link, "a.py"), "human\nagent\n"))
	writeFile(t, file, "human\nagent\n")
	logEvent(t, desktopWrite("postToolUse", "u", file, "human\nagent\n"))
	if s := foldLog(t, path); len(s.Edits) != 1 || s.Edits[0].Root != other || s.AILines() != 1 {
		t.Errorf("edits = %+v", s.Edits)
	}
}

// If the record can't be appended, another copy of the hook finds the saved content.
func TestLogHookCursorAppendFails(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.py")
	writeFile(t, file, "human\n")
	end := desktopWrite("postToolUse", "u", file, "human\nagent\n")
	logEvent(t, desktopWrite("preToolUse", "u", file, "human\nagent\n"))
	writeFile(t, file, "human\nagent\n")
	aside := path + ".aside"
	if err := os.Rename(path, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := runLogHook(strings.NewReader(end)); err == nil {
		t.Fatal("no error for a log that can't be written")
	}
	if err := errors.Join(os.Remove(path), os.Rename(aside, path)); err != nil {
		t.Fatal(err)
	}
	logEvent(t, end)
	if s := foldLog(t, path); s.AILines() != 1 || s.EditsUnrecorded != 0 {
		t.Errorf("%d AI lines, %d unrecorded", s.AILines(), s.EditsUnrecorded)
	}
}

// The CLI's payloads have LF for a file with CRLF. A line the developer adds during the
// call isn't the agent's, and calls at the same time each count their own lines.
func TestLogHookGrokReplaceInCRLFFile(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.txt")
	call := func(event, id, old, text string) string {
		response := ""
		if event == "PostToolUse" {
			response = `,"tool_response":{"EditsApplied":{"absolute_path":` + quoted(file) + `,"old_string":` + quoted(old) + `,"new_string":` + quoted(text) + `}}`
		}
		return grokTool(event, "search_replace", id, `{"file_path":`+quoted(file)+`,"old_string":`+quoted(old)+`,"new_string":`+quoted(text)+`}`, response)
	}
	writeFile(t, file, "a\r\nb\r\nc\r\nd\r\ne\r\nf\r\n")
	logEvent(t, call("PreToolUse", "1", "a\nb\n", "A\nB\n"))
	logEvent(t, call("PreToolUse", "2", "e", "E\nE2"))
	writeFile(t, file, "A\r\nB\r\nc\r\nd\r\nE\r\nE2\r\nf\r\ndeveloper\r\n")
	logEvent(t, call("PostToolUse", "1", "a\nb\n", "A\nB\n"))
	logEvent(t, call("PostToolUse", "2", "e", "E\nE2"))

	s := foldLog(t, path)
	var added []string
	for _, e := range s.Edits {
		for _, h := range e.Hunks {
			for _, l := range h {
				if strings.HasPrefix(l, "+") {
					added = append(added, l)
				}
			}
		}
	}
	if want := []string{"+A", "+B", "+E", "+E2"}; s.AILines() != 4 || !reflect.DeepEqual(added, want) {
		t.Errorf("%d AI lines, added %q, want %q", s.AILines(), added, want)
	}
}

// What a tool we don't know finds in the file isn't counted again for the call that did it.
func TestLogHookGrokEditFoundByAnotherCall(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.txt")
	writeFile(t, file, "a\nb\n")
	edit := `{"file_path":` + quoted(file) + `,"old_string":"a\n","new_string":"A\n"}`
	odd := `{"file_path":` + quoted(file) + `}`
	logEvent(t, grokTool("PreToolUse", "search_replace", "1", edit, ""))
	logEvent(t, grokTool("PreToolUse", "odd_tool", "2", odd, ""))
	writeFile(t, file, "A\nb\n")
	logEvent(t, grokTool("PostToolUse", "odd_tool", "2", odd, `,"tool_response":"ok"`))
	logEvent(t, grokTool("PostToolUse", "search_replace", "1", edit, `,"tool_response":{"EditsApplied":{"absolute_path":`+quoted(file)+`,"old_string":"a\n","new_string":"A\n"}}`))
	if s := foldLog(t, path); s.AILines() != 1 || len(s.Edits) != 1 || s.EditsUnrecorded != 0 {
		t.Errorf("%d AI lines, %d unrecorded, edits = %+v", s.AILines(), s.EditsUnrecorded, s.Edits)
	}
}

// A line the developer saves while the app writes a file isn't the agent's.
func TestLogHookCursorDesktopWriteDuringSave(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.txt")
	writeFile(t, file, "a\n")
	logEvent(t, desktopWrite("preToolUse", "u", file, "a\nb\n"))
	writeFile(t, file, "a\nb\ndeveloper\n")
	logEvent(t, desktopWrite("postToolUse", "u", file, "a\nb\n"))
	s := foldLog(t, path)
	if want := [][]string{{" a", "+b"}}; s.AILines() != 1 || !reflect.DeepEqual(s.Edits[0].Hunks, want) {
		t.Errorf("%d AI lines, edits = %+v", s.AILines(), s.Edits)
	}
}

func TestLogHookCursorDesktopNewCRLFFile(t *testing.T) {
	repo, path := cursorLab(t)
	file, content := filepath.Join(repo, "new.txt"), "one\r\ntwo\r\n"
	logEvent(t, desktopWrite("preToolUse", "u", file, content))
	writeFile(t, file, content)
	logEvent(t, desktopWrite("postToolUse", "u", file, content))
	if s := foldLog(t, path); s.AILines() != 2 {
		t.Errorf("%d AI lines, want 2; edits = %+v", s.AILines(), s.Edits)
	}
}

// A result that is only a message is how the CLI reports a failed edit, but the file says
// whether it was one.
func TestLogHookGrokEditWithMessage(t *testing.T) {
	for _, tc := range []struct {
		name, after string
		lines       int
		status      string
	}{
		{"has the edit", "a\nb\n", 1, ""},
		{"unchanged", "a\n", 0, "failed"},
		{"changed otherwise", "a\nb\ndeveloper\n", 0, "failed"},
	} {
		repo, path := cursorLab(t)
		file := filepath.Join(repo, "a.txt")
		in := `{"file_path":` + quoted(file) + `,"content":"a\nb\n"}`
		writeFile(t, file, "a\n")
		logEvent(t, grokTool("PreToolUse", "write", "u", in, ""))
		writeFile(t, file, tc.after)
		logEvent(t, grokTool("PostToolUse", "write", "u", in, `,"tool_response":"a message"`))
		if s := foldLog(t, path); s.AILines() != tc.lines || s.Tools[0].Status != tc.status || s.EditsUnrecorded != 0 {
			t.Errorf("%s: %d AI lines, status %q, %d unrecorded", tc.name, s.AILines(), s.Tools[0].Status, s.EditsUnrecorded)
		}
	}
}

// A file saved for a call that never ended isn't kept longer because others edit it.
func TestLogHookCursorRejectedEditIsPruned(t *testing.T) {
	repo, path := cursorLab(t)
	file := filepath.Join(repo, "a.txt")
	writeFile(t, file, "a\n")
	logEvent(t, desktopWrite("preToolUse", "rejected", file, "x\n"))
	store := snapshot.Store{Dir: filepath.Join(filepath.Dir(path), snapshotsDir)}
	pending := filepath.Join(store.Dir, "pending")
	old := time.Now().Add(-25 * time.Hour)
	entries, _ := os.ReadDir(pending)
	for _, e := range entries {
		os.Chtimes(filepath.Join(pending, e.Name()), old, old)
	}
	logEvent(t, desktopWrite("preToolUse", "next", file, "a\nb\n"))
	writeFile(t, file, "a\nb\n")
	logEvent(t, desktopWrite("postToolUse", "next", file, "a\nb\n"))
	if err := store.Prune(time.Now()); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(pending); len(entries) != 1 || len(left) != 0 {
		t.Errorf("%d saved, %d left", len(entries), len(left))
	}
}

// desktopTurnIn logs a desktop turn in worktree, and returns the log's path.
func desktopTurnIn(t *testing.T, worktree string) (path string) {
	t.Helper()
	background, delayed := startBackgroundProcess, startDelayedProcess
	startBackgroundProcess, startDelayedProcess = func(string, bool) {}, func(string) {}
	t.Cleanup(func() { startBackgroundProcess, startDelayedProcess = background, delayed })
	projectIn(t, worktree)
	logEvent(t, `{"session_id":"s","generation_id":"g","hook_event_name":"beforeSubmitPrompt","cursor_version":"3","prompt":"hi"}`)
	logEvent(t, `{"session_id":"s","generation_id":"g","hook_event_name":"stop","cursor_version":"3","status":"completed"}`)
	path, err := eventsPath("")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// runDelayed runs process as log-hook starts it at the end of a desktop turn.
func runDelayed(t *testing.T, path string) {
	t.Helper()
	if err := processCmd.ParseFlags(processFlags(path, delayedFlags...)); err != nil || !processDelayed {
		t.Fatalf("delayed %v, %v", processDelayed, err)
	}
	poll := resendPoll
	resendPoll = 5 * time.Millisecond
	t.Cleanup(func() {
		processFile, processBackground, processWait, processDelayed = "", false, false, false
		resendPoll = poll
		errlog.Setup("", "", "")
		debug.SetCrashOutput(nil, debug.CrashOptions{})
	})
	if err := processCmd.RunE(processCmd, nil); err != nil {
		t.Fatal(err)
	}
}

// The worktree may be removed before the delayed run that delivers its last turns.
func TestDelayedRunInRemovedWorktree(t *testing.T) {
	in := newIngest(t)
	base := tempDir(t)
	repo, worktree := newRepoAt(t, filepath.Join(base, "app")), filepath.Join(base, "wt")
	configure(t, repo, in.srv.URL, "tok")
	git(t, repo, "worktree", "add", "-q", worktree)
	path := desktopTurnIn(t, worktree)
	git(t, repo, "worktree", "remove", "--force", worktree)
	runDelayed(t, path)
	if got := in.got["tok"]; !reflect.DeepEqual(got, []string{"github.com/acme/app"}) {
		t.Errorf("sent %v", in.got)
	}
	if p := in.sent[0]; !p.PromptsWithheld || p.Turns[0].Prompt != "" {
		t.Errorf("withheld %v, prompt %q: the worktree may have opted out", p.PromptsWithheld, p.Turns[0].Prompt)
	}
}

// A delayed run that can't reach Swarmia waits and tries again.
func TestDelayedRunRetries(t *testing.T) {
	base := tempDir(t)
	repo := newRepoAt(t, filepath.Join(base, "app"))
	var requests atomic.Int32
	var state string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			// As if the interval, and the backoff, had passed.
			go func() {
				for os.Remove(filepath.Join(state, "delivery.json")) != nil { // not saved yet
					time.Sleep(5 * time.Millisecond)
				}
				markRunStarted(state, time.Now().Add(-deliver.MinResendInterval))
			}()
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)
	configure(t, repo, srv.URL, "tok")
	path := desktopTurnIn(t, repo)
	state = filepath.Dir(path)
	runDelayed(t, path)
	if n := requests.Load(); n != 2 {
		t.Errorf("%d request(s), want 2", n)
	}
}

// Swarmia refusing this version isn't something that trying again helps with.
func TestDelayedRunStopsIfUpgradeRequired(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUpgradeRequired)
	}))
	t.Cleanup(srv.Close)
	repo := newRepoAt(t, filepath.Join(tempDir(t), "app"))
	configure(t, repo, srv.URL, "tok")
	runDelayed(t, desktopTurnIn(t, repo))
	if n := requests.Load(); n != 1 {
		t.Errorf("%d request(s), want 1", n)
	}
}

// A result in a form we don't know doesn't lose the edit: the file has it.
func TestLogHookGrokUnknownResult(t *testing.T) {
	const before, after = "x = f(1)\nhuman = 1\n", "x = f(2)\nhuman = 1\n"
	for _, tc := range []struct{ name, tool, input, result string }{
		{"no text", "write", `{"file_path":FILE,"content":AFTER}`, `{"EditsApplied":{"absolute_path":FILE,"hunks":[]}}`},
		{"another tool, no text", "StrReplace", `{"file_path":FILE}`, `{"EditsApplied":{"absolute_path":FILE}}`},
		{"another tool, part of a line", "StrReplace", `{"file_path":FILE}`, `{"EditsApplied":{"absolute_path":FILE,"old_string":"1","new_string":"2"}}`},
		{"another tool, deletes part of a line", "StrReplace", `{"file_path":FILE}`, `{"EditsApplied":{"absolute_path":FILE,"old_string":"1","new_string":""}}`},
		{"another tool, one side", "StrReplace", `{"file_path":FILE}`, `{"EditsApplied":{"absolute_path":FILE,"old_string":"x = f(1)\n","new_text":"x = f(2)\n"}}`},
		{"unknown details", "write", `{"file_path":FILE,"content":AFTER}`, `{"EditsApplied":{"absolute_path":FILE,"edits":{"details":[{"was":"1"}]}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, path := cursorLab(t)
			file := filepath.Join(repo, "a.py")
			writeFile(t, file, before)
			fill := strings.NewReplacer("FILE", quoted(file), "AFTER", quoted(after)).Replace
			logEvent(t, grokTool("PreToolUse", tc.tool, "u", fill(tc.input), ""))
			writeFile(t, file, after)
			logEvent(t, grokTool("PostToolUse", tc.tool, "u", fill(tc.input), `,"tool_response":`+fill(tc.result)))
			s := foldLog(t, path)
			if len(s.Edits) != 1 || s.AILines() != 1 || !reflect.DeepEqual(s.Edits[0].Hunks[0][0], "+x = f(2)") {
				t.Errorf("edits %+v, %d AI lines", s.Edits, s.AILines())
			}
		})
	}
}

// An Execute cell's replacement of whole lines is in its input, if the file is too large to save.
func TestLogHookGrokCellReplacesInLargeFile(t *testing.T) {
	repo, path := cursorLab(t)
	file, large := filepath.Join(repo, "a.py"), strings.Repeat("human = 1\n", 1<<17)
	input := fmt.Sprintf(`{"file_path":%s,"old_string":"x = 1\n","new_string":"x = 2\n"}`, quoted(file))
	writeFile(t, file, "x = 1\n"+large)
	logEvent(t, grokTool("PreToolUse", "search_replace", "u", input, ""))
	writeFile(t, file, "x = 2\n"+large)
	logEvent(t, grokTool("PostToolUse", "search_replace", "u", input, `,"tool_response":"{\"success\":true}"`))
	if s := foldLog(t, path); len(s.Edits) != 1 || s.AILines() != 1 {
		t.Errorf("edits %+v, %d AI lines", s.Edits, s.AILines())
	}
}

// Lines that a formatter only reformatted before the hook read the file aren't the agent's.
func TestLogHookCursorEditThenFormatted(t *testing.T) {
	repo, path := cursorLab(t)
	file, input := filepath.Join(repo, "a.js"), `{"path":FILE}`
	input = strings.ReplaceAll(input, "FILE", quoted(file))
	writeFile(t, file, "f(){\nreturn 1\n}\n")
	logEvent(t, desktopTool("preToolUse", "StrReplace", "u", input, `{}`))
	writeFile(t, file, "f() {\n  added(2)\n  return 1\n}\n")
	logEvent(t, desktopTool("postToolUse", "StrReplace", "u", input, `{}`))
	if s := foldLog(t, path); s.AILines() != 1 {
		t.Errorf("%d AI lines in %+v, want the added one alone", s.AILines(), s.Edits)
	}
}

// Some of a subagent's events don't name a transcript, which is what names its parent.
func TestLogHookGrokSubagentWithoutTranscript(t *testing.T) {
	_, path := cursorLab(t)
	tool := func(transcript, id string) string {
		return fmt.Sprintf(`{"hookEventName":"x","hook_event_name":"PostToolUse","session_id":"child","agent_type":"g","transcript_path":%q,"tool_name":"read_file","tool_use_id":%q}`, transcript, id)
	}
	logEvent(t, `{"hookEventName":"x","hook_event_name":"UserPromptSubmit","session_id":"s","prompt":"hi"}`)
	logEvent(t, tool("/h/projects/p/agent-transcripts/s/subagents/child/child.jsonl", "a"))
	logEvent(t, tool("", "b"))
	if s := foldLog(t, path); len(s.Tools) != 2 {
		t.Errorf("tools %+v, want both calls", s.Tools)
	}
}
