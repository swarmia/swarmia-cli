package agent

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/usage"
)

// Cursor is Grok Build, called Cursor until November 2026: its desktop app and
// the grok CLI. Both run Claude Code's hooks (see IsCursorPayload), so it has none.
var Cursor = &Agent{
	Name:       "cursor",
	Title:      "Grok Build",
	ConfigDir:  ".cursor",
	Transcript: usage.GrokUsage,
	parse:      parseCursor,
	edits:      attribution.CursorEdits,
}

// IsCursorPayload reports whether a hook payload came from Grok Build: the desktop
// app's carry cursor_version, and the grok CLI's a camelCase hookEventName.
func IsCursorPayload(payload []byte) bool {
	if !bytes.Contains(payload, []byte(`"cursor_version"`)) && !bytes.Contains(payload, []byte(`"hookEventName"`)) {
		return false
	}
	var p struct {
		CursorVersion string `json:"cursor_version"`
		HookEventName string `json:"hookEventName"`
	}
	if err := json.Unmarshal(payload, &p); err != nil && !isTypeError(err) {
		return false
	}
	return p.CursorVersion != "" || p.HookEventName != ""
}

// isTypeError reports whether a payload is valid JSON in which some field has
// another type than expected. json.Unmarshal still reads its other fields.
func isTypeError(err error) bool {
	var t *json.UnmarshalTypeError
	return errors.As(err, &t)
}

// cursorEvents maps the desktop app's event names to Claude Code's.
var cursorEvents = map[string]string{
	"sessionStart":       "SessionStart",
	"beforeSubmitPrompt": "UserPromptSubmit",
	"preToolUse":         "PreToolUse",
	"postToolUse":        "PostToolUse",
	"postToolUseFailure": "PostToolUseFailure",
	"stop":               "Stop",
	"sessionEnd":         "SessionEnd",
}

// cursorPlaceholderModel is what the desktop app's tool events say for a model.
const cursorPlaceholderModel = "headless"

type cursorPayload struct {
	HookEventName  string `json:"hook_event_name"`
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	ToolName       string `json:"tool_name"`
	ToolUseID      string `json:"tool_use_id"`
	IsInterrupt    bool   `json:"is_interrupt"`
	ToolInput      struct {
		FilePath   string `json:"file_path"`
		TargetFile string `json:"target_file"` // read_file
		// The names under grok's Cursor preset; other tools' path may be a directory.
		Path           string  `json:"path"`
		TargetNotebook string  `json:"target_notebook"`
		Command        string  `json:"command"`
		Cwd            string  `json:"cwd"`
		Content        *string `json:"content"`
		OldString      string  `json:"old_string"`
		NewString      string  `json:"new_string"`
		ReplaceAll     bool    `json:"replace_all"`
	} `json:"tool_input"`

	// The desktop app's.
	CursorVersion    string   `json:"cursor_version"`
	GenerationID     string   `json:"generation_id"`
	ParentAgentID    string   `json:"parent_agent_id"` // set in a subagent
	LoopCount        int      `json:"loop_count"`
	WorkspaceRoots   []string `json:"workspace_roots"`
	Model            string   `json:"model"`
	Status           string   `json:"status"`
	ToolOutput       string   `json:"tool_output"`
	InputTokens      int64    `json:"input_tokens"`
	OutputTokens     int64    `json:"output_tokens"`
	CacheReadTokens  int64    `json:"cache_read_tokens"`
	CacheWriteTokens int64    `json:"cache_write_tokens"`

	// The CLI's.
	AgentType       string          `json:"agent_type"` // set in a subagent
	Timestamp       string          `json:"timestamp"`
	PromptID        string          `json:"promptId"`
	LastAssistant   string          `json:"last_assistant_message"`
	Reason          string          `json:"reason"`
	ResolvedPath    string          `json:"resolvedPath"`
	ToolResponse    json.RawMessage `json:"tool_response"`
	InputTruncated  bool            `json:"toolInputTruncated"`
	ResultTruncated bool            `json:"toolResultTruncated"`
}

func parseCursor(payload []byte) (Event, bool) {
	var p cursorPayload
	if err := json.Unmarshal(payload, &p); err != nil && (!isTypeError(err) || p.HookEventName == "") {
		return Event{}, false
	}
	ev := Event{Name: p.HookEventName, SessionID: p.SessionID, TranscriptPath: p.TranscriptPath,
		Cwd: p.Cwd, Prompt: PromptText(p.Prompt), Response: p.LastAssistant}
	if p.ToolName != "" {
		kind := attribution.CursorToolKind(p.ToolName)
		ev.Tool = Tool{Name: p.ToolName, UseID: p.ToolUseID, Command: p.ToolInput.Command,
			Shell:      p.ToolName == "Shell" || p.ToolName == "run_terminal_command",
			Edits:      kind != attribution.CursorOther && kind != attribution.CursorUnknown,
			SaveBefore: kind != attribution.CursorOther}
		switch in := p.ToolInput; {
		case p.InputTruncated:
		case kind == attribution.CursorRewrite:
			ev.Tool.Content = in.Content
		case kind == attribution.CursorReplace:
			ev.Tool.Replace = &Replacement{in.OldString, in.NewString, in.ReplaceAll}
		}
	}
	if p.CursorVersion != "" {
		parseCursorDesktop(&ev, &p)
	} else {
		parseGrokCLI(&ev, &p)
	}
	ev.Injected = ev.Prompt == "" && p.Prompt != "" || ev.Name == "UserPromptSubmit" && (p.AgentType != "" || p.ParentAgentID != "") // a subagent's
	ev.Tool.File = p.file(ev.Cwd)
	if of := cursorSession(p.SessionID, p.ParentAgentID, p.AgentType, p.TranscriptPath); of.Subagent {
		ev.joinParent(of.SessionID, of.TranscriptPath)
	} else {
		ev.SubagentDir = of.SubagentDir
	}
	return ev, true
}

// joinParent makes a subagent's event one of its parent's session.
func (ev *Event) joinParent(id, transcript string) {
	ev.SubagentID = ev.SessionID
	ev.SessionID, ev.TranscriptPath, ev.Subagent, ev.SubagentDir = id, transcript, true, ""
	switch ev.Name {
	case "UserPromptSubmit", "Stop", "StopCancelled", "SessionStart", "SessionEnd":
		ev.Name = "Subagent" + ev.Name
	}
}

// file is the absolute path of the file a tool call works on, "" if it names none.
func (p *cursorPayload) file(cwd string) string {
	in := p.ToolInput
	path := cmp.Or(in.FilePath, in.TargetFile)
	if path == "" && attribution.CursorToolKind(p.ToolName) != attribution.CursorOther {
		path = cmp.Or(in.Path, in.TargetNotebook)
	}
	switch {
	case path == "" || filepath.IsAbs(path):
		return path
	case p.ResolvedPath != "":
		return p.ResolvedPath
	}
	if applied, ok := attribution.ParseCursorApplied(p.ToolResponse); ok && applied.AbsolutePath != "" {
		return applied.AbsolutePath
	}
	if cwd == "" {
		return path
	}
	return filepath.Join(cwd, path)
}

func parseCursorDesktop(ev *Event, p *cursorPayload) {
	if name, ok := cursorEvents[p.HookEventName]; ok {
		ev.Name = name
	}
	if p.Model != cursorPlaceholderModel {
		ev.Model = p.Model
	}
	switch {
	case p.ToolInput.Cwd != "":
		ev.Cwd = p.ToolInput.Cwd
	case ev.Cwd == "" && len(p.WorkspaceRoots) > 0:
		ev.Cwd = p.WorkspaceRoots[0]
	}
	if ev.Name == "Stop" || ev.Name == "UserPromptSubmit" {
		ev.TurnID = p.GenerationID // a tool call has its session's id there
	}
	if ev.Name == "Stop" {
		ev.MayBeLast = true
		ev.FollowUp = p.LoopCount > 0
		if p.InputTokens != 0 || p.OutputTokens != 0 {
			// input_tokens includes cached ones. How many requests it took isn't said.
			ev.Usage = &usage.Totals{Model: orUnknown(ev.Model), Speed: "standard", Requests: 1,
				InputTokens:                max(p.InputTokens-p.CacheReadTokens-p.CacheWriteTokens, 0),
				CacheReadInputTokens:       p.CacheReadTokens,
				CacheCreation5mInputTokens: p.CacheWriteTokens,
				OutputTokens:               p.OutputTokens}
		}
		if p.Status != "" && p.Status != "completed" {
			ev.Name = "StopCancelled" // as the CLI says it
		}
	}
	t := &ev.Tool
	switch ev.Name {
	case "PostToolUse":
		var out struct {
			ExitCode *int  `json:"exitCode"`
			Success  *bool `json:"success"`
		}
		parsed := json.Unmarshal([]byte(p.ToolOutput), &out) == nil
		t.Status = StatusOK
		switch {
		case out.ExitCode != nil && *out.ExitCode != 0:
			t.Status, t.ExitCode = StatusFailed, out.ExitCode
		case out.Success != nil && !*out.Success:
			t.Status = StatusFailed
		case t.Shell && parsed && out.ExitCode == nil:
			t.Running, t.Status = true, ""
		}
		t.BeforeUnknown = t.Edits && t.Status == StatusOK
	case "PostToolUseFailure":
		t.Status = failedStatus(p.IsInterrupt)
	}
}

func parseGrokCLI(ev *Event, p *cursorPayload) {
	// Another Stop comes when the session ends, with another reason.
	if ev.Name == "Stop" && p.Reason != "" && p.Reason != "end_turn" {
		ev.Name = "SessionStop"
	}
	ev.At, _ = time.Parse(time.RFC3339Nano, p.Timestamp)
	if p.AgentType == "" {
		ev.TurnID = p.PromptID
	}
	t := &ev.Tool
	switch ev.Name {
	case "PostToolUse":
		t.Status = StatusOK
		var r struct {
			Type     string `json:"type"`
			ExitCode *int   `json:"exit_code"`
			Signal   any    `json:"signal"`
			TimedOut bool   `json:"timed_out"`
		}
		_ = json.Unmarshal(p.ToolResponse, &r) // some results are plain strings
		var message string
		var cell struct { // an Execute cell's calls have their result as JSON in a string
			ExitCode *int `json:"exitCode"`
		}
		if json.Unmarshal(p.ToolResponse, &message) == nil {
			_ = json.Unmarshal([]byte(message), &cell)
		}
		switch {
		case t.Shell && r.Type == "BackgroundTaskStarted":
			t.Running, t.Status = true, ""
		case t.Shell && (r.ExitCode != nil && *r.ExitCode != 0 || r.Signal != nil || r.TimedOut):
			t.Status, t.ExitCode = StatusFailed, r.ExitCode
		case t.Shell && cell.ExitCode != nil:
			if *cell.ExitCode != 0 {
				t.Status, t.ExitCode = StatusFailed, cell.ExitCode
			}
		case t.Shell && p.ResultTruncated && r.ExitCode == nil:
			t.Status = "" // the exit code was cut off
		case t.Edits:
			if applied, ok := attribution.ParseCursorApplied(p.ToolResponse); ok && applied.HasText() &&
				(t.Content != nil || t.Replace != nil || applied.WholeLines()) {
				break
			}
			if !p.ResultTruncated && !attribution.CursorCellSucceeded(p.ToolResponse) && (t.Name == "write" || t.Name == "search_replace") {
				if message != "" {
					t.Status = StatusFailed // the result is what went wrong
					break
				}
				t.Content, t.Replace = nil, nil // it may not have done what its input says
			}
			t.BeforeUnknown = t.Replace == nil // else its input says it
		}
	case "PostToolUseFailure":
		t.Status = failedStatus(p.IsInterrupt)
	}
}

func failedStatus(interrupted bool) string {
	if interrupted {
		return StatusInterrupted
	}
	return StatusFailed
}

func orUnknown(model string) string {
	if model == "" {
		return "unknown"
	}
	return model
}

// grokParent is the session a grok subagent works for, and its transcript, from the
// subagent's own transcript path: agent-transcripts/<parent>/subagents/…
func grokParent(transcript string) (id, path string) {
	const dir = "/agent-transcripts/"
	slashed := filepath.ToSlash(transcript)
	i := strings.LastIndex(slashed, dir)
	if i < 0 {
		return "", ""
	}
	id, _, nested := strings.Cut(slashed[i+len(dir):], "/")
	if !nested {
		return "", ""
	}
	return id, filepath.FromSlash(slashed[:i+len(dir)] + id + "/" + id + ".jsonl")
}

// grokUpdates is a transcript's name in the build without a background service, which
// keeps each session in <home>/sessions/<folder>/<id>.
const grokUpdates = "updates.jsonl"

// GrokParents finds the sessions that grok subagents work for when their payloads don't
// say (see Event.SubagentID and SubagentDir). It can search grok's stored sessions, so not in
// a hook, and once per subagent, so every event of one gets the same answer.
type GrokParents struct {
	found map[string]string // a session's directory -> its topmost parent's, or its own
	known map[string]string // a session's id -> the id of the one its events are in
}

// Know says that the events of a session are in the session named in, whatever grok's
// stored sessions say now.
func (g *GrokParents) Know(id, in string) {
	if g.known == nil {
		g.known = map[string]string{}
	}
	g.known[id] = in
}

// Resolve makes a subagent's event one of its topmost parent's session, if it has one. It
// needs the events in order: a subagent's own come before those of the ones it starts.
func (g *GrokParents) Resolve(ev *Event) {
	if ev.SubagentID != "" && ev.SessionID == "" {
		ev.SessionID = g.known[ev.SubagentID] // from an event that did name its parent
		return
	}
	if ev.SubagentID != "" {
		if id, ok := g.known[ev.SessionID]; ok {
			ev.SessionID = id
		}
		g.Know(ev.SubagentID, ev.SessionID)
		return
	}
	if ev.SubagentDir == "" {
		return
	}
	if id, ok := g.known[ev.SessionID]; ok {
		if id != ev.SessionID {
			ev.joinParent(id, "")
		}
		return
	}
	if top := g.top(ev.SubagentDir); top != ev.SubagentDir {
		ev.joinParent(filepath.Base(top), filepath.Join(top, grokUpdates))
	}
}

// top is the directory of the topmost session above the one stored in dir, or dir.
func (g *GrokParents) top(dir string) string {
	if g.found == nil {
		g.found = map[string]string{}
	}
	if top, ok := g.found[dir]; ok {
		return top
	}
	g.found[dir] = dir // also ends the climb if the directories name each other
	if spawner := grokSpawner(dir); spawner != "" {
		g.found[dir] = g.top(spawner)
	}
	return g.found[dir]
}

// grokSpawner is the directory of the session that started the subagent stored in dir,
// whose subagents/ names it. That can be in another folder, such as a worktree's.
func grokSpawner(dir string) string {
	own, subagent := filepath.Split(dir)
	own = filepath.Clean(own)
	if spawner := grokSpawnerIn(own, subagent); spawner != "" {
		return spawner
	}
	folders, _ := os.ReadDir(filepath.Dir(own))
	for _, f := range folders {
		if folder := filepath.Join(filepath.Dir(own), f.Name()); folder != own {
			if spawner := grokSpawnerIn(folder, subagent); spawner != "" {
				return spawner
			}
		}
	}
	return ""
}

func grokSpawnerIn(folder, subagent string) string {
	sessions, _ := os.ReadDir(folder)
	for _, s := range sessions {
		dir := filepath.Join(folder, s.Name())
		if _, err := os.Lstat(filepath.Join(dir, "subagents", subagent)); err == nil && s.Name() != subagent {
			return dir
		}
	}
	return ""
}

// cursorSession is an event with only the fields that say which session a payload is part
// of: a subagent's is its parent's, if it names that. A subagent's first events in the CLI
// have no transcript yet, so they get none rather than a session of their own.
func cursorSession(id, parentAgent, agentType, transcript string) Event {
	ev := Event{SessionID: id, TranscriptPath: transcript}
	parent, path := grokParent(transcript)
	switch {
	case parentAgent != "":
		ev.joinParent(parentAgent, path)
	case agentType == "":
	case parent != "" || transcript == "":
		ev.joinParent(parent, path)
	case filepath.IsAbs(transcript) && filepath.Base(transcript) == grokUpdates:
		ev.SubagentDir = filepath.Dir(transcript)
	}
	return ev
}
