// Package report turns the local event log into per-session attribution: which
// lines of which commits came from each agent session. It folds the raw log
// into compact per-session records (see Store) and attributes each session's
// edits to commits. It only reads the log and the repository; nothing is sent
// anywhere.
package report

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
	"github.com/swarmia/swarmia-cli/internal/usage"
)

// Options configures attribution.
type Options struct {
	// FallbackRoot is the worktree of edits and shell changes from before they
	// recorded their own: records without a git root, and sessions stored in
	// format 2 or earlier. "" when the project isn't in a repository.
	FallbackRoot string
	// AuthorEmail, if set, gives the user's email in a worktree. It limits each
	// repository's candidate commits to the user's own: those authored with
	// that email, plus those the reflog shows were created on this machine
	// (covering other emails). "" considers all. In a busy repository this
	// keeps other people's commits out of the scan.
	AuthorEmail func(root string) string
	// Worktree, if set, describes the worktree at root, or reports false if it was removed
	// or can't be read. It is called once per root.
	Worktree func(root string) (Worktree, bool)
	// Removed, if set, describes what is known of a worktree that no run saw before it was
	// removed: its clone, with prompts withheld. False if it's still there.
	Removed func(root string) (Worktree, bool)
	// Origin, if set, gives the Slug of the clone with a git common dir, "" if unknown.
	Origin func(commonDir string) string
}

// noteWorktrees updates what each session knows about its worktrees.
func noteWorktrees(sessions []*Session, opts Options) {
	type seen struct {
		Worktree
		exists bool
	}
	known := map[string]seen{}
	origins := map[string]string{} // of removed worktrees, by git common dir
	note := func(s *Session, root string) {
		if root == "" {
			return
		}
		w, ok := known[root]
		if !ok {
			w.Worktree, w.exists = opts.Worktree(root)
			known[root] = w
		}
		before := s.Worktrees[root]
		if !w.exists && w.OptOut != "" { // only its configuration can be read
			before.Prompts, before.OptOut = false, w.OptOut
			s.noteWorktree(root, before)
		}
		if !w.exists && before.Seen() && opts.Origin != nil {
			slug, ok := origins[before.CommonDir]
			if !ok {
				slug = opts.Origin(before.CommonDir)
				origins[before.CommonDir] = slug
			}
			if slug != "" {
				before.Slug = slug
				s.noteWorktree(root, before)
			}
		}
		if w.exists {
			now := w.Worktree
			if now.SlugUnsure && before.Slug != "" {
				now.Slug = before.Slug
			}
			now.SlugUnsure = false
			if file := before.OptOut; file != "" && now.OptOut == "" && insideDir(root, file) {
				// Its file may be gone because the worktree is being removed.
				if _, err := os.Lstat(file); err != nil {
					now.Prompts, now.OptOut = false, file
				}
			}
			s.noteWorktree(root, now)
		}
	}
	for _, s := range sessions {
		func() {
			defer func() { // the payload needs the same, so building it marks the session
				if r := recover(); r != nil {
					errlog.Panic(FailedPayload, "", r, debug.Stack())
				}
			}()
			note(s, s.Root)
			if s.Root != "" && !s.Worktrees[s.Root].Seen() && opts.Removed != nil {
				if w, ok := opts.Removed(s.Root); ok {
					w.OptOut = s.Worktrees[s.Root].OptOut
					s.noteWorktree(s.Root, w)
				}
			}
			for _, t := range s.Tools {
				note(s, t.Root)
			}
			for _, e := range s.Edits {
				note(s, e.Root)
			}
			for root := range s.Worktrees { // some only from hooks
				note(s, root)
			}
		}()
	}
}

func (s *Session) noteWorktree(root string, w Worktree) {
	if s.Worktrees == nil {
		s.Worktrees = map[string]Worktree{}
	}
	s.Worktrees[root] = w
}

// Session is one agent session: what happened in it, and which committed lines
// came from it. It is what the Store keeps once the raw events are folded in.
type Session struct {
	// Format is the session file's format (see SessionFormat); 0 in files
	// from before the field, which are format 1.
	Format int    `json:"format,omitempty"`
	ID     string `json:"id"`
	Agent  string `json:"agent"`
	// Root is the worktree the session was started in, if it was started in
	// one.
	Root      string    `json:"root,omitempty"`
	Model     string    `json:"model,omitempty"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at"`
	// Turns are the session's prompts and the agent's work on each, in order.
	Turns []Turn `json:"turns,omitempty"`
	// Prompts is Turns in format 3 and earlier: prompts alone (see upgrade).
	Prompts []Turn `json:"prompts,omitempty"`
	Tools   []Tool `json:"tools,omitempty"`
	Edits   []Edit `json:"edits,omitempty"`
	// AILinesByRoot counts, per worktree root and file, the non-blank lines the
	// agent wrote that were still there after its last edit to the file — lines
	// it wrote and then replaced itself don't count.
	AILinesByRoot map[string]map[string]int `json:"ai_lines_by_root,omitempty"`
	// AILinesByPath is AILinesByRoot in format 2 and earlier, for the
	// project's worktree alone (see upgrade).
	AILinesByPath map[string]int `json:"ai_lines_by_path,omitempty"`
	// ShellUnrecorded counts shell commands whose changes weren't recorded, or
	// not all of them: snapshotting the worktree around them ran out of time,
	// was skipped (see ShellSkipped) or failed, or the command left a git
	// operation stopped on an unknown commit.
	ShellUnrecorded int `json:"shell_unrecorded,omitempty"`
	// ShellSkipped counts those of them that went unrecorded only in
	// worktrees skipped because earlier snapshots there ran out of time.
	ShellSkipped int `json:"shell_skipped,omitempty"`
	// ShellUnrecordedRecent holds the latest commands counted in
	// ShellUnrecorded, so each counts once (see countUnrecorded). It's kept
	// when the session ends, as a command's end can be logged after the
	// session's. Older binaries drop it, which can only count a command twice.
	ShellUnrecordedRecent []UnrecordedCommand `json:"shell_unrecorded_recent,omitempty"`
	// EditsUnrecorded counts edits left out because what they replaced isn't
	// known (see events.SnapshotNoOriginal).
	EditsUnrecorded int `json:"edits_unrecorded,omitempty"`
	// GrokEvents identifies the latest Grok Build events folded in, so one that two
	// hooks logged counts once (see addGrokEvent).
	GrokEvents []string `json:"grok_events,omitempty"`
	// GrokSubagents are the ids of the subagents whose events are in this session. They
	// stay in it, even if grok's stored sessions no longer say so.
	GrokSubagents []string `json:"grok_subagents,omitempty"`
	// GrokStartedAt is StartedAt as the grok CLI gave it, with fractions of a second.
	GrokStartedAt *time.Time   `json:"grok_started_at,omitempty"`
	Attribution   *Attribution `json:"attribution,omitempty"`
	// AgentWrapper is the app the agent runs in.
	// The first one seen wins, as for Model.
	AgentWrapper string `json:"agent_wrapper,omitempty"`
	// Ended is set once the agent reported the session's end.
	Ended bool `json:"ended,omitempty"`
	// TranscriptPath is the agent's transcript of the session (from its hook
	// payloads); Usage holds the token counts read from it.
	TranscriptPath string         `json:"transcript_path,omitempty"`
	Usage          *usage.Tracker `json:"usage,omitempty"`
	// Worktrees describes the worktrees the session worked in, by root, as they were the
	// last time a run saw them (see Options.Worktree).
	Worktrees map[string]Worktree `json:"worktrees,omitempty"`
	// Delivery records the last payload sent to Swarmia for this session.
	Delivery *Delivery `json:"delivery,omitempty"`
	// Failed holds the codes of the stages that panicked on this session the
	// last time they ran (see Try).
	Failed []string `json:"failed,omitempty"`
	// LastRecord is the key of the last log record folded into the session
	// (see Fold).
	LastRecord string `json:"last_record,omitempty"`
	// LastBatch identifies the session's log lines LastRecord came from (see
	// foldLog).
	LastBatch string `json:"last_batch,omitempty"`
	// Partial is set when the session's earlier file couldn't be parsed and
	// was set aside, so the session lacks what that file held. It isn't sent.
	Partial bool `json:"partial,omitempty"`

	// own counts, per file, the lines the agent added and hasn't replaced since, by
	// their normalized text: a formatter may have changed them (see applyOwn).
	own map[fileKey]map[string]int
}

// Worktree is what is needed to know about a worktree, also once it is removed.
type Worktree struct {
	CommonDir   string `json:"common_dir,omitempty"` // see gitrepo.Repo
	Slug        string `json:"slug,omitempty"`       // see payload.RepoSlug; "" if it can't be identified, and then never sent
	Prompts     bool   `json:"prompts"`              // its configuration lets prompts and replies be shared
	AuthorEmail string `json:"author_email,omitempty"`
	OptOut      string `json:"opt_out,omitempty"` // the file that withholds them (see config.OptOutFile)
	// SlugUnsure: its remote's SSH host couldn't be resolved, so Slug may have an alias.
	SlugUnsure bool `json:"-"`
}

// Seen reports whether a run saw the worktree. If not, only OptOut is known, from a hook.
func (w Worktree) Seen() bool { return w.CommonDir != "" }

// UnrecordedCommand is a shell command counted in ShellUnrecorded: its tool
// use id, and whether it's counted in ShellSkipped too.
type UnrecordedCommand struct {
	ID      string `json:"id"`
	Skipped bool   `json:"skipped,omitempty"`
}

// Delivery is the outcome of the last delivery attempt that reached the
// server for a session's part. Hash identifies the payload, so an unchanged
// part isn't sent again; Rejected holds the server's reason if it refused it.
// CLIVersions are the versions that have sent this payload: a rejected part is
// retried once by each other version.
type Delivery struct {
	Hash        string    `json:"hash"`
	SentAt      time.Time `json:"sent_at"`
	Rejected    string    `json:"rejected,omitempty"`
	CLIVersions []string  `json:"cli_versions,omitempty"`
}

// Turn is one prompt and the agent's work on it: from the prompt's
// submission to the agent's final reply, which its Stop hook reports. A turn
// the developer interrupted, or one still going, has no end.
type Turn struct {
	At time.Time `json:"at"`
	// Text is the prompt; Automatic marks a prompt the agent submitted itself
	// (a background task's notification, a subagent's report), whose text
	// isn't kept.
	Text      string `json:"text,omitempty"`
	Automatic bool   `json:"automatic,omitempty"`
	ID        string `json:"id,omitempty"` // the agent's id for the turn, if it has one
	// EndedAt is when the agent ended the turn, and Response the text it
	// ended it with: its final reply, not its narration between tool calls.
	EndedAt  *time.Time `json:"ended_at,omitempty"`
	Response string     `json:"response,omitempty"`
	// ReplyKey is set while the reply is yet to be read from the agent's
	// transcript, for agents whose Stop doesn't carry it (see UpdateUsage).
	// Older binaries drop it, losing only that reply.
	ReplyKey string `json:"reply_key,omitempty"`
}

// PromptCount counts the developer's prompts: turns that weren't automatic.
func (s *Session) PromptCount() int {
	n := 0
	for _, t := range s.Turns {
		if !t.Automatic {
			n++
		}
	}
	return n
}

// ResponseCount counts the turns the agent ended with a reply.
func (s *Session) ResponseCount() int {
	n := 0
	for _, t := range s.Turns {
		if t.Response != "" {
			n++
		}
	}
	return n
}

// LastActivity is when the developer last worked in s: the latest prompt,
// reply, tool call or edit, and false if there was none. Unlike EndedAt, it
// isn't the session starting or ending, which can come long after (a session
// resumed only to look at it, a terminal closed days later). An automatic
// turn (a background task's notification) and the work in it don't count:
// it can come hours after the developer left.
func (s *Session) LastActivity() (time.Time, bool) {
	var last time.Time
	later := func(at time.Time) {
		if at.After(last) {
			last = at
		}
	}
	// automatic reports whether at falls in an automatic turn: the latest
	// turn started by then is one. Turns are in order.
	automatic := func(at time.Time) bool {
		for i := len(s.Turns) - 1; i >= 0; i-- {
			if !s.Turns[i].At.After(at) {
				return s.Turns[i].Automatic
			}
		}
		return false
	}
	for _, t := range s.Turns {
		if t.Automatic {
			continue
		}
		later(t.At)
		if t.EndedAt != nil {
			later(*t.EndedAt)
		}
	}
	for _, t := range s.Tools {
		if !automatic(t.At) {
			later(t.At)
		}
	}
	for _, e := range s.Edits {
		if !automatic(e.At) {
			later(e.At)
		}
	}
	return last, !last.IsZero()
}

// Tool is one tool call. File, Command and Skill are set when the tool has
// them.
// Root is the worktree it worked in: its file's, else its working
// directory's; "" if neither is in a repository.
type Tool struct {
	At      time.Time `json:"at"`
	Name    string    `json:"name"`
	Root    string    `json:"root,omitempty"`
	File    string    `json:"file,omitempty"`
	Command string    `json:"command,omitempty"`
	// Skill is as in agent.Tool.
	Skill string `json:"skill,omitempty"`
	// Status and ExitCode are as in agent.Tool.
	Status   string `json:"status,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Subagent bool   `json:"subagent,omitempty"` // as in agent.Event
}

// Edit is one change the agent made to a file: the worktree it is in, its
// path there, and hunks in diff-style lines (see attribution.EncodeHunks).
// ViaShell marks changes a shell command made, found by snapshotting the
// worktree around it.
type Edit struct {
	At       time.Time  `json:"at"`
	Root     string     `json:"root,omitempty"`
	Path     string     `json:"path"`
	Hunks    [][]string `json:"hunks"`
	ViaShell bool       `json:"via_shell,omitempty"`
	// Left is the event's (see events.FileChange), nil if it isn't known.
	Left map[string]int `json:"left,omitempty"`
}

// Attribution is the result of matching a session's edits to commits. Key
// identifies the inputs it was computed from, so it is only recomputed when
// those change (new edits, new or rewritten commits, a new matcher).
type Attribution struct {
	Key        string    `json:"key"`
	ComputedAt time.Time `json:"computed_at"`
	Commits    []Commit  `json:"commits"`
	// Matched identifies, by repository (see repoKeyOf) and SHA, the inputs
	// each candidate commit was matched with (see matchKey), with heldMark
	// appended if it held the session's lines. Commits whose inputs haven't
	// changed are not matched again: a recompute only pays for new commits,
	// and for commits that new edits apply to. A commit git failed to read is
	// left out, so it is matched again.
	Matched map[string]map[string]string `json:"matched,omitempty"`
}

// Commit is a commit containing lines the session wrote, in the repository of
// the worktree Root (any of its worktrees, if the session edited several).
// Kept lists the
// session's added lines (numbered by lineIDs) that the commit holds exact or
// only reformatted, so a line carried by several commits — e.g. a commit and
// its rebased copy — can be counted once (see Session.Survived).
type Commit struct {
	Root    string    `json:"root,omitempty"`
	SHA     string    `json:"sha"`
	At      time.Time `json:"at"`
	Subject string    `json:"subject"`
	Pushed  bool      `json:"pushed"`
	Files   []File    `json:"files"`
	Kept    []Span    `json:"kept,omitempty"`
}

// Span is a run of numbers [Start, End].
type Span struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// File lists the attributed lines of one path in a commit: only lines that
// commit itself added, each with its best class across the session's hunks.
type File struct {
	Path  string  `json:"path"`
	Lines []Range `json:"lines"`
}

// Range is a run of committed lines [Start, End] sharing a class.
type Range struct {
	Start int               `json:"start"`
	End   int               `json:"end"`
	Class attribution.Class `json:"class"`
}

// Count returns how many attributed lines have the given class.
func (f File) Count(c attribution.Class) int {
	n := 0
	for _, r := range f.Lines {
		if r.Class == c {
			n += r.End - r.Start + 1
		}
	}
	return n
}

// Total returns how many lines are attributed.
func (f File) Total() int {
	n := 0
	for _, r := range f.Lines {
		n += r.End - r.Start + 1
	}
	return n
}

// Survived counts the session's added lines the commit holds exact or only
// reformatted.
func (c Commit) Survived() int {
	n := 0
	for _, sp := range c.Kept {
		n += sp.End - sp.Start + 1
	}
	return n
}

// Survived counts the session's added lines that some commit accepted by
// include holds exact or only reformatted. Each line counts once, however many
// commits hold it.
func (s *Session) Survived(include func(Commit) bool) int {
	seen := map[int]bool{}
	for _, c := range s.Commits() {
		if !include(c) {
			continue
		}
		for _, sp := range c.Kept {
			for id := sp.Start; id <= sp.End; id++ {
				seen[id] = true
			}
		}
	}
	return len(seen)
}

// AILines is the session's total of AILinesByRoot.
func (s *Session) AILines() int {
	n := 0
	for root := range s.AILinesByRoot {
		n += s.AILinesIn(root)
	}
	return n
}

// AILinesIn is the session's total of AILinesByRoot in one worktree.
func (s *Session) AILinesIn(root string) int {
	n := 0
	for _, c := range s.AILinesByRoot[root] {
		n += c
	}
	return n
}

// upgrade brings a session stored in format 2 or earlier up to date: it was
// started in the project's worktree, root, and its edits, commits and AI
// lines were all there, as were its tool calls without a file elsewhere.
func (s *Session) upgrade(root string) {
	if s.Format >= 3 || root == "" {
		return
	}
	s.Root = root
	for i, t := range s.Tools {
		if t.File == "" || insideDir(root, t.File) {
			s.Tools[i].Root = root
		}
	}
	for i := range s.Edits {
		if s.Edits[i].Root == "" {
			s.Edits[i].Root = root
		}
	}
	if s.Attribution != nil {
		for i := range s.Attribution.Commits {
			if s.Attribution.Commits[i].Root == "" {
				s.Attribution.Commits[i].Root = root
			}
		}
	}
	if len(s.AILinesByPath) > 0 {
		if s.AILinesByRoot == nil {
			s.AILinesByRoot = map[string]map[string]int{}
		}
		s.AILinesByRoot[root] = s.AILinesByPath
		s.AILinesByPath = nil
	}
}

// ShellEdits counts edits made by shell commands.
func (s *Session) ShellEdits() int {
	n := 0
	for _, e := range s.Edits {
		if e.ViaShell {
			n++
		}
	}
	return n
}

// Commits returns the attributed commits, oldest first (none if not yet
// attributed).
func (s *Session) Commits() []Commit {
	if s.Attribution == nil {
		return nil
	}
	return s.Attribution.Commits
}

// clockSlack tolerates second-granularity timestamps when ordering edits and
// commits made in quick succession.
const clockSlack = 2 * time.Second

// Build folds the records into fresh sessions and attributes them, newest
// first. It is the whole pipeline in memory, without a Store.
func Build(recs []events.Record, opts Options) ([]*Session, error) {
	sessions := map[string]*Session{}
	Fold(sessions, recs, opts.FallbackRoot)
	list := sortedSessions(sessions)
	UpdateUsage(list, time.Now())
	if err := Attribute(list, opts, time.Now()); err != nil {
		return nil, err
	}
	return list, nil
}

func sortedSessions(m map[string]*Session) []*Session {
	list := make([]*Session, 0, len(m))
	for _, s := range m {
		list = append(list, s)
	}
	sort.Slice(list, func(a, b int) bool { return list[a].StartedAt.After(list[b].StartedAt) })
	return list
}

// Fold merges records into sessions (keyed by id), creating sessions as
// needed. Records identical to one already seen in the same call are skipped:
// that's an event logged twice by overlapping hooks. If recs contain a
// session's LastRecord, that session's records up to and including it are
// skipped too: an earlier call folded them in. A Grok Build event that an older
// version logged as Claude Code's is skipped if this one logged it as well.
//
// An edit tool's file is placed in the worktree it is in, whichever repository
// that is; a shell command's changes, in the worktree they were snapshotted
// in (their own, else the record's, else fallbackRoot).
//
// If a record panics, its session is left as it was before the call, marked
// with FailedFold, and its id returned in failed: all of its records need
// folding again, in order. A session the call created is left with its id,
// agent and times. failed[""] stands for records without a session id.
func Fold(sessions map[string]*Session, recs []events.Record, fallbackRoot string) (failed map[string]bool) {
	return fold(sessions, recs, fallbackRoot, grokParents(sessions))
}

// grokParents finds the sessions of grok's subagents, as it did for the ones in sessions.
func grokParents(sessions map[string]*Session) *agent.GrokParents {
	parents := &agent.GrokParents{}
	for id, s := range sessions {
		if len(s.GrokEvents) > 0 {
			parents.Know(id, id)
		}
	}
	for id, s := range sessions {
		for _, subagent := range s.GrokSubagents {
			parents.Know(subagent, id)
		}
	}
	return parents
}

func fold(sessions map[string]*Session, recs []events.Record, fallbackRoot string, parents *agent.GrokParents) (failed map[string]bool) {
	failed = map[string]bool{}
	before := map[string][]byte{} // by id; nil for sessions this call creates
	seen := map[string]bool{}
	keys := make([]string, len(recs))
	marked := map[string]string{}
	for id, s := range sessions {
		if s.LastRecord != "" {
			marked[s.LastRecord] = id
		}
	}
	// By session id: the index after the first copy of its LastRecord, as a
	// refolded batch comes first in the log.
	skipUntil := map[string]int{}
	withChanges := map[string]bool{} // by the key a copy without them has
	for i, rec := range recs {
		keys[i] = recordKey(rec)
		if len(rec.Changes) > 0 {
			withChanges[recordKey(events.Record{LoggedAt: rec.LoggedAt, Event: rec.Event})] = true
		}
		if id, ok := marked[keys[i]]; ok {
			if _, found := skipUntil[id]; !found {
				skipUntil[id] = i + 1
			}
		}
	}
	loc := newLocator()
	for i, rec := range recs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					id := parents.RecordSessionID(rec.Agent, rec.Event)
					if !failed[id] {
						errlog.Panic(FailedFold, id, r, debug.Stack())
					}
					failed[id] = true
				}
			}()
			ag := agent.OfRecord(rec.Agent)
			if ag == nil {
				return // from a newer swarmia-cli
			}
			ev, ok := ag.Parse(rec.Event)
			parents.Resolve(&ev)
			if !ok || ev.SessionID == "" {
				return
			}
			if ev.Name == "UserPromptSubmit" && agent.IsSuggestionPrompt(ag.Name, ev.TranscriptPath, ev.Prompt) {
				return // raw log from an older hook
			}
			at, err := time.Parse(time.RFC3339, rec.LoggedAt)
			if err != nil {
				return
			}
			if seen[keys[i]] {
				return
			}
			seen[keys[i]] = true
			if ev.Tool.Edits && len(rec.Changes) == 0 && withChanges[keys[i]] {
				return // of an edit's copies, only the one that claimed the saved file has them
			}
			s, ok := sessions[ev.SessionID]
			if i < skipUntil[ev.SessionID] {
				return
			}
			if _, saved := before[ev.SessionID]; !saved {
				before[ev.SessionID] = nil
				if ok {
					before[ev.SessionID], _ = json.Marshal(s)
				}
			}
			if !ok {
				s = &Session{ID: ev.SessionID, Agent: ag.Name, StartedAt: at, EndedAt: at, AILinesByRoot: map[string]map[string]int{}}
				sessions[ev.SessionID] = s
			}
			if stageHook != nil {
				stageHook(FailedFold, s, false)
			}
			if s.AILinesByRoot == nil {
				s.AILinesByRoot = map[string]map[string]int{}
			}
			if ev.SubagentID != "" && !slices.Contains(s.GrokSubagents, ev.SubagentID) {
				s.GrokSubagents = append(s.GrokSubagents, ev.SubagentID)
			}
			if ag == agent.Cursor {
				if !s.addGrokEvent(rec) {
					return
				}
				if !ev.At.IsZero() && !ev.Subagent && (s.GrokStartedAt == nil || ev.At.Before(*s.GrokStartedAt)) {
					s.GrokStartedAt = &ev.At
				}
			}
			if at.Before(s.StartedAt) {
				s.StartedAt = at
			}
			if at.After(s.EndedAt) {
				s.EndedAt = at
			}
			if ev.TranscriptPath != "" {
				s.TranscriptPath = ev.TranscriptPath
			}
			if s.AgentWrapper == "" {
				s.AgentWrapper = rec.AgentWrapper
			}
			for r, file := range rec.PromptsOff {
				w := s.Worktrees[r]
				w.Prompts, w.OptOut = false, file
				s.noteWorktree(r, w)
			}
			root := fallbackRoot
			if rec.Git != nil && rec.Git.Root != "" {
				root = rec.Git.Root
			}
			if s.Root == "" {
				s.Root = root
			}
			s.countUnrecorded(ev.Tool.UseID, rec.Snapshot)
			unchanged := ev.Tool.BeforeUnknown && (rec.Snapshot == "" || rec.Snapshot == events.SnapshotUnchanged) && len(rec.Changes) == 0
			if rec.Snapshot == events.SnapshotNoOriginal {
				s.EditsUnrecorded++
			}
			if ev.Usage != nil {
				if s.Usage == nil {
					s.Usage = &usage.Tracker{}
				}
				s.Usage.Report(*ev.Usage)
			}
			// The model the session started with: the first one an event reports
			// (Claude Code's SessionStart, any of Codex's events). A resumed
			// session's SessionStart reports the model it's resumed with.
			if s.Model == "" && ev.Model != "" {
				s.Model = ev.Model
			}
			if ev.FollowUp {
				s.markFollowUp(ev.TurnID)
			}
			switch ev.Name {
			case "SessionStart":
				s.Ended = false // resumed
			case "UserPromptSubmit":
				n := len(s.Turns)
				switch {
				case !ev.Injected:
					s.Turns = append(s.Turns, Turn{At: at, Text: ev.Prompt, ID: ev.TurnID})
				case n == 0 || s.Turns[n-1].EndedAt != nil:
					// Something the agent was waiting on (a background task)
					// starts a turn of its own...
					s.Turns = append(s.Turns, Turn{At: at, Automatic: true, ID: ev.TurnID})
				}
				// ...but arriving mid-turn, it's part of that turn.
			case "Stop":
				// A stop hook can make the agent go on, and then the turn ends at
				// the next Stop instead.
				if t := s.endingTurn(ev.TurnID, at); t != nil {
					t.EndedAt = &at
					if ev.Response != "" {
						t.Response = ev.Response
					}
					t.ReplyKey = ev.ReplyKey
				}
			case "SessionEnd":
				s.Ended = true
			case "PostToolUse", "PostToolUseFailure":
				var edits []attribution.Edit
				compared := len(rec.Changes) > 0 || rec.Snapshot == events.SnapshotNoOriginal || rec.Snapshot == events.SnapshotUnchanged
				if !ev.Tool.Edits || !compared {
					edits = ag.Edits(rec.Event, loc.locateIn(s))
				}
				tool := Tool{At: at, Name: ev.Tool.Name, File: ev.Tool.File, Command: ev.Tool.Command,
					Skill: ev.Tool.Skill, Status: ev.Tool.Status, ExitCode: ev.Tool.ExitCode, Subagent: ev.Subagent}
				if unchanged && ev.Tool.Content == nil || ev.Tool.Edits && tool.Status == agent.StatusFailed && len(rec.Changes) > 0 {
					tool.Status = "" // it may have failed: the payload doesn't say in a form we know
				}
				if tool.File == "" && len(edits) > 0 { // e.g. a patch, which names its files inside
					tool.File = filepath.Join(edits[0].Root, filepath.FromSlash(edits[0].Path))
				}
				switch {
				case filepath.IsAbs(tool.File):
					tool.Root, _, _ = loc.locateIn(s)(filepath.Clean(tool.File))
				case ev.Cwd != "":
					tool.Root = loc.dirRoot(s, ev.Cwd)
				default:
					tool.Root = root
				}
				s.Tools = append(s.Tools, tool)
				for _, e := range edits {
					s.addEdit(Edit{At: at, Root: e.Root, Path: e.Path, Hunks: attribution.EncodeHunks(e.Hunks)}, e.After, e.AfterKnown)
				}
				after, afterKnown := "", ev.Tool.Content != nil
				if afterKnown {
					after = *ev.Tool.Content
				}
				for _, fc := range rec.Changes { // what a shell command authored, or an edit
					r := root
					if fc.Root != "" {
						r = fc.Root
					}
					s.addEdit(Edit{At: at, Root: r, Path: fc.Path, Hunks: fc.Hunks, ViaShell: ev.Tool.Shell, Left: fc.Left}, after, afterKnown)
				}
			}
			s.LastRecord = keys[i]
			if stageHook != nil {
				stageHook(FailedFold, s, true)
			}
		}()
	}
	for id := range before {
		if !failed[id] {
			sessions[id].setFailed(FailedFold, false)
		}
	}
	for id := range failed {
		s, ok := sessions[id]
		if !ok {
			continue
		}
		if data, saved := before[id]; saved && data == nil {
			s = &Session{ID: id, Agent: s.Agent, StartedAt: s.StartedAt, EndedAt: s.EndedAt}
		} else if saved {
			s = &Session{}
			_ = json.Unmarshal(data, s)
		}
		s.setFailed(FailedFold, true)
		sessions[id] = s
	}
	return failed
}

// endingTurn is the turn that a Stop logged at at ends: the one with its id, or the
// latest if either has none. An id that no prompt had is that of a turn the agent
// started itself without saying so (grok, when a background task ends), which is added.
func (s *Session) endingTurn(id string, at time.Time) *Turn {
	n := len(s.Turns)
	if id != "" {
		for i := n - 1; i >= 0; i-- {
			if s.Turns[i].ID == id {
				return &s.Turns[i]
			}
		}
	}
	if n == 0 {
		return nil
	}
	last := &s.Turns[n-1]
	if id == "" || last.ID == "" {
		return last
	}
	start := at // or when the agent itself first finished a tool call
	if last.EndedAt != nil {
		for _, t := range s.Tools {
			if !t.Subagent && t.At.After(*last.EndedAt) && t.At.Before(start) {
				start = t.At
			}
		}
	}
	s.Turns = append(s.Turns, Turn{At: start, Automatic: true, ID: id})
	return &s.Turns[len(s.Turns)-1]
}

// markFollowUp makes the turn with an id an automatic one: its prompt was a stop hook's.
func (s *Session) markFollowUp(id string) {
	for i := range s.Turns {
		if t := &s.Turns[i]; id != "" && t.ID == id {
			t.Automatic, t.Text = true, ""
		}
	}
}

// maxGrokEvents caps Session.GrokEvents: hooks log copies of an event within moments.
const maxGrokEvents = 64

// addGrokEvent notes that a Grok Build event is folded in. It returns false if a copy
// was already: logged by a second hook when no receipt could be written.
func (s *Session) addGrokEvent(rec events.Record) bool {
	key := grokEventKey(rec)
	if slices.Contains(s.GrokEvents, key) {
		return false
	}
	s.GrokEvents = append(s.GrokEvents, key)
	if n := len(s.GrokEvents) - maxGrokEvents; n > 0 {
		s.GrokEvents = s.GrokEvents[n:]
	}
	return true
}

// grokEventKey identifies a Grok Build event: every hook gets the same payload.
func grokEventKey(rec events.Record) string {
	sum := sha256.Sum256(rec.Event)
	return hex.EncodeToString(sum[:8])
}

// maxShellUnrecordedRecent caps Session.ShellUnrecordedRecent: commands
// counted longer ago are taken to have ended.
const maxShellUnrecordedRecent = 32

// countUnrecorded counts a shell command (by its tool use id) in
// ShellUnrecorded, and in ShellSkipped, if one of its records says its changes
// went unrecorded (marker), once: both its start and its end can say so, about
// different worktrees (see snapshot.Scope), and with the hooks installed
// twice, each copy logs its own start. A command counted as skipped leaves
// ShellSkipped when another record says it went unrecorded elsewhere too.
func (s *Session) countUnrecorded(id, marker string) {
	skipped := false
	switch marker {
	case events.SnapshotSkipped:
		skipped = true
	case events.SnapshotOverBudget, events.SnapshotFailed, events.SnapshotGitOperation, events.SnapshotBackground:
	default:
		return
	}
	if id != "" {
		if i := slices.IndexFunc(s.ShellUnrecordedRecent, func(c UnrecordedCommand) bool { return c.ID == id }); i >= 0 {
			if c := &s.ShellUnrecordedRecent[i]; c.Skipped && !skipped {
				c.Skipped = false
				s.ShellSkipped--
			}
			return
		}
	}
	s.ShellUnrecorded++
	if skipped {
		s.ShellSkipped++
	}
	if id != "" {
		s.ShellUnrecordedRecent = append(s.ShellUnrecordedRecent, UnrecordedCommand{ID: id, Skipped: skipped})
		if len(s.ShellUnrecordedRecent) > maxShellUnrecordedRecent {
			s.ShellUnrecordedRecent = s.ShellUnrecordedRecent[1:]
		}
	}
}

func recordKey(rec events.Record) string {
	h := sha256.New()
	h.Write([]byte(rec.LoggedAt))
	h.Write(rec.Event)
	if len(rec.Changes) > 0 {
		b, _ := json.Marshal(rec.Changes)
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// locator places files and directories in the worktree of the repository
// they are in, so edits and tool calls count in any repository, not only the
// project's. Paths are made canonical first, as worktree roots are (symlinks
// resolved, spelled as the filesystem has them); the part of a path that no
// longer exists (a file or directory deleted since) is kept as it is. A removed
// worktree that the session has noted still counts, also inside another one.
type locator struct {
	roots   map[string]string // resolved directory -> its worktree root, "" for none
	removed map[string]bool   // by worktree root
}

func newLocator() *locator {
	return &locator{roots: map[string]string{}, removed: map[string]bool{}}
}

// locateIn is an attribution.Locator for the files of s.
func (l *locator) locateIn(s *Session) attribution.Locator {
	return func(path string) (string, string, bool) {
		path = gitrepo.ResolveExisting(path)
		return attribution.Within(l.rootIn(s, filepath.Dir(path)))(path)
	}
}

// dirRoot is the worktree a directory s worked in is in, "" if none.
func (l *locator) dirRoot(s *Session, dir string) string {
	return l.rootIn(s, gitrepo.ResolveExisting(filepath.Clean(dir)))
}

func (l *locator) rootIn(s *Session, dir string) string {
	root := l.rootOf(dir)
	for r, w := range s.Worktrees {
		if w.Seen() && len(r) > len(root) && insideDir(r, dir) && l.wasRemoved(r) {
			root = r // the innermost
		}
	}
	return root
}

func (l *locator) wasRemoved(root string) bool {
	removed, ok := l.removed[root]
	if !ok {
		_, err := os.Lstat(filepath.Join(root, ".git"))
		removed = errors.Is(err, os.ErrNotExist)
		l.removed[root] = removed
	}
	return removed
}

func (l *locator) rootOf(dir string) string {
	root, ok := l.roots[dir]
	if !ok {
		if repo, err := gitrepo.Find(dir); err == nil {
			root = repo.Root
		}
		l.roots[dir] = root
	}
	return root
}

// insideDir reports whether path is dir or below it.
func insideDir(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// addEdit records an edit and updates the file's AI line count. With the
// file's content after the edit, the count is recomputed: the agent's added
// lines (across all its edits to the file) still present, each occurrence
// used once. Without it, the edit's added lines are added on, and those it
// replaced that the agent had added are taken off. Not for a shell change: its
// replaced lines include those the command only reformatted.
func (s *Session) addEdit(e Edit, after string, afterKnown bool) {
	replaced := s.applyOwn(e, !afterKnown)
	s.Edits = append(s.Edits, e)
	byPath := s.AILinesByRoot[e.Root]
	if byPath == nil {
		byPath = map[string]int{}
		s.AILinesByRoot[e.Root] = byPath
	}
	if !afterKnown {
		byPath[e.Path] = max(byPath[e.Path]+len(addedLines(e))-replaced, 0)
		return
	}
	present := map[string]int{}
	for _, l := range strings.Split(after, "\n") {
		present[strings.TrimSuffix(l, "\r")]++
	}
	n := 0
	for _, prev := range s.Edits {
		if prev.Root != e.Root || prev.Path != e.Path {
			continue
		}
		for _, l := range addedLines(prev) {
			if l = strings.TrimSuffix(l, "\r"); present[l] > 0 {
				present[l]--
				n++
			}
		}
	}
	byPath[e.Path] = n
}

// fileKey identifies a file by its worktree and its path there.
type fileKey struct{ root, path string }

// applyOwn applies an edit about to be added to the counts in s.own, and returns how
// many of the agent's own lines it replaced. Without needed, it only updates counts
// that exist, and otherwise leaves them to be made from s.Edits.
func (s *Session) applyOwn(e Edit, needed bool) (replaced int) {
	key := fileKey{e.Root, e.Path}
	own := s.own[key]
	if own == nil {
		if !needed {
			return 0
		}
		own = map[string]int{}
		for _, prev := range s.Edits {
			if prev.Root == e.Root && prev.Path == e.Path {
				applyEdit(own, prev)
			}
		}
		if s.own == nil {
			s.own = map[fileKey]map[string]int{}
		}
		s.own[key] = own
	}
	return applyEdit(own, e)
}

// applyEdit takes a replaced line for the agent's own only if the file has too few copies
// left for all of the agent's. If e.Left isn't known, it assumes there are none.
func applyEdit(own map[string]int, e Edit) (replaced int) {
	added := map[string]int{}
	for _, l := range addedLines(e) {
		added[attribution.Normalize(l)]++
	}
	if !e.ViaShell {
		for _, l := range replacedLines(e) {
			if l = attribution.Normalize(l); own[l] > 0 && own[l]+added[l] > e.Left[l] {
				own[l]--
				replaced++
			}
		}
	}
	for l, n := range added {
		own[l] += n
	}
	return replaced
}

// replacedLines are the lines an edit removed. Every hunk of one diff lists them all.
func replacedLines(e Edit) []string {
	var out, last []string
	for _, h := range e.Hunks {
		i := slices.IndexFunc(h, func(l string) bool { return strings.HasPrefix(l, "-") })
		if i < 0 {
			continue
		}
		if !slices.Equal(h[i:], last) {
			for _, l := range h[i:] {
				out = append(out, l[1:])
			}
		}
		last = h[i:]
	}
	return out
}

func addedLines(e Edit) []string {
	var out []string
	for _, h := range e.Hunks {
		for _, l := range h {
			if strings.HasPrefix(l, "+") && strings.TrimSpace(l[1:]) != "" {
				out = append(out, l[1:])
			}
		}
	}
	return out
}

// Attribute (re)computes the attribution of each session that has edits, in
// every repository it edited. For each repository it lists candidate commits
// once — non-merge commits on any ref since the earliest edit there, the
// user's own if opts.AuthorEmail is set — and recomputes a session only when
// the commits touching its files, its edits, or the matcher changed. Commits
// rebased or amended away are no longer reachable, so they drop out and their
// replacements are matched. Pushed status is refreshed every time.
//
// A repository that can't be read (its worktrees were removed) keeps the
// commits it had, except that they can still become pushed (see updatePushed).
func Attribute(sessions []*Session, opts Options, now time.Time) error {
	repos := map[string]*repoCommits{} // by repository (see repoKeyOf)
	known := map[string]string{}       // worktree root -> repository
	keysOf := map[*Session]map[string]string{}
	for _, s := range sessions {
		keyOf := s.repoKeys(known)
		keysOf[s] = keyOf
		for _, e := range s.Edits {
			if e.Root == "" {
				continue // from a session stored outside any repository
			}
			key := keyOf[e.Root]
			rc := repos[key]
			if rc == nil {
				rc = &repoCommits{root: e.Root}
				repos[key] = rc
			} else if known[rc.root] != key {
				rc.root = e.Root // that one was removed
			}
			if rc.earliest.IsZero() || e.At.Before(rc.earliest) {
				rc.earliest = e.At
			}
		}
	}
	for _, rc := range repos {
		rc.load(opts)
	}
	clones := map[string]*repo{} // of removed worktrees, by git common dir
	for _, s := range sessions {
		if len(s.Edits) > 0 {
			s.Try(FailedAttribution, func() {
				attributeSession(s, repos, keysOf[s], now)
				s.updatePushed(repos, keysOf[s], clones)
			})
		}
	}
	return nil
}

// attributeSession matches one session's edits to the candidate commits of the
// repositories it edited in, reusing what is unchanged since the last run.
func attributeSession(s *Session, repos map[string]*repoCommits, keyOf map[string]string, now time.Time) {
	edited := map[string]bool{}
	worktree := map[string]string{} // repository -> the first worktree of it this session edited in
	for _, e := range s.Edits {
		if e.Root != "" {
			edited[keyOf[e.Root]] = true
			if _, ok := worktree[keyOf[e.Root]]; !ok {
				worktree[keyOf[e.Root]] = e.Root
			}
		}
	}
	for k := range edited {
		if repos[k].panicked {
			panic(errCommitsPanicked) // for Try to record, keeping the last attribution
		}
	}
	candidates := map[string][]commit{}
	for k := range edited {
		if repos[k].ok {
			candidates[k] = candidatesFor(s.Edits, repos[k].commits, func(e Edit) bool { return keyOf[e.Root] == k })
		}
	}
	key := attributionKey(s, edited, repos, candidates)
	if s.Attribution == nil || s.Attribution.Key != key {
		var commits []Commit
		for _, c := range s.Commits() { // what repositories that can't be read had
			if rc := repos[keyOf[c.Root]]; rc == nil || !rc.ok {
				commits = append(commits, c)
			}
		}
		prev := map[string]Commit{} // by repository and SHA
		for _, c := range s.Commits() {
			prev[keyOf[c.Root]+" "+c.SHA] = c
		}
		var before map[string]map[string]string
		if s.Attribution != nil {
			before = s.Attribution.Matched
		}
		matched := map[string]map[string]string{}
		for k, cs := range candidates {
			r, include := repos[k].r, func(e Edit) bool { return keyOf[e.Root] == k }
			paths := editedPaths(s.Edits, include)
			matched[k] = map[string]string{}
			reused := map[string]Commit{}
			var todo []commit
			keys := map[string]string{} // SHA -> matchKey, for todo
			for _, c := range cs {
				mk := matchKey(s.Edits, c, include)
				old, ok := prev[k+" "+c.SHA]
				switch before[k][c.SHA] {
				case mk: // held none of the lines
					matched[k][c.SHA] = mk
					continue
				case mk + heldMark:
					if ok {
						matched[k][c.SHA] = mk + heldMark
						reused[c.SHA] = old
						continue
					}
				}
				todo = append(todo, c) // new, changed, or its result went missing
				keys[c.SHA] = mk
			}
			for _, c := range attribute(r, s.Edits, todo, include) {
				reused[c.SHA] = c
			}
			for _, c := range todo {
				switch _, held := reused[c.SHA]; {
				case r.readFailed(c.SHA, paths):
					key = "" // incomplete: matched again next run
				case held:
					matched[k][c.SHA] = keys[c.SHA] + heldMark
				default:
					matched[k][c.SHA] = keys[c.SHA]
				}
			}
			for _, c := range cs { // in candidate order, as if all were matched now
				if res, ok := reused[c.SHA]; ok {
					res.Root = worktree[k] // not repos[k].root, which may be another session's
					commits = append(commits, res)
				}
			}
		}
		sort.SliceStable(commits, func(a, b int) bool {
			if !commits[a].At.Equal(commits[b].At) {
				return commits[a].At.Before(commits[b].At)
			}
			return commits[a].Root < commits[b].Root
		})
		s.Attribution = &Attribution{Key: key, ComputedAt: now, Commits: commits, Matched: matched}
	}
}

// updatePushed refreshes which of the session's commits are pushed. In a removed worktree,
// one can only become pushed: the commits that replaced it are no longer matched there.
func (s *Session) updatePushed(repos map[string]*repoCommits, keyOf map[string]string, clones map[string]*repo) {
	for i, c := range s.Attribution.Commits {
		dir := s.Worktrees[c.Root].CommonDir
		if rc := repos[keyOf[c.Root]]; rc != nil && rc.ok {
			s.Attribution.Commits[i].Pushed = rc.r.isPushed(c.SHA)
		} else if !c.Pushed && dir != "" {
			if clones[dir] == nil {
				clones[dir] = newRepo(dir)
			}
			s.Attribution.Commits[i].Pushed = clones[dir].isPushed(c.SHA)
		}
	}
}

// errCommitsPanicked fails the sessions that edited in a repository whose
// commits couldn't be listed. load logs the panic itself, so Try doesn't.
var errCommitsPanicked = errors.New("listing commits panicked")

// repoCommits is one repository's candidate commits for Attribute.
type repoCommits struct {
	root     string    // a worktree of it, where git runs
	earliest time.Time // the earliest edit in it, across sessions
	r        *repo
	commits  []commit
	ok       bool // false if its commits couldn't be listed
	panicked bool // listing them panicked
}

func (rc *repoCommits) load(opts Options) {
	defer func() {
		if r := recover(); r != nil {
			rc.commits, rc.ok, rc.panicked = nil, false, true
			errlog.Panic(FailedAttribution, "", r, debug.Stack())
		}
	}()
	rc.r = newRepo(rc.root)
	since := rc.earliest.Add(-clockSlack)
	commits, err := rc.r.commitsSince(since)
	if err != nil {
		return
	}
	if opts.AuthorEmail != nil {
		if email := opts.AuthorEmail(rc.root); email != "" {
			commits = ownCommits(commits, rc.root, email, since)
		}
	}
	rc.commits, rc.ok = commits, true
}

// repoKeys is repoKeyOf (cached in known) for each worktree the session edited in. A removed
// one's is its clone if the session also edited in a worktree of it that still exists.
func (s *Session) repoKeys(known map[string]string) map[string]string {
	keyOf := map[string]string{}
	readable := map[string]bool{}
	for _, e := range s.Edits {
		if _, ok := keyOf[e.Root]; ok || e.Root == "" {
			continue
		}
		key, ok := known[e.Root]
		if !ok {
			key = repoKeyOf(e.Root)
			known[e.Root] = key
		}
		keyOf[e.Root] = key
		readable[key] = key != e.Root
	}
	for root, key := range keyOf {
		if dir := s.Worktrees[root].CommonDir; key == root && readable[dir] {
			keyOf[root] = dir
		}
	}
	return keyOf
}

// repoKeyOf identifies the repository of a worktree, so the worktrees of one
// clone share their commits: its git common dir, or the root itself if it
// isn't a repository (any longer).
func repoKeyOf(root string) string {
	if repo, err := gitrepo.Find(root); err == nil && repo.Root == root {
		return repo.CommonDir
	}
	return root
}

// UpdateUsage reads new token usage from each session's transcript, and the
// replies of turns whose Stop didn't carry them (Copilot's). It is cheap for
// transcripts that haven't grown (a stat per file). Errors only mean the
// counts lag; they are retried on the next run.
func UpdateUsage(sessions []*Session, now time.Time) {
	for _, s := range sessions {
		if s.TranscriptPath == "" {
			continue
		}
		if s.Usage == nil {
			s.Usage = &usage.Tracker{}
		}
		ag := agent.Lookup(s.Agent)
		if ag == nil {
			continue
		}
		since := s.StartedAt
		// A fork's usage has its parent's last turn, which may have ended in the same second.
		if at := s.GrokStartedAt; at != nil && at.Before(since.Add(time.Second)) {
			since = *at
		}
		before, _ := json.Marshal(s.Usage)
		var err error
		if !s.Try(FailedUsage, func() { err = s.Usage.Update(ag.Transcript, s.TranscriptPath, since) }) {
			// A half-done update could count some lines twice once retried.
			s.Usage = &usage.Tracker{}
			_ = json.Unmarshal(before, s.Usage)
		}
		if err != nil && ag == agent.Cursor {
			errlog.Error("usage_unreadable", s.ID, err)
		}
		for i := range s.Turns {
			t := &s.Turns[i]
			if t.ReplyKey == "" {
				continue
			}
			if reply, ok := s.Usage.TakeReply(t.ReplyKey); ok {
				if reply != "" {
					t.Response = reply
				}
				t.ReplyKey = ""
			}
		}
		// A reply read before its Stop was folded is taken by the next run.
		s.Usage.DropReplies(now.Add(-replyRetention))
	}
}

// replyRetention is how long a reply no turn has taken is kept.
const replyRetention = time.Hour

// Copilot writes a turn's end to its events a few hundred milliseconds after
// its Stop hook runs, and a headless session only when it shuts down, after
// its SessionEnd hook: the run that hook starts can read the events first. So
// a run waits up to replyWait, reading again every replyPoll, for the replies
// of turns that ended within replyRecent.
var (
	replyWait   = 3 * time.Second
	replyPoll   = 250 * time.Millisecond
	replyRecent = 10 * time.Second
)

// awaitReplies reads usage again until no turn that ended lately waits for its
// reply, or replyWait runs out.
func awaitReplies(sessions []*Session, now time.Time) {
	deadline := time.Now().Add(replyWait)
	for {
		var waiting []*Session
		for _, s := range sessions {
			if s.awaitsReply(now) {
				waiting = append(waiting, s)
			}
		}
		if len(waiting) == 0 || !time.Now().Before(deadline) {
			return
		}
		time.Sleep(replyPoll)
		UpdateUsage(waiting, now)
	}
}

// awaitsReply reports whether one of the session's turns ended lately and
// its reply isn't in the transcript yet.
func (s *Session) awaitsReply(now time.Time) bool {
	for _, t := range s.Turns {
		if t.ReplyKey != "" && now.Sub(usage.ReplyKeyTime(t.ReplyKey)) < replyRecent {
			return true
		}
	}
	return false
}

// ownCommits keeps the commits that are the user's: authored with their
// email, or created on this machine according to the reflog — which also
// covers commits made under another email, rebased picks and cherry-picks.
// Reachability (commitsSince lists only commits reachable from refs) already
// drops commits that were amended or rebased away.
func ownCommits(commits []commit, root, email string, since time.Time) []commit {
	created := map[string]bool{}
	if repo, err := gitrepo.Find(root); err == nil {
		created, _ = repo.LocallyCreatedCommits(since)
	}
	var out []commit
	for _, c := range commits {
		if strings.EqualFold(c.AuthorEmail, email) || created[c.SHA] {
			out = append(out, c)
		}
	}
	return out
}

// candidatesFor narrows commits to those that touch the file of an edit in
// the repository (those include accepts) at or after its first edit there.
func candidatesFor(edits []Edit, commits []commit, include func(Edit) bool) []commit {
	firstEdit := map[string]time.Time{}
	for _, e := range edits {
		if !include(e) {
			continue
		}
		if t, ok := firstEdit[e.Path]; !ok || e.At.Before(t) {
			firstEdit[e.Path] = e.At
		}
	}
	var out []commit
	for _, c := range commits {
		for path, t := range firstEdit {
			if c.Paths[path] && !c.At.Before(t.Add(-clockSlack)) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// attributionKey identifies a session's attribution inputs: the matcher, its
// edits, and each repository's candidate commits (or that it couldn't be
// read).
func attributionKey(s *Session, edited map[string]bool, repos map[string]*repoCommits, candidates map[string][]commit) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%d\n", attribution.Version, len(s.Edits))
	keys := make([]string, 0, len(edited))
	for k := range edited {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "repo %s %t\n", k, repos[k].ok)
		for _, c := range candidates[k] {
			fmt.Fprintln(h, c.SHA)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// heldMark marks a commit in Attribution.Matched that held the session's
// lines, so its result must be found among the stored commits to be reused.
const heldMark = "+"

// matchKey identifies what matching commit c involves (see attribute): the
// matcher and the session's edits it is matched with — those in its
// repository, to a path it touched, made before it. Edits are only ever
// appended to a session and never change, so their indices identify them, and
// with them the line ids they are credited by. The commit's content is
// identified by its SHA.
func matchKey(edits []Edit, c commit, include func(Edit) bool) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n", attribution.Version)
	for i, e := range edits {
		if include(e) && c.Paths[e.Path] && !e.At.After(c.At.Add(clockSlack)) {
			fmt.Fprintf(h, "%d\n", i)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// rank orders classes from strongest to weakest evidence of the agent's work.
var rank = map[attribution.Class]int{attribution.Exact: 3, attribution.Normalized: 2, attribution.Modified: 1}

// attribute matches the hunks of the edits in r (those include accepts)
// against each candidate commit that touched the edited file after the edit,
// keeping only lines the commit itself added. A line claimed by several hunks
// gets the strongest class, and is credited to that hunk's added lines alone.
// Line ids number the lines of all the session's edits (see lineIDs), so they
// are unique across repositories.
func attribute(r *repo, edits []Edit, commits []commit, include func(Edit) bool) []Commit {
	var out []Commit
	paths := editedPaths(edits, include)
	ids := lineIDs(edits)
	for _, c := range commits {
		var files []File
		var kept []int
		for _, path := range paths {
			if !c.Paths[path] {
				continue
			}
			content, ok := r.content(c.SHA, path)
			if !ok {
				continue // deleted in this commit
			}
			introduced := r.addedLines(c.SHA, path)
			var parsed *attribution.File // parsed once, for all the hunks matched against it
			best := map[int]attribution.Class{}
			from := map[int][]int{} // committed line -> ids of the added lines it came from
			for ei, e := range edits {
				if !include(e) || e.Path != path || e.At.After(c.At.Add(clockSlack)) {
					continue // a different file, or edited after this commit
				}
				if parsed == nil {
					parsed = attribution.ParseFile(content)
				}
				for hi, h := range attribution.DecodeHunks(e.Hunks) {
					for _, l := range parsed.Match(h).Lines {
						if introduced[l.Line] && rank[l.Class] > rank[best[l.Line]] {
							best[l.Line] = l.Class
							from[l.Line] = nil
							for _, i := range l.From {
								from[l.Line] = append(from[l.Line], ids[ei][hi]+i)
							}
						}
					}
				}
			}
			if len(best) == 0 {
				continue
			}
			var lines []attribution.LineMatch
			for line, class := range best {
				lines = append(lines, attribution.LineMatch{Line: line, Class: class})
				if class != attribution.Modified {
					kept = append(kept, from[line]...)
				}
			}
			sort.Slice(lines, func(a, b int) bool { return lines[a].Line < lines[b].Line })
			files = append(files, File{Path: path, Lines: Ranges(lines)})
		}
		if len(files) > 0 {
			out = append(out, Commit{SHA: c.SHA, At: c.At, Subject: c.Subject, Files: files, Kept: spans(kept)})
		}
	}
	return out
}

// lineIDs numbers the lines of the edits' hunks across the session:
// ids[e][h] + i is line i of hunk h of edit e. Numbering by encoded lines
// (which DecodeHunk only ever drops) keeps the ids unique.
func lineIDs(edits []Edit) [][]int {
	ids := make([][]int, len(edits))
	next := 0
	for ei, e := range edits {
		ids[ei] = make([]int, len(e.Hunks))
		for hi, enc := range e.Hunks {
			ids[ei][hi] = next
			next += len(enc)
		}
	}
	return ids
}

// spans sorts and deduplicates ids into runs.
func spans(ids []int) []Span {
	sort.Ints(ids)
	var out []Span
	for _, id := range ids {
		if n := len(out); n > 0 && id <= out[n-1].End+1 {
			out[n-1].End = max(out[n-1].End, id)
			continue
		}
		out = append(out, Span{Start: id, End: id})
	}
	return out
}

func editedPaths(edits []Edit, include func(Edit) bool) []string {
	seen := map[string]bool{}
	var paths []string
	for _, e := range edits {
		if include(e) && !seen[e.Path] {
			seen[e.Path] = true
			paths = append(paths, e.Path)
		}
	}
	sort.Strings(paths)
	return paths
}

// Ranges compresses attributed lines into runs of consecutive lines with the
// same class.
func Ranges(lines []attribution.LineMatch) []Range {
	var out []Range
	for _, l := range lines {
		if n := len(out); n > 0 && out[n-1].Class == l.Class && out[n-1].End == l.Line-1 {
			out[n-1].End = l.Line
			continue
		}
		out = append(out, Range{Start: l.Line, End: l.Line, Class: l.Class})
	}
	return out
}
