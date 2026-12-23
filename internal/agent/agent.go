// Package agent describes the coding agents swarmia-cli supports: how each is
// named in the event log, where a project configures its hooks, and how its
// hook payloads map onto the one shape the rest of swarmia-cli reads.
// It also detects the app an agent runs in (see Wrapper).
package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/codex"
	"github.com/swarmia/swarmia-cli/internal/usage"
)

// Agent is one supported coding agent.
type Agent struct {
	// Name identifies the agent in the event log, in session payloads and in
	// log-hook's --agent flag.
	Name string
	// Title is its name for people.
	Title string
	// ConfigDir is the agent's directory in a project, e.g. ".claude".
	ConfigDir string
	// hooksFiles names the file that configures hooks in each scope the agent
	// has: in ConfigDir for project and local scope, in userDir for user scope.
	hooksFiles map[Scope]string
	userDir    func() (string, error)
	// Transcript is the format of the agent's session transcripts, which
	// hold its token usage.
	Transcript usage.Format
	// hooksAtRepoRoot is set for agents that run hooks in the session's working
	// directory without saying where the project is: their project is the
	// enclosing repository.
	hooksAtRepoRoot bool
	// reportsFailures is set for agents that send failed tool calls as
	// PostToolUseFailure, so a PostToolUse is a success. Other agents send both
	// as PostToolUse.
	reportsFailures bool
	// injectedPrompt matches a prompt the agent submitted itself, such as a
	// background task's notification, which its prompt hook also sees.
	injectedPrompt *regexp.Regexp
	isEditTool     func(name string) bool
	isShellTool    func(name string) bool
	// isSkillTool is the agent's tool for loading a skill, if it has one.
	isSkillTool func(name string) bool
	edits       func(payload []byte, locate attribution.Locator) []attribution.Edit
	// copilot is set for GitHub Copilot, whose Claude-shaped payloads differ
	// in the details (see parseCopilot).
	copilot bool
	// parse reads a payload that isn't Claude-shaped, instead of Parse.
	parse func(payload []byte) (Event, bool)
}

var ClaudeCode = &Agent{
	Name:            "claude-code",
	Title:           "Claude Code",
	ConfigDir:       ".claude",
	hooksFiles:      map[Scope]string{ScopeProject: "settings.json", ScopeLocal: "settings.local.json", ScopeUser: "settings.json"},
	userDir:         claudeConfigDir,
	Transcript:      usage.ClaudeTranscript,
	reportsFailures: true,
	injectedPrompt:  claudeInjectedPrompt,
	isEditTool:      attribution.IsClaudeEditTool,
	isShellTool:     func(name string) bool { return name == "Bash" },
	isSkillTool:     func(name string) bool { return name == "Skill" },
	edits: func(payload []byte, locate attribution.Locator) []attribution.Edit {
		if e, ok := attribution.ClaudeEdit(payload, locate); ok {
			return []attribution.Edit{e}
		}
		return nil
	},
}

var Codex = &Agent{
	Name:            "codex",
	Title:           "Codex",
	ConfigDir:       ".codex",
	hooksFiles:      map[Scope]string{ScopeProject: codex.HooksFile, ScopeUser: codex.HooksFile},
	userDir:         codex.Home,
	Transcript:      usage.CodexRollout,
	hooksAtRepoRoot: true,
	isEditTool:      attribution.IsCodexPatchTool,
	isShellTool:     func(name string) bool { return name == "Bash" },
	edits:           attribution.CodexEdits,
}

// IsSuggestionPrompt recognizes the opening line Codex uses in a separate,
// transcriptless session to generate a suggested next message for its UI.
func IsSuggestionPrompt(agentName, transcriptPath, prompt string) bool {
	if agentName != Codex.Name || transcriptPath != "" {
		return false
	}
	line, _, _ := strings.Cut(prompt, "\n")
	return strings.TrimSuffix(line, "\r") == "This is an app-generated request for a suggested next user message. The user did not write this message."
}

// Copilot is GitHub Copilot's agent, in Copilot CLI, VS Code and the GitHub
// Copilot app, which share its hooks. Configured under Claude Code's event
// names (PreToolUse, not preToolUse), its hooks send Claude-shaped payloads
// with Claude tool names (Bash, Edit, Write); the tools' inputs are its own
// (see attribution.CopilotEdits). It also runs a repository's Claude Code
// hooks (see IsCopilotPayload).
var Copilot = &Agent{
	Name:      "copilot",
	Title:     "GitHub Copilot",
	ConfigDir: ".github",
	hooksFiles: map[Scope]string{ScopeProject: filepath.Join("hooks", CopilotHooksFile),
		ScopeLocal: filepath.Join("copilot", "settings.local.json"), ScopeUser: filepath.Join("hooks", CopilotHooksFile)},
	userDir:         copilotHome,
	Transcript:      usage.CopilotEvents,
	reportsFailures: true,
	isEditTool:      attribution.IsCopilotEditTool,
	isShellTool:     func(name string) bool { return name == "Bash" },
	edits:           attribution.CopilotEdits,
	copilot:         true,
}

// CopilotHooksFile is the hooks file swarmia-cli owns among Copilot's
// .github/hooks/*.json (project scope) and ~/.copilot/hooks/*.json (user).
const CopilotHooksFile = "swarmia.json"

// copilotHome is Copilot's user configuration directory.
func copilotHome() (string, error) {
	if dir := os.Getenv("COPILOT_HOME"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".copilot"), nil
}

// IsCopilotPayload reports whether a hook payload came from GitHub Copilot.
// Copilot runs a repository's Claude Code hooks too, sending them its own
// payloads, which carry a timestamp that Claude Code's lack. So do the grok CLI's:
// check IsCursorPayload first.
func IsCopilotPayload(payload []byte) bool {
	var p struct {
		HookEventName string `json:"hook_event_name"`
		Timestamp     any    `json:"timestamp"`
	}
	if json.Unmarshal(payload, &p) != nil || p.HookEventName == "" {
		return false
	}
	ts, ok := p.Timestamp.(string)
	return ok && ts != ""
}

// claudeInjectedPrompt matches a prompt made only of the blocks Claude Code
// submits for a background task (<task-notification>) or a subagent reporting
// back (<agent-message>).
var claudeInjectedPrompt = regexp.MustCompile(`^\s*(?:<(?:task-notification|agent-message)\b[^>]*>(?s:.*?)</(?:task-notification|agent-message)>\s*)+$`)

// systemReminder matches a <system-reminder> block, with the whitespace after
// it: context the agent or one of its hooks (e.g. one creating a worktree)
// adds to a prompt, which the developer didn't write.
var systemReminder = regexp.MustCompile(`(?s)<system-reminder\b[^>]*>.*?</system-reminder>\s*`)

// PromptText is the developer's part of a prompt: without the
// <system-reminder> blocks added to it. A prompt made only of them is "".
func PromptText(prompt string) string {
	if !strings.Contains(prompt, "<system-reminder") {
		return prompt
	}
	return strings.TrimSpace(systemReminder.ReplaceAllString(prompt, ""))
}

// claudeConfigDir is Claude Code's user configuration directory.
func claudeConfigDir() (string, error) {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude"), nil
}

// All lists the supported agents.
var All = []*Agent{ClaudeCode, Codex, Copilot, Cursor}

// Lookup returns the agent with the given name, or nil.
func Lookup(name string) *Agent {
	for _, a := range All {
		if a.Name == name {
			return a
		}
	}
	return nil
}

// OfRecord returns the agent that sent an event log record, from its agent
// field: empty in records that predate the field, all from Claude Code. It is
// nil for an agent this version doesn't know.
func OfRecord(name string) *Agent {
	if name == "" {
		return ClaudeCode
	}
	return Lookup(name)
}

// Event is a hook payload, in the fields swarmia-cli reads.
type Event struct {
	// Name is the hook event: SessionStart, UserPromptSubmit, PreToolUse,
	// PostToolUse, PostToolUseFailure, Stop, SessionEnd.
	Name           string
	SessionID      string
	TranscriptPath string
	// Cwd is the agent's working directory when it sent the event: where a
	// shell command runs.
	Cwd    string
	Model  string
	Prompt string
	// Injected is set for a prompt the agent submitted itself, not the person.
	Injected bool
	// TurnID identifies the turn a prompt starts or a Stop ends, if the agent says.
	TurnID string
	// FollowUp is set on the end of a turn that a stop hook's reply started.
	FollowUp bool
	// At is when the grok CLI sent the event, more exact than the log's whole seconds.
	At time.Time
	// Subagent is set on the events of a Grok Build subagent, part of its parent's session.
	Subagent bool
	// SubagentID is that subagent's own session id. The parent its payload names, now
	// SessionID, can be a subagent too (see GrokParents).
	SubagentID string
	// SubagentDir is set instead if the payload is a subagent's but doesn't name the parent:
	// where grok stores the subagent's session (see GrokParents).
	SubagentDir string
	// Response is the agent's final reply in a turn, on a Stop event.
	Response string
	// ReplyKey, on a Stop event whose payload doesn't carry the reply,
	// identifies the turn's end in the agent's transcript, where the reply is
	// found later (see usage.Tracker.TakeReply).
	ReplyKey string
	// Usage is what the turn consumed, on the end of one whose payload says so.
	Usage *usage.Totals
	// MayBeLast is set on a turn's end in an app that may never report the session's.
	MayBeLast bool
	// Tool is the tool call a tool event is about.
	Tool Tool
}

// Tool is a tool call.
type Tool struct {
	Name  string
	UseID string
	// File is the file the call works on, when its input names one.
	File string
	// Command is the shell command it runs, if any.
	Command string
	// Skill is the skill a skill tool call loads (Claude Code's Skill tool),
	// e.g. "db-migration" or "plugin:name". Its arguments aren't kept: they
	// are free text, like a prompt.
	Skill string
	// Edits is set for the agent's file-editing tools. Their payloads carry the
	// edits (see Agent.Edits), but some lack whole lines or the old text (see SaveBefore).
	Edits bool
	// SaveBefore is set for tools that edit files, or may, whose payloads may not say
	// which lines changed: log-hook finds them by the file's content from before the call.
	SaveBefore bool
	// Content is the whole file such a tool writes, or Replace the text it replaces.
	// Both are nil if the payload has them cut short.
	Content *string
	Replace *Replacement
	// BeforeUnknown is set on an edit whose payload doesn't say what it replaced.
	BeforeUnknown bool
	// Shell is set for shell tools, whose changes are found by snapshotting
	// the worktree around the call.
	Shell bool
	// Running means the shell command outlived its tool call.
	Running bool
	// Status is how a finished call ended: StatusOK, StatusFailed or
	// StatusInterrupted, or empty if the agent doesn't say.
	Status string
	// ExitCode is a failed shell command's exit status, when the agent
	// reports it. Successful calls have none: an agent may count some
	// nonzero exits (grep finding nothing) as success.
	ExitCode *int
}

// Replacement is a replacement of text in a file: its first occurrence, or All.
type Replacement struct {
	Old, New string
	All      bool
}

// Tool call statuses.
const (
	StatusOK          = "ok"
	StatusFailed      = "failed"
	StatusInterrupted = "interrupted"
)

// exitCodeRE matches the exit status Claude Code puts at the start of a failed
// shell command's error.
var exitCodeRE = regexp.MustCompile(`^Exit code (-?\d+)`)

// Parse reads a hook payload. ok is false if it isn't a JSON object.
func (a *Agent) Parse(payload []byte) (ev Event, ok bool) {
	if a.parse != nil {
		return a.parse(payload)
	}
	var p struct {
		HookEventName  string          `json:"hook_event_name"`
		SessionID      string          `json:"session_id"`
		TranscriptPath string          `json:"transcript_path"`
		Cwd            string          `json:"cwd"`
		Model          string          `json:"model"`
		Prompt         string          `json:"prompt"`
		LastAssistant  string          `json:"last_assistant_message"`
		ToolName       string          `json:"tool_name"`
		ToolUseID      string          `json:"tool_use_id"`
		ToolInput      toolInput       `json:"tool_input"`
		ToolResponse   json.RawMessage `json:"tool_response"`
		Error          string          `json:"error"`
		IsInterrupt    bool            `json:"is_interrupt"`
		// Copilot's
		ToolResult    copilotToolResult `json:"tool_result"`
		ParentAgentID string            `json:"parent_agent_id"`
		Timestamp     string            `json:"timestamp"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return Event{}, false
	}
	if a.copilot && p.ToolInput.FilePath == "" {
		p.ToolInput.FilePath = p.ToolInput.Path
	}
	ev = Event{Name: p.HookEventName, SessionID: p.SessionID, TranscriptPath: p.TranscriptPath,
		Cwd: p.Cwd, Model: p.Model, Prompt: PromptText(p.Prompt), Response: p.LastAssistant}
	// A prompt the agent submitted itself, or one with nothing but what it
	// adds to prompts.
	ev.Injected = a.injectedPrompt != nil && a.injectedPrompt.MatchString(p.Prompt) ||
		ev.Prompt == "" && p.Prompt != ""
	if p.ToolName != "" {
		ev.Tool = Tool{Name: p.ToolName, UseID: p.ToolUseID, File: p.ToolInput.FilePath,
			Edits: a.isEditTool(p.ToolName), Shell: a.isShellTool(p.ToolName)}
		if !ev.Tool.Edits { // an edit tool's command, if any, is its patch
			ev.Tool.Command = string(p.ToolInput.Command)
		}
		if a.isSkillTool != nil && a.isSkillTool(p.ToolName) {
			// Earlier versions named the skill in command. Either way,
			// nothing else of its input is kept: arguments are free text.
			ev.Tool.Skill = string(p.ToolInput.Skill)
			if ev.Tool.Skill == "" {
				ev.Tool.Skill = ev.Tool.Command
			}
			ev.Tool.Command = ""
		}
		if a.reportsFailures {
			ev.Tool.Status, ev.Tool.ExitCode = toolStatus(p.HookEventName, p.ToolResponse, p.Error, p.IsInterrupt, ev.Tool.Shell)
		}
	}
	if a.copilot {
		if in := p.ToolInput; ev.Tool.Edits && in.OldStr != "" {
			ev.Tool.SaveBefore, ev.Tool.Replace = true, &Replacement{Old: string(in.OldStr), New: string(in.NewStr)}
		}
		parseCopilot(&ev, p.ToolInput.Mode == "async", p.ToolResult, p.ParentAgentID, p.Timestamp)
	}
	return ev, true
}

// toolInput is the part of a tool call's input Parse reads.
type toolInput struct {
	FilePath string     `json:"file_path"`
	Command  textOrNone `json:"command"`
	Skill    textOrNone `json:"skill"`
	// Copilot's
	Path   string     `json:"path"`
	Mode   string     `json:"mode"`
	OldStr textOrNone `json:"old_str"`
	NewStr textOrNone `json:"new_str"`
}

// UnmarshalJSON reads a tool input that isn't an object (Copilot sends a
// patch as a bare string) as empty, instead of failing the payload.
func (in *toolInput) UnmarshalJSON(data []byte) error {
	type plain toolInput
	var p plain
	if json.Unmarshal(data, &p) == nil {
		*in = toolInput(p)
	}
	return nil
}

// copilotToolResult is a finished Copilot tool call's result.
type copilotToolResult struct {
	ResultType string `json:"result_type"`
	Text       string `json:"text_result_for_llm"`
}

// copilotShellDone matches how a Copilot shell's result says the command
// finished: "<shellId: 3 completed with exit code 1>".
var copilotShellDone = regexp.MustCompile(`<shellId: (\S+) completed with exit code (-?\d+)>`)

// copilotShellStarted matches an async shell's result: the command is still
// running.
var copilotShellStarted = regexp.MustCompile(`<command started in background with shellId: (\S+)>`)

// parseCopilot adapts a Copilot payload, which Parse has read as Claude
// Code's.
//
// A subagent's events carry its own session id, with its parent's as
// parent_agent_id: they're folded into the parent's session, its prompt as
// one the agent wrote, and its turn's end as a SubagentStop.
//
// A shell command that exits nonzero still succeeds as a tool call; only its
// result says how it exited. A background shell may still be running.
//
// The main agent's Stop carries no reply: its timestamp finds it in the
// session's events (see usage.ReplyKey).
func parseCopilot(ev *Event, async bool, result copilotToolResult, parent, timestamp string) {
	if parent != "" {
		ev.SessionID = copilotSessionID(ev.SessionID, parent)
		switch ev.Name {
		case "UserPromptSubmit":
			ev.Injected = true
		case "Stop", "SessionStart", "SessionEnd":
			ev.Name = "Subagent" + ev.Name
		}
	}
	if ev.Name == "Stop" {
		if at, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
			ev.ReplyKey = usage.ReplyKey(at)
		}
	}
	t := &ev.Tool
	if t.Shell && ev.Name == "PostToolUse" {
		// The command's own output comes first and may hold either marker,
		// so the last one says how the call ended.
		done := lastMatch(copilotShellDone, result.Text)
		started := lastMatch(copilotShellStarted, result.Text)
		switch {
		case done != nil && (started == nil || done[0] > started[0]):
			if n, err := strconv.Atoi(result.Text[done[4]:done[5]]); err == nil && n != 0 {
				t.Status, t.ExitCode = StatusFailed, &n
			}
		case started != nil || async:
			t.Running, t.Status = true, ""
		}
	}
}

// lastMatch is the index pairs of re's last match in s and its groups, as
// FindStringSubmatchIndex gives them; nil if there's none.
func lastMatch(re *regexp.Regexp, s string) []int {
	all := re.FindAllStringSubmatchIndex(s, -1)
	if len(all) == 0 {
		return nil
	}
	return all[len(all)-1]
}

// RecordSessionID returns the session a record belongs to, without parsing
// the rest of the event. Copilot's and grok's subagents belong to their parent
// session.
func (g *GrokParents) RecordSessionID(agentName string, payload []byte) string {
	var p struct {
		SessionID      string `json:"session_id"`
		ParentAgentID  string `json:"parent_agent_id"`
		AgentType      string `json:"agent_type"`
		TranscriptPath string `json:"transcript_path"`
	}
	_ = json.Unmarshal(payload, &p)
	switch OfRecord(agentName) {
	case Copilot:
		return copilotSessionID(p.SessionID, p.ParentAgentID)
	case Cursor:
		ev := cursorSession(p.SessionID, p.ParentAgentID, p.AgentType, p.TranscriptPath)
		g.Resolve(&ev)
		return ev.SessionID
	}
	return p.SessionID
}

func copilotSessionID(id, parent string) string {
	if parent != "" {
		return parent
	}
	return id
}

// toolStatus reads how a finished tool call ended from an agent that reports
// failures separately (see Agent.reportsFailures).
func toolStatus(hook string, response json.RawMessage, errText string, interrupt, shell bool) (string, *int) {
	switch hook {
	case "PostToolUse":
		var r struct {
			Interrupted bool `json:"interrupted"`
		}
		if json.Unmarshal(response, &r) == nil && r.Interrupted {
			return StatusInterrupted, nil
		}
		return StatusOK, nil
	case "PostToolUseFailure":
		var code *int
		if m := exitCodeRE.FindStringSubmatch(errText); shell && m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				code = &n
			}
		}
		if interrupt {
			return StatusInterrupted, code
		}
		return StatusFailed, code
	}
	return "", nil
}

// textOrNone is a string field that agents may also send as something else
// (an argv array, say), which reads as empty instead of failing the payload.
type textOrNone string

func (t *textOrNone) UnmarshalJSON(data []byte) error {
	var s string
	if json.Unmarshal(data, &s) == nil {
		*t = textOrNone(s)
	}
	return nil
}

// Edits extracts the file edits in a PostToolUse payload: the files the
// agent's edit tool changed that locate finds in a worktree, and the hunks it
// wrote. Shell commands aren't covered here: their changes come from worktree
// snapshots.
func (a *Agent) Edits(payload []byte, locate attribution.Locator) []attribution.Edit {
	return a.edits(payload, locate)
}

// Scope says which of an agent's settings files configures hooks.
type Scope string

const (
	// ScopeProject is the repo's shared, committed settings: hooks for everyone.
	ScopeProject Scope = "project"
	// ScopeLocal is the repo's personal, gitignored settings.
	ScopeLocal Scope = "local"
	// ScopeUser is the user's settings: every project on this machine, including
	// worktrees that lack the repo's untracked local settings.
	ScopeUser Scope = "user"
)

// Scopes lists every scope.
var Scopes = []Scope{ScopeProject, ScopeLocal, ScopeUser}

// NoScopeError is HooksFile's error for a scope the agent doesn't have.
type NoScopeError struct {
	Agent *Agent
	Scope Scope
}

func (e *NoScopeError) Error() string {
	kind := map[Scope]string{ScopeProject: "shared per-project", ScopeLocal: "personal per-project", ScopeUser: "per-user"}[e.Scope]
	return fmt.Sprintf("no %s scope (%s has no %s hooks file)", e.Scope, e.Agent.Title, kind)
}

// HooksFile is the file that configures the agent's hooks in a scope, for the
// project in dir. It fails for a scope the agent doesn't have.
func (a *Agent) HooksFile(dir string, scope Scope) (string, error) {
	name, ok := a.hooksFiles[scope]
	if !ok {
		return "", &NoScopeError{a, scope}
	}
	if scope == ScopeUser {
		home, err := a.userDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, name), nil
	}
	return filepath.Join(dir, a.ConfigDir, name), nil
}

// ProjectHooksFiles are the files where the project a hook runs in may
// configure the agent's hooks: its project and local scope. projectDir is the
// directory the agent passes to hooks (Claude Code's project directory), else
// where the hook runs; repoRoot is the enclosing repository's root, if any.
func (a *Agent) ProjectHooksFiles(projectDir, repoRoot string) []string {
	dir := projectDir
	if a.hooksAtRepoRoot {
		if repoRoot == "" {
			return nil
		}
		dir = repoRoot
	}
	var files []string
	for _, scope := range []Scope{ScopeProject, ScopeLocal} {
		if path, err := a.HooksFile(dir, scope); err == nil {
			files = append(files, path)
		}
	}
	return files
}
