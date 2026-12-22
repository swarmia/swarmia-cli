// Package events defines the local event log: one JSON record per line, each
// wrapping a raw agent hook payload. log-hook writes it; report reads it.
package events

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
)

// Format is the version of the record format this binary writes and reads.
// Binaries of different versions share a repository's log (every worktree
// does, and each may have its own swarmia-cli), so bump it when an older
// binary would lose or misread something in a new record: older binaries then
// leave such records in the log, as they are, for a newer one to fold. Every
// format's records must stay JSON objects with a "format" field.
//
// Format 2: shell changes in a worktree other than the record's (see
// FileChange.Root), which format 1 readers would place in the record's. A
// record without such changes is written as format 1, which every binary
// reads (see FormatOf).
//
// Format 3: records of GitHub Copilot and Grok Build (agents "copilot" and
// "cursor"), which older binaries would drop as an unknown agent's.
const Format = 3

// FormatOf is the format to write rec in: the oldest that holds it.
func FormatOf(rec Record) int {
	switch rec.Agent {
	case "copilot", "cursor":
		return 3
	}
	for _, c := range rec.Changes {
		if c.Root != "" {
			return 2
		}
	}
	return 1
}

// Record is one line of the log.
type Record struct {
	// Format is the record's format (see Format); 0 in records from before the
	// field, which are format 1.
	Format   int    `json:"format,omitempty"`
	LoggedAt string `json:"logged_at"`     // RFC 3339, UTC
	Git      *Git   `json:"git,omitempty"` // omitted outside a repo
	// Agent is the coding agent that sent the event (see internal/agent).
	// Records from before the field are all from Claude Code.
	Agent string          `json:"agent,omitempty"`
	Event json.RawMessage `json:"event"` // the hook payload, verbatim
	// Changes holds what a shell command authored in the working tree, on the
	// record of the hook event that ended it (see internal/snapshot). On an edit
	// tool's, it holds the edit instead of the payload, which may lack part of it.
	Changes []FileChange `json:"changes,omitempty"`
	// Snapshot, on the records of a shell command (or an edit tool, see
	// SnapshotNoOriginal and SnapshotUnchanged), says why its changes weren't looked for:
	// SnapshotReadOnly, or SnapshotOverBudget / SnapshotSkipped /
	// SnapshotFailed / SnapshotGitOperation / SnapshotBackground when they
	// went unrecorded, all of them or those in some worktree or file. Older
	// binaries ignore it, losing only that.
	Snapshot string `json:"snapshot,omitempty"`
	// Snapshotted, on a shell command's records, lists the worktree roots it
	// was snapshotted in (see snapshot.Scope): its changes anywhere else went
	// unrecorded.
	Snapshotted []string `json:"snapshotted,omitempty"`
	// PromptsOff has the worktrees the event is about in which prompts are withheld, each
	// with the file that says so (see config.OptOutFile): one may be removed before a run
	// sees it. Older binaries ignore it.
	PromptsOff map[string]string `json:"prompts_off,omitempty"`
	// AgentWrapper is the app the agent runs in (see agent.Wrapper).
	// Older binaries ignore it, losing only that.
	AgentWrapper string `json:"agent_wrapper,omitempty"`
}

// Values of Record.Snapshot.
const (
	SnapshotReadOnly   = "read-only"
	SnapshotOverBudget = "over-budget"
	// SnapshotSkipped: every worktree it went unrecorded in was skipped,
	// because recent snapshots there got nowhere in time (see
	// snapshot.Before). Older binaries don't count it as unrecorded.
	SnapshotSkipped = "skipped"
	SnapshotFailed  = "failed"
	// SnapshotGitOperation: the command left a rebase or the like stopped
	// without naming the commit it applies (see snapshot.ErrUnknownSource).
	SnapshotGitOperation = "git-operation"
	// SnapshotBackground: the command outlived its tool call, so its edits
	// can't be separated from later work.
	SnapshotBackground = "background"
	// SnapshotNoOriginal, on an edit tool's record: its payload doesn't say what it
	// replaced, and the file's content from before isn't known either.
	SnapshotNoOriginal = "no-original"
	// SnapshotUnchanged, on an edit tool's record: compared with before, the file has no
	// new lines, or another call's record already has them.
	SnapshotUnchanged = "unchanged"
)

// FileChange is one file a shell command or an edit tool changed: its worktree
// (Root, empty for the record's own, Git.Root), its path there, and hunks in
// diff-style lines, "+" for lines it authored, " " for context. An edit's first
// hunk also has the lines the whole edit replaced, with "-".
type FileChange struct {
	Root  string     `json:"root,omitempty"`
	Path  string     `json:"path"`
	Hunks [][]string `json:"hunks"`
}

// JoinReplaced leaves the "-" lines, the same in each hunk of an edit, in the first alone.
func JoinReplaced(hunks [][]string) [][]string {
	for i := 1; i < len(hunks); i++ {
		hunks[i] = hunks[i][:replacedAt(hunks[i])]
	}
	return hunks
}

// SpreadReplaced undoes JoinReplaced.
func SpreadReplaced(hunks [][]string) [][]string {
	for i := 1; i < len(hunks); i++ {
		if replacedAt(hunks[i]) == len(hunks[i]) {
			hunks[i] = append(slices.Clip(hunks[i]), hunks[0][replacedAt(hunks[0]):]...)
		}
	}
	return hunks
}

// replacedAt is where a hunk's "-" lines start: they come last.
func replacedAt(hunk []string) int {
	if i := slices.IndexFunc(hunk, func(l string) bool { return strings.HasPrefix(l, "-") }); i >= 0 {
		return i
	}
	return len(hunk)
}

// Git is the project's repository position when the event was logged.
type Git struct {
	Root   string `json:"root,omitempty"`   // worktree top-level directory
	Head   string `json:"head,omitempty"`   // commit sha; empty on an unborn branch
	Branch string `json:"branch,omitempty"` // short name; empty when detached
}

// Newer reports whether the record is in a format newer than this binary's.
func (r Record) Newer() bool { return r.Format > Format }

// ReadFile parses a log file. A missing file is an empty log; lines that don't
// parse (a torn write, a future format) are skipped rather than failing.
func ReadFile(path string) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	return Read(f)
}

// Read parses log records from r; see ReadFile.
func Read(r io.Reader) ([]Record, error) {
	var recs []Record
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 256<<20) // Write payloads carry whole files
	for sc.Scan() {
		if rec, ok := Parse(sc.Bytes()); ok {
			recs = append(recs, rec)
		}
	}
	return recs, sc.Err()
}

// Parse parses one line of a log. ok is false if it isn't a record: a blank
// line, or a torn write.
func Parse(line []byte) (rec Record, ok bool) {
	if json.Unmarshal(line, &rec) != nil {
		return Record{}, false
	}
	return rec, len(rec.Event) > 0 || rec.Newer()
}
