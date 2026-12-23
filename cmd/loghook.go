package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/config"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/errlog"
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
// It writes the panic or error to the error log.
func runLogHookRecovered(stdin io.Reader) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
			stack := debug.Stack()
			logHookFailure(func() { errlog.Panic("panic_log_hook", "", r, stack) })
		}
	}()
	if err := runLogHook(stdin); err != nil {
		logHookFailure(func() { errlog.Error("log_hook_failed", "", err) })
		return err
	}
	return nil
}

// logHookFailure runs log after pointing the error log at the state
// directory, which it resolves again: the failure may have come before that.
func logHookFailure(log func()) {
	defer func() { recover() }()
	if path, err := eventsPath(logFile); err == nil {
		dir := errlog.Dir(path)
		if dir != "" {
			os.MkdirAll(dir, 0o700)
		}
		errlog.Setup(dir, "log-hook", version)
		log()
	}
}

func init() {
	logHookCmd.Flags().StringVar(&logFile, "file", "", "path to the JSONL log file (overrides $SWARMIA_LOG_FILE and the default)")
	logHookCmd.Flags().BoolVar(&logSkipIfProjectHooks, strings.TrimPrefix(skipIfProjectHooksFlag, "--"), false,
		"do nothing if the project's own agent settings run swarmia-cli log-hook (set by user-scope installs)")
	logHookCmd.Flags().StringVar(&logAgent, "agent", agent.ClaudeCode.Name, "the agent sending the payloads: claude-code, codex, copilot or cursor")
	logHookCmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		fmt.Fprintf(os.Stderr, "swarmia-cli log-hook: %v\n", err)
		logHookFailure(func() { errlog.Error("log_hook_flags", "", err) })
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
	// Other agents run a repository's Claude Code hooks too. The grok CLI's payloads
	// have a timestamp as Copilot's do, so Grok Build is checked for first.
	if ag == agent.ClaudeCode {
		switch {
		case agent.IsCursorPayload(payload):
			ag = agent.Cursor
		case agent.IsCopilotPayload(payload):
			ag = agent.Copilot
		}
	}
	ev, _ := ag.Parse(payload)
	claimEvent := eventClaims[ag] // set if several hooks may deliver one event
	if logSkipIfProjectHooks && claimEvent == nil && projectHasLogHook(ag, dir, repo.Root, ev) {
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
	store := snapshot.Store{Dir: filepath.Join(filepath.Dir(path), snapshotsDir)}
	var receipt *os.File
	var receiptErr error
	if claimEvent != nil {
		var release func()
		var recorded bool
		receipt, release, recorded, receiptErr = claimEvent(store.Dir, filepath.Base(path), payload)
		if recorded {
			return nil
		}
		if release != nil {
			defer release()
		}
	}
	rec := events.Record{
		LoggedAt:     time.Now().UTC().Format(time.RFC3339),
		Agent:        ag.Name,
		AgentWrapper: agent.Wrapper(),
		Event:        event,
	}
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
	settle := recordChanges(store, ev, &rec)
	rec.PromptsOff = promptsOff(ag, ev, rec)
	logged := false
	defer func() { settle(logged) }()
	rec.Format = events.FormatOf(rec)
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encoding record: %w", err)
	}
	line = append(line, '\n')
	err = appendLine(path, line)
	logged = err == nil
	if err == nil && receipt != nil {
		if _, werr := receipt.WriteString("1"); werr != nil {
			receiptErr = fmt.Errorf("marking %s event recorded: %w", ag.Title, werr)
		}
	}
	// Even if that failed: on a full disk, the background run is what frees space.
	if shouldProcess(ev, path) {
		// Waiting at session end, so a periodic run already in progress can't
		// leave the session's last events unsent.
		startBackgroundProcess(path, ev.Name == "SessionEnd")
	}
	if ev.MayBeLast {
		// If a run is due, this one doesn't wait. It tries again if it can't deliver.
		startDelayedProcess(path)
	}
	return errors.Join(err, receiptErr)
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
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("opening %s: %w", path, err)
	}
	defer f.Close()

	unlock, err := fslock.Lock(f)
	if err != nil {
		return fmt.Errorf("locking %s: %w", path, err)
	}
	defer unlock()

	// A hook killed mid-write leaves a torn last line; start after it, so only
	// that line is lost.
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, fi.Size()-1); err == nil && last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(line); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// projectHasLogHook reports whether the project's own hooks for the agent
// already run swarmia-cli log-hook for ev, without our user-scope flag. A hook
// that runs swarmia-cli from $PATH counts only if it's there, and one that
// runs it from the repository only if it's there.
func projectHasLogHook(ag *agent.Agent, projectDir, repoRoot string, ev agent.Event) bool {
	onPath := sync.OnceValue(func() bool {
		_, err := exec.LookPath(binaryName)
		return err == nil || errors.Is(err, exec.ErrDot)
	})
	for _, path := range ag.ProjectHooksFiles(projectDir, repoRoot) {
		for _, cmd := range eventLogHookCommands(path, ev) {
			if runsFromPath(cmd) {
				if onPath() {
					return true
				}
			} else if hookCommandAvailable(cmd) {
				return true
			}
		}
	}
	return false
}

// runsFromPath reports whether a hook command runs swarmia-cli log-hook from
// $PATH, bare or guarded.
func runsFromPath(command string) bool {
	for _, prefix := range []string{binaryName + " ", onPathCommand(binaryName, "")} {
		if rest, ok := strings.CutPrefix(command, prefix); ok && (rest == "log-hook" || strings.HasPrefix(rest, "log-hook ")) {
			return true
		}
	}
	return false
}

// eventLogHookCommands are the commands in an agent's settings or hooks file
// that run swarmia-cli log-hook unconditionally for ev: under its event, with
// a matcher that takes its tool. A matcher Go can't parse (the agents' regular
// expressions have lookahead, Go's don't) counts as taking it: standing down
// for a hook that didn't log the event loses it, but logging alongside one
// that did counts it twice.
func eventLogHookCommands(path string, ev agent.Event) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	hooks, _ := doc["hooks"].(map[string]any)
	entries, _ := hooks[ev.Name].([]any)
	var out []string
	for _, entry := range entries {
		group, _ := entry.(map[string]any)
		matcher, _ := group["matcher"].(string)
		if matcher != "" && matcher != "*" {
			matches, err := regexp.MatchString(matcher, ev.Tool.Name)
			if err == nil && ev.Tool.Name != "" && !matches {
				continue
			}
		}
		for _, hook := range append([]any{group}, asSlice(group, "hooks")...) {
			if cmd := hookCommand(hook); runsSwarmia(cmd, "log-hook") && !strings.Contains(cmd, skipIfProjectHooksFlag) {
				out = append(out, cmd)
			}
		}
	}
	return out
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
	return len(logHookCommands(path)) > 0
}

// logHookCommands are the commands in an agent's settings or hooks file that
// run swarmia-cli log-hook unconditionally.
func logHookCommands(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	return logHookCommandsIn(doc)
}

// logHookCommandsIn is logHookCommands for a parsed settings or hooks file.
func logHookCommandsIn(doc map[string]any) []string {
	var out []string
	for _, cmd := range allLogHookCommandsIn(doc) {
		if !strings.Contains(cmd, skipIfProjectHooksFlag) {
			out = append(out, cmd)
		}
	}
	return out
}

// allLogHookCommandsIn is every command in a parsed settings or hooks file
// that runs swarmia-cli log-hook, user-scope ones included. Hooks are in
// matcher groups (Claude Code, Codex) or listed directly (Copilot).
func allLogHookCommandsIn(doc map[string]any) []string {
	var out []string
	hooks, _ := doc["hooks"].(map[string]any)
	for _, entries := range hooks {
		es, _ := entries.([]any)
		for _, e := range es {
			em, _ := e.(map[string]any)
			for _, h := range append([]any{em}, asSlice(em, "hooks")...) {
				if cmd := hookCommand(h); runsSwarmia(cmd, "log-hook") {
					out = append(out, cmd)
				}
			}
		}
	}
	return out
}

// touchWorkingSet adds the worktrees a tool call works in to the session's working
// set, which later shell commands are snapshotted in (see snapshot.Scope).
func touchWorkingSet(store snapshot.Store, ev agent.Event) {
	if ev.Tool.Name != "" {
		store.Touch(ev.SessionID, toolWorktrees(ev)...)
	}
}

// toolWorktrees are the worktrees of a tool call's file and its working directory.
func toolWorktrees(ev agent.Event) (roots []string) {
	if filepath.IsAbs(ev.Tool.File) {
		if repo, err := gitrepo.Find(filepath.Dir(ev.Tool.File)); err == nil {
			roots = append(roots, repo.Root)
		}
	}
	if repo, err := gitrepo.Find(ev.Cwd); err == nil {
		roots = append(roots, repo.Root)
	}
	return roots
}

// promptsOff is Record.PromptsOff for the worktrees that a tool call worked in, or
// changed files in.
func promptsOff(ag *agent.Agent, ev agent.Event, rec events.Record) map[string]string {
	if ev.Tool.Name == "" {
		return nil
	}
	off := map[string]string{}
	roots := toolWorktrees(ev)
	for _, c := range rec.Changes {
		roots = append(roots, c.Root)
	}
	if ev.Tool.Edits && ev.Tool.File == "" { // a patch, which names its files inside
		dirs := map[string]bool{}
		ag.Edits(rec.Event, func(path string) (root, rel string, ok bool) {
			dirs[filepath.Dir(path)] = true
			return "", "", false // so it doesn't compare lines
		})
		for dir := range dirs {
			if repo, err := gitrepo.Find(dir); err == nil {
				roots = append(roots, repo.Root)
			}
		}
	}
	slices.Sort(roots)
	for _, root := range slices.Compact(roots) {
		if root == "" {
			continue
		}
		if file := config.OptOutFile(root); file != "" {
			off[root] = file
		}
	}
	return off
}

// recordChanges records on rec what a tool call changed, for those whose payloads
// don't say. The caller calls settle once the record is logged or not.
func recordChanges(store snapshot.Store, ev agent.Event, rec *events.Record) (settle func(logged bool)) {
	if ev.Tool.SaveBefore {
		return snapshotEdit(store, ev, rec)
	}
	return snapshotShellCommand(store, ev, rec)
}

// settleClaimed is the settle of a hook that claimed what was saved for id.
func settleClaimed(store snapshot.Store, id string) func(logged bool) {
	return func(logged bool) {
		if logged {
			store.Discard(id)
		} else {
			store.Unclaim(id)
		}
	}
}

// snapshotShellCommand brackets a shell tool call: before it runs, it
// snapshots the dirty files of each worktree the call may write in (see
// snapshot.Scope); when it finishes (successfully or not), it records on rec
// what the command authored in them. Edits through the agent's own edit tools
// are in their payloads or found by snapshotEdit, so only shell calls need this,
// and not read-only ones. Errors just mean changes go unrecorded in that worktree —
// logging the event matters more — and rec.Snapshot says so.
//
// When a shell outlives its tool call, discard its snapshot: a later diff
// would include unrelated work.
//
// At a command's end, it claims the snapshot (see snapshot.Store.Load). The
// function it returns, called once the record is logged or not, discards it,
// or gives it back for another copy of the hook to log the record with.
func snapshotShellCommand(store snapshot.Store, ev agent.Event, rec *events.Record) (settle func(logged bool)) {
	settle = func(bool) {}
	if !ev.Tool.Shell || ev.Tool.UseID == "" {
		return
	}
	claimed := settleClaimed(store, ev.Tool.UseID)
	if ev.Tool.Running {
		if _, ok := store.Load(ev.Tool.UseID); ok {
			rec.Snapshot = events.SnapshotBackground
			settle = claimed
		}
		return
	}
	// Finding which worktrees to snapshot comes out of the same Budget, so the
	// agent waits no longer; a snapshot left short of it doesn't count against
	// its worktree (see snapshot.Before).
	ctx, cancel := context.WithTimeout(context.Background(), snapshot.Budget)
	defer cancel()
	switch ev.Name {
	case "PreToolUse":
		if snapshot.ReadOnly(ev.Tool.Command) {
			rec.Snapshot = events.SnapshotReadOnly // so the command's end has nothing to diff
			return
		}
		repos := scope(ev.Tool.Command, ev.Cwd, store.WorkingSet(ev.SessionID))
		pre, err := store.Before(ctx, repos)
		if len(pre) > 0 {
			if serr := store.Save(ev.Tool.UseID, pre); serr != nil {
				err, pre = serr, nil // nothing kept for the command's end, in any worktree
			}
		}
		rec.Snapshot, rec.Snapshotted = snapshotMarker(err), slices.Sorted(maps.Keys(pre))
	case "PostToolUse", "PostToolUseFailure":
		pre, ok := store.Load(ev.Tool.UseID)
		if !ok {
			return // read-only, its start already says what went wrong, or another copy of this hook has it
		}
		settle = claimed // only by the hook that claimed it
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
				fc.Hunks = attribution.EncodeHunks(c.Hunks)
				rec.Changes = append(rec.Changes, fc)
			}
		}
		store.Touch(ev.SessionID, changed...)
	}
	return
}

// scope is snapshot.Scope; tests slow it down.
var scope = snapshot.Scope

func snapshotMarker(err error) string {
	switch {
	case err == nil:
		return ""
	case snapshot.OnlySkipped(err):
		return events.SnapshotSkipped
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
	if ev.Name == "SessionEnd" && ev.SubagentDir == "" { // a subagent's session is its parent's
		return true
	}
	since := sinceRunStarted(filepath.Dir(logPath), time.Now())
	if fi, err := os.Stat(logPath); err == nil && fi.Size() >= backgroundLogSize && since >= largeLogInterval {
		return true
	}
	return ev.Name == "Stop" && !ev.MayBeLast && resendDue(filepath.Dir(logPath), time.Now())
}

// resendDue reports whether the last run started MinResendInterval ago or earlier. A
// run then sends every changed session; one sooner holds back those just sent.
func resendDue(stateDir string, now time.Time) bool {
	since := sinceRunStarted(stateDir, now)
	return since < 0 || since >= deliver.MinResendInterval // negative if the clock was set back
}

const largeLogInterval = 5 * time.Minute
