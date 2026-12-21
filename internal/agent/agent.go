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
	"runtime"
	"strconv"
	"strings"

	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/codex"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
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
	// localAtRepoRoot is set for agents that keep the local-scope file at the
	// repository root (see LocalHooksDir), and still read one in the session's directory.
	localAtRepoRoot bool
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
}

var ClaudeCode = &Agent{
	Name:            "claude-code",
	Title:           "Claude Code",
	ConfigDir:       ".claude",
	hooksFiles:      map[Scope]string{ScopeProject: "settings.json", ScopeLocal: "settings.local.json", ScopeUser: "settings.json"},
	userDir:         claudeConfigDir,
	localAtRepoRoot: true,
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
var All = []*Agent{ClaudeCode, Codex}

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
	// Response is the agent's final reply in a turn, on a Stop event.
	Response string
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
	// Edits is set for the agent's file-editing tools, whose payloads carry
	// the edits (see Agent.Edits).
	Edits bool
	// Shell is set for shell tools, whose changes are found by snapshotting
	// the worktree around the call.
	Shell bool
	// Status is how a finished call ended: StatusOK, StatusFailed or
	// StatusInterrupted, or empty if the agent doesn't say.
	Status string
	// ExitCode is a failed shell command's exit status, when the agent
	// reports it. Successful calls have none: an agent may count some
	// nonzero exits (grep finding nothing) as success.
	ExitCode *int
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
	var p struct {
		HookEventName  string `json:"hook_event_name"`
		SessionID      string `json:"session_id"`
		TranscriptPath string `json:"transcript_path"`
		Cwd            string `json:"cwd"`
		Model          string `json:"model"`
		Prompt         string `json:"prompt"`
		LastAssistant  string `json:"last_assistant_message"`
		ToolName       string `json:"tool_name"`
		ToolUseID      string `json:"tool_use_id"`
		ToolInput      struct {
			FilePath string     `json:"file_path"`
			Command  textOrNone `json:"command"`
			Skill    textOrNone `json:"skill"`
		} `json:"tool_input"`
		ToolResponse json.RawMessage `json:"tool_response"`
		Error        string          `json:"error"`
		IsInterrupt  bool            `json:"is_interrupt"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return Event{}, false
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
	return ev, true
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

// HooksFile is the file that configures the agent's hooks in a scope, for
// sessions started in dir. It fails for a scope the agent doesn't have.
func (a *Agent) HooksFile(dir string, scope Scope) (string, error) {
	if scope == ScopeLocal && a.localAtRepoRoot {
		repo, _ := gitrepo.Find(dir)
		dir = LocalHooksDir(dir, repo)
	}
	return a.hooksFileIn(dir, scope)
}

func (a *Agent) hooksFileIn(dir string, scope Scope) (string, error) {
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
// where the hook runs; repo is the enclosing repository, if any.
func (a *Agent) ProjectHooksFiles(projectDir string, repo gitrepo.Repo) []string {
	dir := projectDir
	if a.hooksAtRepoRoot {
		if repo.Root == "" {
			return nil
		}
		dir = repo.Root
	}
	var files []string
	if path, err := a.hooksFileIn(dir, ScopeProject); err == nil {
		files = append(files, path)
	}
	return append(files, a.localHooksFiles(dir, repo)...)
}

// LocalHooksFiles are the local-scope files the agent reads for sessions
// started in dir, the one HooksFile names first.
func (a *Agent) LocalHooksFiles(dir string) []string {
	repo, _ := gitrepo.Find(dir)
	return a.localHooksFiles(dir, repo)
}

func (a *Agent) localHooksFiles(dir string, repo gitrepo.Repo) []string {
	inDir, err := a.hooksFileIn(dir, ScopeLocal)
	if err != nil {
		return nil
	}
	if !a.localAtRepoRoot {
		return []string{inDir}
	}
	root := LocalHooksDir(dir, repo)
	if root == dir || root == canonicalDir(dir) {
		return []string{inDir}
	}
	atRoot, _ := a.hooksFileIn(root, ScopeLocal)
	return []string{atRoot, inDir}
}

// LocalHooksDir is where Claude Code v2.1.211+ keeps .claude/settings.local.json for sessions started
// in dir: repo's root, the main checkout's in a worktree, or dir in the exceptions its docs list.
func LocalHooksDir(dir string, repo gitrepo.Repo) string {
	if runtime.GOOS == "windows" || repo.Root == "" {
		return dir
	}
	root := repo.Root
	if repo.CommonDir != repo.GitDir && filepath.Base(repo.CommonDir) == ".git" {
		root = filepath.Dir(repo.CommonDir)
	}
	if home, err := os.UserHomeDir(); err == nil && canonicalDir(home) == root {
		return dir
	}
	for _, p := range []string{root, filepath.Join(root, ".git"), filepath.Join(root, ".claude")} {
		if !ownedByUser(p) {
			return dir
		}
	}
	return root
}

func canonicalDir(dir string) string {
	if c, err := gitrepo.Canonical(dir); err == nil {
		return c
	}
	return filepath.Clean(dir)
}
