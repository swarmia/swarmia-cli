package agent

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/usage"
)

// desktop and grok build payloads trimmed from captured ones: the desktop app's, and
// those of grok 2.0.25.
func desktop(event, rest string) string {
	return fmt.Sprintf(`{"conversation_id":"s","generation_id":"g","session_id":"s","hook_event_name":%q,"cursor_version":"headless","workspace_roots":["/r"],"user_email":null,"transcript_path":null%s}`, event, rest)
}

func grok(event, rest string) string {
	return fmt.Sprintf(`{"hookEventName":"x","sessionId":"s","session_id":"s","hook_event_name":%q,"cwd":"/r","timestamp":"2026-12-22T15:31:04.241271+00:00","transcript_path":"/h/projects/p/agent-transcripts/s/s.jsonl"%s}`, event, rest)
}

func TestParseCursorDesktop(t *testing.T) {
	content, three := "new\n", 3
	for _, tc := range []struct {
		name, payload string
		want          Event
	}{
		{"prompt", desktop("beforeSubmitPrompt", `,"model":"auto-smart","prompt":"hi","composer_mode":"agent"`),
			Event{Name: "UserPromptSubmit", Model: "auto-smart", Prompt: "hi", TurnID: "g"}},
		{"read", desktop("preToolUse", `,"model":"headless","tool_name":"Read","tool_use_id":"u","tool_input":{"file_path":"/r/a.py"}`),
			Event{Name: "PreToolUse", Tool: Tool{Name: "Read", UseID: "u", File: "/r/a.py"}}},
		{"write starts", desktop("preToolUse", `,"model":"headless","tool_name":"Write","tool_use_id":"u","tool_input":{"file_path":"/r/a.py","content":"new\n"}`),
			Event{Name: "PreToolUse", Tool: Tool{Name: "Write", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, Content: &content}}},
		{"write ends", desktop("postToolUse", `,"tool_name":"Write","tool_use_id":"u","tool_input":{"file_path":"/r/a.py","content":"new\n"},"tool_output":"{\"file_path\":\"/r/a.py\",\"success\":true}"`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "Write", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, Content: &content, BeforeUnknown: true, Status: StatusOK}}},
		{"write fails", desktop("postToolUseFailure", `,"tool_name":"Write","tool_use_id":"u","tool_input":{"file_path":"/r/a.py","content":"new\n"},"error_message":"no","is_interrupt":false`),
			Event{Name: "PostToolUseFailure", Tool: Tool{Name: "Write", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, Content: &content, Status: StatusFailed}}},
		{"shell exits nonzero", desktop("postToolUse", `,"tool_name":"Shell","tool_use_id":"u","tool_input":{"command":"make","cwd":"/r/sub","timeout":30000},"tool_output":"{\"output\":\"\",\"exitCode\":3}"`),
			Event{Name: "PostToolUse", Cwd: "/r/sub", Tool: Tool{Name: "Shell", UseID: "u", Command: "make", Shell: true, Status: StatusFailed, ExitCode: &three}}},
		{"shell without an exit code is still running", desktop("postToolUse", `,"tool_name":"Shell","tool_use_id":"u","tool_input":{"command":"make"},"tool_output":"{\"output\":\"\"}"`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "Shell", UseID: "u", Command: "make", Shell: true, Running: true}}},
		{"turn end", desktop("stop", `,"model":"auto-smart","status":"completed","loop_count":0,"input_tokens":74133,"output_tokens":550,"cache_read_tokens":56064,"cache_write_tokens":1000`),
			Event{Name: "Stop", MayBeLast: true, Model: "auto-smart", TurnID: "g", Usage: &usage.Totals{Model: "auto-smart", Speed: "standard", Requests: 1,
				InputTokens: 74133 - 56064 - 1000, CacheReadInputTokens: 56064, CacheCreation5mInputTokens: 1000, OutputTokens: 550}}},
		{"stopped turn", desktop("stop", `,"model":"auto-smart","status":"aborted"`),
			Event{Name: "StopCancelled", MayBeLast: true, Model: "auto-smart", TurnID: "g"}},
		{"end of a turn a stop hook started", desktop("stop", `,"model":"auto-smart","status":"completed","loop_count":1`),
			Event{Name: "Stop", MayBeLast: true, Model: "auto-smart", TurnID: "g", FollowUp: true}},
		{"another edit tool", desktop("postToolUse", `,"tool_name":"StrReplace","tool_use_id":"u","tool_input":{"path":"/r/a.py","old_string":"a","new_string":"b"},"tool_output":"{}"`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "StrReplace", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, BeforeUnknown: true, Status: StatusOK}}},
		{"a patch as text", desktop("postToolUse", `,"tool_name":"ApplyPatch","tool_use_id":"u","tool_input":"*** Begin Patch","tool_output":"{}"`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "ApplyPatch", UseID: "u", Edits: true, SaveBefore: true, BeforeUnknown: true, Status: StatusOK}}},
		{"a tool we don't know", desktop("postToolUse", `,"tool_name":"Rework","tool_use_id":"u","tool_input":{"path":"a.py"},"tool_output":"{}"`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "Rework", UseID: "u", File: "/r/a.py", SaveBefore: true, Status: StatusOK}}},
		{"a search's path isn't a file", desktop("postToolUse", `,"tool_name":"Grep","tool_use_id":"u","tool_input":{"path":"/r/src"},"tool_output":"{}"`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "Grep", UseID: "u", Status: StatusOK}}},
		{"a field of another type", desktop("preToolUse", `,"tool_name":"MCP:x","tool_use_id":"u","tool_input":{"command":["a"],"content":{}}`),
			Event{Name: "PreToolUse", Tool: Tool{Name: "MCP:x", UseID: "u"}}},
	} {
		tc.want.SessionID = "s"
		if tc.want.Cwd == "" {
			tc.want.Cwd = "/r"
		}
		if got, ok := Cursor.Parse([]byte(tc.payload)); !ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
}

func TestParseGrokCLI(t *testing.T) {
	content, three := "new\n", 3
	const applied = `{"type":"SearchReplace","EditsApplied":{"old_string":"","new_string":"new\n","absolute_path":"/r/a.py"}}`
	for _, tc := range []struct {
		name, payload string
		want          Event
	}{
		{"prompt", grok("UserPromptSubmit", `,"prompt":"hi"`), Event{Name: "UserPromptSubmit", Prompt: "hi"}},
		{"read", grok("PreToolUse", `,"tool_name":"read_file","tool_use_id":"u","tool_input":{"target_file":"/r/a.py"}`),
			Event{Name: "PreToolUse", Tool: Tool{Name: "read_file", UseID: "u", File: "/r/a.py"}}},
		{"relative path before", grok("PreToolUse", `,"tool_name":"search_replace","tool_use_id":"u","resolvedPath":"/r/a.py","tool_input":{"file_path":"./a.py"}`),
			Event{Name: "PreToolUse", Tool: Tool{Name: "search_replace", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, Replace: &Replacement{}}}},
		{"relative path after", grok("PostToolUse", `,"tool_name":"write","tool_use_id":"u","tool_input":{"file_path":"a.py","content":"new\n"},"tool_response":`+applied),
			Event{Name: "PostToolUse", Tool: Tool{Name: "write", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, Content: &content, Status: StatusOK}}},
		{"failed edit", grok("PostToolUse", `,"tool_name":"search_replace","tool_use_id":"u","tool_input":{"file_path":"/r/a.py","old_string":"a","new_string":"b","replace_all":true},"tool_response":"The string to replace was not found","toolResultTruncated":false`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "search_replace", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, Replace: &Replacement{"a", "b", true}, Status: StatusFailed}}},
		{"another edit tool's result", grok("PostToolUse", `,"tool_name":"hashline_edit","tool_use_id":"u","tool_input":{"path":"/r/a.py","edits":[]},"tool_response":"Updated"`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "hashline_edit", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, BeforeUnknown: true, Status: StatusOK}}},
		{"write with other fields", grok("PostToolUse", `,"tool_name":"Write","tool_use_id":"u","tool_input":{"path":"/r/a.py","contents":"new\n"},"tool_response":"Wrote"`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "Write", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, BeforeUnknown: true, Status: StatusOK}}},
		{"write with a cut result", grok("PostToolUse", `,"tool_name":"write","tool_use_id":"u","tool_input":{"file_path":"/r/a.py","content":"new [truncated]"},"tool_response":"Wrote file","toolInputTruncated":true,"toolResultTruncated":true`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "write", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, BeforeUnknown: true, Status: StatusOK}}},
		{"write with an unknown result", grok("PostToolUse", `,"tool_name":"write","tool_use_id":"u","tool_input":{"file_path":"/r/a.py","content":"new\n"},"tool_response":{"type":"Another"}`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "write", UseID: "u", File: "/r/a.py", Edits: true, SaveBefore: true, BeforeUnknown: true, Status: StatusOK}}},
		{"shell with a cut result", grok("PostToolUse", `,"tool_name":"run_terminal_command","tool_use_id":"u","tool_input":{"command":"make"},"tool_response":"output","toolResultTruncated":true`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "run_terminal_command", UseID: "u", Command: "make", Shell: true}}},
		{"shell exits nonzero", grok("PostToolUse", `,"tool_name":"run_terminal_command","tool_use_id":"u","tool_input":{"command":"make"},"tool_response":{"type":"Bash","output":[111],"exit_code":3,"signal":null,"timed_out":false}`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "run_terminal_command", UseID: "u", Command: "make", Shell: true, Status: StatusFailed, ExitCode: &three}}},
		{"shell timed out", grok("PostToolUse", `,"tool_name":"run_terminal_command","tool_use_id":"u","tool_input":{"command":"make"},"tool_response":{"type":"Bash","exit_code":null,"signal":null,"timed_out":true}`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "run_terminal_command", UseID: "u", Command: "make", Shell: true, Status: StatusFailed}}},
		{"shell killed", grok("PostToolUse", `,"tool_name":"run_terminal_command","tool_use_id":"u","tool_input":{"command":"make"},"tool_response":{"type":"Bash","exit_code":null,"signal":"SIGKILL","timed_out":false}`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "run_terminal_command", UseID: "u", Command: "make", Shell: true, Status: StatusFailed}}},
		{"write from an Execute cell", grok("PostToolUse", `,"tool_name":"write","tool_use_id":"wf:s:0:1","tool_input":{"file_path":"/r/a.py","content":"new\n"},"tool_response":"{\"file_path\":\"/r/a.py\",\"success\":true}","toolResultTruncated":false`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "write", UseID: "wf:s:0:1", File: "/r/a.py", Edits: true, SaveBefore: true, Content: &content, BeforeUnknown: true, Status: StatusOK}}},
		{"shell from an Execute cell", grok("PostToolUse", `,"tool_name":"run_terminal_command","tool_use_id":"u","tool_input":{"command":"make"},"tool_response":"{\"output\":\"\",\"exitCode\":0}"`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "run_terminal_command", UseID: "u", Command: "make", Shell: true, Status: StatusOK}}},
		{"shell from an Execute cell exits nonzero", grok("PostToolUse", `,"tool_name":"run_terminal_command","tool_use_id":"u","tool_input":{"command":"make"},"tool_response":"{\"output\":\"\",\"exitCode\":3}"`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "run_terminal_command", UseID: "u", Command: "make", Shell: true, Status: StatusFailed, ExitCode: &three}}},
		{"background shell", grok("PostToolUse", `,"tool_name":"run_terminal_command","tool_use_id":"u","tool_input":{"command":"make"},"tool_response":{"type":"BackgroundTaskStarted","status":"running"}`),
			Event{Name: "PostToolUse", Tool: Tool{Name: "run_terminal_command", UseID: "u", Command: "make", Shell: true, Running: true}}},
		{"turn end", grok("Stop", `,"reason":"end_turn","last_assistant_message":"Done."`), Event{Name: "Stop", Response: "Done."}},
		{"session end's stop", grok("Stop", `,"reason":"shutdown"`), Event{Name: "SessionStop"}},
	} {
		tc.want.SessionID, tc.want.Cwd = "s", "/r"
		tc.want.TranscriptPath = "/h/projects/p/agent-transcripts/s/s.jsonl"
		tc.want.At, _ = time.Parse(time.RFC3339Nano, "2026-12-22T15:31:04.241271+00:00")
		if got, ok := Cursor.Parse([]byte(tc.payload)); !ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
}

// A desktop subagent's tool calls name the session they are part of.
func TestParseCursorDesktopSubagent(t *testing.T) {
	payload := []byte(`{"session_id":"child","generation_id":"top","parent_agent_id":"top","hook_event_name":"preToolUse","cursor_version":"headless","model":"headless","tool_name":"Read","tool_use_id":"u","tool_input":{"file_path":"/r/a"},"transcript_path":null}`)
	ev, ok := Cursor.Parse(payload)
	if !ok || ev.Name != "PreToolUse" || ev.SessionID != "top" || !ev.Subagent || ev.TurnID != "" {
		t.Errorf("got %+v", ev)
	}
	if got := new(GrokParents).RecordSessionID(Cursor.Name, payload); got != "top" {
		t.Errorf("RecordSessionID = %q", got)
	}
	// Its own subagent names it, not the session both are part of.
	nested := bytes.Replace(bytes.Replace(payload, []byte(`"child"`), []byte(`"nested"`), 1), []byte(`"parent_agent_id":"top"`), []byte(`"parent_agent_id":"child"`), 1)
	var parents GrokParents
	for _, p := range [][]byte{payload, nested} {
		ev, _ := Cursor.Parse(p)
		if parents.Resolve(&ev); ev.SessionID != "top" || !ev.Subagent {
			t.Errorf("resolved as %+v", ev)
		}
		if got := parents.RecordSessionID(Cursor.Name, p); got != "top" {
			t.Errorf("RecordSessionID = %q", got)
		}
	}
}

// A grok subagent's events belong to its parent's session, which only its
// transcript's path names. With another transcript, they are a session of their own, and
// without one yet, of none.
func TestParseGrokSubagent(t *testing.T) {
	const parent = "/h/projects/p/agent-transcripts/top/top.jsonl"
	child := func(event, transcript string) string {
		return fmt.Sprintf(`{"hookEventName":"x","session_id":"child","agent_type":"general-purpose","hook_event_name":%q,"transcript_path":%q}`, event, transcript)
	}
	const own = "/h/projects/p/agent-transcripts/top/subagents/child/child.jsonl"
	for _, tc := range []struct{ event, transcript, name, session, path string }{
		{"PostToolUse", own, "PostToolUse", "top", parent},
		{"SubagentStop", own, "SubagentStop", "top", parent},
		{"SessionEnd", own, "SubagentSessionEnd", "top", parent},
		{"UserPromptSubmit", "", "SubagentUserPromptSubmit", "", ""},
		{"UserPromptSubmit", "/elsewhere/child.jsonl", "UserPromptSubmit", "child", "/elsewhere/child.jsonl"},
		{"Stop", "/elsewhere/child.jsonl", "Stop", "child", "/elsewhere/child.jsonl"},
	} {
		payload := []byte(child(tc.event, tc.transcript))
		ev, ok := Cursor.Parse(payload)
		if !ok || ev.Name != tc.name || ev.SessionID != tc.session || ev.TranscriptPath != tc.path || ev.Injected != (tc.event == "UserPromptSubmit") {
			t.Errorf("%s: got %+v", tc.event, ev)
		}
		if got := new(GrokParents).RecordSessionID(Cursor.Name, payload); got != tc.session {
			t.Errorf("%s: RecordSessionID = %q, want %q", tc.event, got, tc.session)
		}
	}
}

// Without its background service, grok names a subagent only in the directory of the
// session that started it, which can be of another folder.
func TestParseGrokStoredSubagent(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), "sessions")
	for _, dir := range []string{"repo/top/subagents/child", "repo/child/subagents/grandchild", "repo/grandchild",
		"repo/top/subagents/elsewhere", "worktree/elsewhere", "repo/a/subagents/b", "repo/b/subagents/a", "repo/orphan",
		"worktree/elsewhere/subagents/nested", "worktree/nested"} {
		if err := os.MkdirAll(filepath.Join(sessions, filepath.FromSlash(dir)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var parents GrokParents
	for _, tc := range []struct{ dir, agentType, session string }{
		{"repo/child", "g", "top"},
		{"repo/grandchild", "g", "top"},
		{"worktree/elsewhere", "g", "top"},
		{"worktree/nested", "g", "top"},
		{"repo/orphan", "g", "orphan"},
		{"repo/top", "", "top"},
	} {
		own := filepath.Join(sessions, filepath.FromSlash(tc.dir), "updates.jsonl")
		payload := []byte(fmt.Sprintf(`{"hookEventName":"x","session_id":%q,"agent_type":%q,"hook_event_name":"SessionEnd","transcript_path":%q}`, filepath.Base(tc.dir), tc.agentType, own))
		name, path := "SessionEnd", own
		if tc.session != filepath.Base(tc.dir) {
			name, path = "SubagentSessionEnd", filepath.Join(sessions, "repo", "top", "updates.jsonl")
		}
		for range 2 { // the second time from the cache
			ev, ok := Cursor.Parse(payload)
			if ev.Name != "SessionEnd" || ev.SessionID != filepath.Base(tc.dir) || (ev.SubagentDir != "") != (tc.agentType != "") {
				t.Errorf("%s: parsed as %+v", tc.dir, ev)
			}
			if parents.Resolve(&ev); !ok || ev.Name != name || ev.SessionID != tc.session || ev.TranscriptPath != path {
				t.Errorf("%s: got %+v", tc.dir, ev)
			}
			if got := parents.RecordSessionID(Cursor.Name, payload); got != tc.session {
				t.Errorf("%s: RecordSessionID = %q, want %q", tc.dir, got, tc.session)
			}
		}
	}
	// Sessions that name each other don't loop.
	parents.top(filepath.Join(sessions, "repo", "a"))
}

func TestIsCursorPayload(t *testing.T) {
	for payload, want := range map[string]bool{
		desktop("preToolUse", ""): true,
		grok("PreToolUse", ""):    true,
		`{"hook_event_name":"PreToolUse","session_id":"s","timestamp":"2026-11-15T19:26:30.073Z","tool_name":"Edit"}`: false, // Copilot's
		`{"hook_event_name":"PreToolUse","session_id":"s","tool_name":"Edit"}`:                                        false, // Claude Code's
		`not json`: false,
		`[1]`:      false,
	} {
		if got := IsCursorPayload([]byte(payload)); got != want {
			t.Errorf("IsCursorPayload(%s) = %v", payload, got)
		}
	}
}
