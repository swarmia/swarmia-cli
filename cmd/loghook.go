package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/fslock"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
	"github.com/swarmia/swarmia-cli/internal/snapshot"
)

var (
	logFile               string
	logSkipIfProjectHooks bool
	logAgent              string
)

var logHookCmd = &cobra.Command{
	Use:   "log-hook",
	Short: "Log a coding agent's hook payload to a JSONL file",
	Long: "log-hook reads a hook payload from stdin and appends it to a JSONL file, one\n" +
		"event per line. It is meant to be registered as a hook command in a coding\n" +
		"agent's settings (see install) so that agent activity can later be attributed\n" +
		"to commits. --agent says which agent sends the payloads.\n\n" +
		"It is a passive logger: it always exits 0 and writes nothing to stdout, so it\n" +
		"can never block or interfere with the tool call that triggered it.",
	// SilenceUsage/SilenceErrors keep cobra from ever writing to stdout/stderr on
	// our behalf; RunE always returns nil so a logging failure can't fail the hook.
	SilenceUsage:  true,
	SilenceErrors: true,
	// Hook commands are committed to repositories, so binaries of different
	// versions run them: a flag added later must not fail an older binary's
	// hook on every event. Unknown flags are ignored; any other flag error is
	// reported and the event skipped, still exiting 0.
	FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true},
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := runLogHookRecovered(cmd.InOrStdin()); err != nil {
			// Non-blocking: surface in the transcript but still exit 0.
			fmt.Fprintf(os.Stderr, "swarmia-cli log-hook: %v\n", err)
		}
		return nil
	},
}

// runLogHookRecovered turns a panic in runLogHook into an error. A panic would
// exit 2, which Claude Code treats as blocking the tool call or the prompt.
func runLogHookRecovered(stdin io.Reader) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return runLogHook(stdin)
}

func init() {
	logHookCmd.Flags().StringVar(&logFile, "file", "", "path to the JSONL log file (overrides $SWARMIA_LOG_FILE and the default)")
	logHookCmd.Flags().BoolVar(&logSkipIfProjectHooks, strings.TrimPrefix(skipIfProjectHooksFlag, "--"), false,
		"do nothing if the project's own agent settings run swarmia-cli log-hook (set by user-scope installs)")
	logHookCmd.Flags().StringVar(&logAgent, "agent", agent.ClaudeCode.Name, "the agent sending the payloads: claude-code, codex or copilot")
	logHookCmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		fmt.Fprintf(os.Stderr, "swarmia-cli log-hook: %v\n", err)
		return nil
	})
	rootCmd.AddCommand(logHookCmd)
}

func runLogHook(stdin io.Reader) error {
	ag := agent.Lookup(logAgent)
	if ag == nil {
		return fmt.Errorf("unknown --agent %q", logAgent)
	}
	dir := projectDir()
	repo, repoErr := gitrepo.Find(dir)
	payload, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("reading stdin: %w", err)
	}
	payload = []byte(strings.TrimSpace(string(payload)))
	if len(payload) == 0 {
		// Nothing to log; don't write a blank line.
		return nil
	}
	if ag == agent.ClaudeCode && agent.IsCopilotPayload(payload) {
		ag = agent.Copilot
	}
	ev, _ := ag.Parse(payload)
	if logSkipIfProjectHooks && ag != agent.Copilot && projectHasLogHook(ag, dir, repo.Root, ev) {
		return nil // the project's own hook logs this event
	}

	// Preserve the payload verbatim when it is valid JSON. If it isn't (defensive
	// — Claude Code always sends JSON), store it as a JSON string so every line of
	// the file stays valid JSONL.
	var event json.RawMessage
	if json.Valid(payload) {
		event = json.RawMessage(payload)
	} else {
		encoded, err := json.Marshal(string(payload))
		if err != nil {
			return fmt.Errorf("encoding non-JSON payload: %w", err)
		}
		event = encoded
	}

	if ev.Name == "UserPromptSubmit" && agent.IsSuggestionPrompt(ag.Name, ev.TranscriptPath, ev.Prompt) {
		return nil
	}
	path, err := eventsPath(logFile)
	if err != nil {
		return fmt.Errorf("resolving log file: %w", err)
	}
	store := snapshot.Store{Dir: filepath.Join(filepath.Dir(path), "snapshots")}
	var receipt *os.File
	var receiptErr error
	if ag == agent.Copilot {
		store.Prune(time.Now())
		var release func()
		var recorded bool
		receipt, release, recorded, receiptErr = claimCopilotEvent(store.Dir, filepath.Base(path), payload)
		if recorded {
			return nil
		}
		if release != nil {
			defer release()
		}
	}
	rec := events.Record{LoggedAt: time.Now().UTC().Format(time.RFC3339), Agent: ag.Name, Event: event}
	// Best-effort: an unreadable repo state must not stop the event being logged.
	if repoErr == nil {
		if st, err := repo.ReadState(); err == nil {
			rec.Git = &events.Git{Root: repo.Root, Head: st.Head, Branch: st.Branch}
		}
	}
	if ev.Cwd == "" {
		ev.Cwd = dir // Claude Code's project directory, or where Codex runs hooks
	}
	touchWorkingSet(store, ev)
	snapshotShellCommand(store, ev, &rec)
	if ev.Name == "Stop" && ev.Response == "" {
		rec.Response = ag.TurnResponse(ev.TranscriptPath)
	}
	rec.Format = events.FormatOf(rec)
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encoding record: %w", err)
	}
	line = append(line, '\n')
	if err := appendLine(path, line); err != nil {
		return errors.Join(err, receiptErr)
	}
	if receipt != nil {
		if _, err := receipt.WriteString("1"); err != nil {
			receiptErr = fmt.Errorf("marking Copilot event recorded: %w", err)
		}
	}
	if shouldProcess(ev, path) {
		// Waiting at session end, so a periodic run already in progress can't
		// leave the session's last events unsent.
		startBackgroundProcess(path, ev.Name == "SessionEnd")
	}
	return receiptErr
}

// appendLine appends a single pre-serialized line under an exclusive file lock,
// so concurrent hook invocations (parallel tool calls, subagents) can't produce
// interleaved or corrupted lines.
func appendLine(path string, line []byte) error {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
	}

	// Owner-only: the log holds prompts and code from agent sessions.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("opening %s: %w", path, err)
	}
	defer f.Close()

	unlock, err := fslock.Lock(f)
	if err != nil {
		return fmt.Errorf("locking %s: %w", path, err)
	}
	defer unlock()

	if _, err := f.Write(line); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// projectHasLogHook reports whether the project's own hooks for the agent
// already run swarmia-cli log-hook, without our user-scope flag.
func projectHasLogHook(ag *agent.Agent, projectDir, repoRoot string, ev agent.Event) bool {
	for _, path := range ag.ProjectHooksFiles(projectDir, repoRoot) {
		if hooksFileHasEventLogHook(path, ev) {
			return true
		}
	}
	return false
}

// hooksFileHasEventLogHook checks the event and matcher, not just whether the
// file has a hook for some other event. User hooks that stand down themselves
// aren't project hooks.
func hooksFileHasEventLogHook(path string, ev agent.Event) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil {
		return false
	}
	hooks, _ := doc["hooks"].(map[string]any)
	entries, _ := hooks[ev.Name].([]any)
	for _, entry := range entries {
		group, _ := entry.(map[string]any)
		matcher, _ := group["matcher"].(string)
		if matcher != "" && matcher != "*" {
			matches, err := regexp.MatchString(matcher, ev.Tool.Name)
			if err != nil || ev.Tool.Name != "" && !matches {
				continue
			}
		}
		for _, hook := range append([]any{group}, asSlice(group, "hooks")...) {
			command := hookCommand(hook)
			if runsSwarmia(command, "log-hook") &&
				!strings.Contains(command, skipIfProjectHooksFlag) &&
				hookCommandAvailable(command) {
				return true
			}
		}
	}
	return false
}

// hookCommandAvailable recognizes the guards generated by install. Arbitrary
// custom shell commands cannot be evaluated safely, so retain the previous
// assumption that they run.
func hookCommandAvailable(command string) bool {
	if rest, ok := strings.CutPrefix(command, `[ ! -x "${CLAUDE_PROJECT_DIR}/`); ok {
		if rel, _, found := strings.Cut(rest, `"`); found {
			return isExecutable(filepath.Join(os.Getenv("CLAUDE_PROJECT_DIR")+"/", rel))
		}
	}
	if rest, ok := strings.CutPrefix(command, `d=$PWD; until [ -x "$d/`); ok {
		if rel, _, found := strings.Cut(rest, `"`); found {
			dir, _ := os.Getwd()
			for dir != "" {
				if isExecutable(filepath.Join(dir, rel)) {
					return true
				}
				parent := filepath.Dir(dir)
				if parent == dir {
					break
				}
				dir = parent
			}
			return false
		}
	}
	return true
}

// hooksFileRunsLogHook reports whether an agent's settings or hooks file runs
// swarmia-cli log-hook unconditionally (not as a user-scope hook that stands
// down for project hooks).
func hooksFileRunsLogHook(path string) bool {
	return hooksFileHasLogHook(path, false)
}

// hooksFileHasLogHook reports whether an agent's settings or hooks file runs
// swarmia-cli log-hook, counting user-scope hooks only if asked. Hooks are
// in matcher groups (Claude Code, Codex) or listed directly (Copilot).
func hooksFileHasLogHook(path string, userScope bool) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil {
		return false
	}
	hooks, _ := doc["hooks"].(map[string]any)
	for _, entries := range hooks {
		es, _ := entries.([]any)
		for _, e := range es {
			em, _ := e.(map[string]any)
			for _, h := range append([]any{em}, asSlice(em, "hooks")...) {
				if cmd := hookCommand(h); runsSwarmia(cmd, "log-hook") && (userScope || !strings.Contains(cmd, skipIfProjectHooksFlag)) {
					return true
				}
			}
		}
	}
	return false
}

// touchWorkingSet adds the worktrees a tool call works in, its file's and its
// working directory's, to the session's working set, which later shell
// commands are snapshotted in (see snapshot.Scope).
func touchWorkingSet(store snapshot.Store, ev agent.Event) {
	if ev.Tool.Name == "" {
		return
	}
	var roots []string
	if filepath.IsAbs(ev.Tool.File) {
		if repo, err := gitrepo.Find(filepath.Dir(ev.Tool.File)); err == nil {
			roots = append(roots, repo.Root)
		}
	}
	if repo, err := gitrepo.Find(ev.Cwd); err == nil {
		roots = append(roots, repo.Root)
	}
	store.Touch(ev.SessionID, roots...)
}

// snapshotShellCommand brackets a shell tool call: before it runs, it
// snapshots the dirty files of each worktree the call may write in (see
// snapshot.Scope); when it finishes (successfully or not), it records on rec
// what the command authored in them. Edits through the agent's own edit tools
// are in their payloads already, so only shell calls need this, and not
// read-only ones. Errors just mean changes go unrecorded in that worktree —
// logging the event matters more — and rec.Snapshot says so.
//
// When a shell outlives its tool call, discard its snapshot: a later diff
// would include unrelated work.
func snapshotShellCommand(store snapshot.Store, ev agent.Event, rec *events.Record) {
	if !ev.Tool.Shell || ev.Tool.UseID == "" {
		return
	}
	if ev.Tool.Running {
		if _, ok := store.Load(ev.Tool.UseID); ok {
			rec.Snapshot = events.SnapshotBackground
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), snapshot.Budget)
	defer cancel()
	switch ev.Name {
	case "PreToolUse":
		store.Prune(time.Now())
		if snapshot.ReadOnly(ev.Tool.Command) {
			rec.Snapshot = events.SnapshotReadOnly // so the command's end has nothing to diff
			return
		}
		repos := snapshot.Scope(ev.Tool.Command, ev.Cwd, store.WorkingSet(ev.SessionID))
		pre, err := store.Before(ctx, repos)
		if len(pre) > 0 {
			if serr := store.Save(ev.Tool.UseID, pre); err == nil {
				err = serr
			}
		}
		rec.Snapshot, rec.Snapshotted = snapshotMarker(err), slices.Sorted(maps.Keys(pre))
	case "PostToolUse", "PostToolUseFailure":
		recordShellChanges(store, ev, rec, ev.Tool.UseID)
	}
}

// recordShellChanges records on rec what the shell command whose snapshot was
// saved under id authored since.
func recordShellChanges(store snapshot.Store, ev agent.Event, rec *events.Record, id string) {
	pre, ok := store.Load(id)
	if !ok {
		return // read-only, or its start already says what went wrong
	}
	ctx, cancel := context.WithTimeout(context.Background(), snapshot.Budget)
	defer cancel()
	changes, err := store.After(ctx, pre)
	rec.Snapshot, rec.Snapshotted = snapshotMarker(err), slices.Sorted(maps.Keys(pre))
	own := ""
	if rec.Git != nil {
		own = rec.Git.Root
	}
	var changed []string
	for _, root := range slices.Sorted(maps.Keys(changes)) {
		changed = append(changed, root)
		for _, c := range changes[root] {
			fc := events.FileChange{Path: c.Path}
			if root != own {
				fc.Root = root
			}
			for _, h := range c.Hunks {
				fc.Hunks = append(fc.Hunks, h.Encode())
			}
			rec.Changes = append(rec.Changes, fc)
		}
	}
	store.Touch(ev.SessionID, changed...)
}

func snapshotMarker(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, snapshot.ErrBudget):
		return events.SnapshotOverBudget
	case errors.Is(err, snapshot.ErrUnknownSource):
		return events.SnapshotGitOperation
	}
	return events.SnapshotFailed
}

// shouldProcess decides when to fold the log in the background: when a session
// ends, when the log has grown large, and at the end of a turn once a resend
// interval has passed, so a session that never ends (a remote-control session
// in a container that is killed) is still delivered while it runs. The last two
// count from when a run last took the lock (see markRunStarted).
func shouldProcess(ev agent.Event, logPath string) bool {
	if ev.Name == "SessionEnd" {
		return true
	}
	since := sinceRunStarted(filepath.Dir(logPath), time.Now())
	if fi, err := os.Stat(logPath); err == nil && fi.Size() >= backgroundLogSize && since >= largeLogInterval {
		return true
	}
	return ev.Name == "Stop" && since >= deliver.MinResendInterval
}

const largeLogInterval = 5 * time.Minute
