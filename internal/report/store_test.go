package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/fslock"
)

// writeLog writes records as a raw event log, the way log-hook does.
func writeLog(t *testing.T, path string, recs []events.Record) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, r := range recs {
		line, _ := json.Marshal(r)
		f.Write(append(line, '\n'))
	}
}

func (f *fixture) process(t *testing.T, stateDir string, now time.Time) ProcessResult {
	t.Helper()
	res, err := Process(ProcessOptions{
		Options:  Options{FallbackRoot: f.root, AuthorEmail: emailIs("me@example.com")},
		LogPath:  filepath.Join(stateDir, "events.jsonl"),
		StateDir: stateDir,
		Wait:     true,
		Now:      now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestProcessFoldsLogAndCachesAttribution(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})

	code := lines(4, "func generated%d() string { return \"value from the agent\" }")
	f.agentWrite(t0, "gen.go", code, nil)
	// The same event logged twice (overlapping hooks) folds once.
	writeLog(t, logPath, append(f.recs, f.recs...))

	res := f.process(t, state, t0.Add(time.Hour))
	if res.Folded != 2 || len(res.Sessions) != 1 {
		t.Fatalf("folded %d records into %d sessions, want 2 into 1", res.Folded, len(res.Sessions))
	}
	if s := res.Sessions[0]; len(s.Edits) != 1 || s.AILines() != 4 || len(s.Commits()) != 0 {
		t.Errorf("edits=%d ailines=%d commits=%d, want 1, 4, 0", len(s.Edits), s.AILines(), len(s.Commits()))
	}
	if fi, err := os.Stat(logPath); err != nil || fi.Size() != 0 {
		t.Errorf("log not emptied after folding: %v, %v", fi, err)
	}

	// Nothing new: the stored attribution is reused as is.
	computed := res.Sessions[0].Attribution.ComputedAt
	res = f.process(t, state, t0.Add(2*time.Hour))
	if got := res.Sessions[0].Attribution.ComputedAt; !got.Equal(computed) {
		t.Errorf("attribution recomputed without new inputs (%v → %v)", computed, got)
	}

	// A new commit with the agent's code: recomputed, and attributed.
	sha := f.commit(t0.Add(3*time.Hour), "me@example.com", "add gen", map[string]string{"gen.go": code})
	res = f.process(t, state, t0.Add(3*time.Hour))
	if c := res.Sessions[0].Commits(); len(c) != 1 || c[0].SHA != sha || c[0].Survived() != 4 || c[0].Pushed {
		t.Errorf("commits = %+v, want %s with 4 lines, local", c, sha[:7])
	}

	// Pushing refreshes the flag without needing new inputs.
	remote := filepath.Join(t.TempDir(), "remote.git")
	f.git(t0, "me@example.com", "init", "-q", "--bare", remote)
	f.git(t0, "me@example.com", "remote", "add", "origin", remote)
	f.git(t0, "me@example.com", "push", "-q", "origin", "main")
	res = f.process(t, state, t0.Add(4*time.Hour))
	if c := res.Sessions[0].Commits(); len(c) != 1 || !c[0].Pushed {
		t.Errorf("after push: %+v, want pushed", c)
	}
}

func TestProcessWritesOnlyChangedSessions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix file permissions")
	}
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	sessionPath := filepath.Join(state, "sessions", "sess-1.json")
	writeLog(t, logPath, []events.Record{{
		Agent:    "claude-code",
		LoggedAt: t0.Format(time.RFC3339),
		Event:    json.RawMessage(`{"hook_event_name":"SessionStart","session_id":"sess-1"}`),
	}})
	opts := ProcessOptions{StateDir: state, LogPath: logPath, Now: t0}
	process := func() {
		t.Helper()
		if _, err := Process(opts); err != nil {
			t.Fatal(err)
		}
	}
	checkUnchanged := func() {
		t.Helper()
		info, err := os.Stat(sessionPath)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(t0) {
			t.Errorf("unchanged session was rewritten: mtime = %v, want %v", info.ModTime(), t0)
		}
	}
	opts.AfterAttribute = func(_ []*Session) error {
		// The fold has saved the session. Check that the final save skips it.
		return os.Chtimes(sessionPath, t0, t0)
	}
	process()
	checkUnchanged()

	opts.AfterAttribute = nil
	process()
	checkUnchanged()

	opts.AfterAttribute = func(sessions []*Session) error {
		sessions[0].Delivery = &Delivery{Hash: "rejected", SentAt: t0, Rejected: "no", CLIVersions: []string{"1.0.0", "1.1.0"}}
		return nil
	}
	process()
	st := Store{Dir: filepath.Dir(sessionPath)}
	sessions, _, err := st.List()
	if err != nil || len(sessions) != 1 {
		t.Fatalf("stored sessions: %v, %v", sessions, err)
	}
	if got := sessions[0].Delivery; got == nil || got.Hash != "rejected" || got.Rejected != "no" ||
		!slices.Equal(got.CLIVersions, []string{"1.0.0", "1.1.0"}) {
		t.Errorf("stored delivery = %+v, want it as saved", got)
	}
}

func TestProcessRestoresSessionPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix file permissions")
	}
	state := t.TempDir()
	st := Store{Dir: filepath.Join(state, "sessions")}
	s := &Session{ID: "sess-1", StartedAt: t0, EndedAt: t0}
	if err := st.Save(s); err != nil {
		t.Fatal(err)
	}
	path := st.path(s.ID)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	opts := ProcessOptions{StateDir: state, LogPath: filepath.Join(state, "events.jsonl"), Now: t0}
	if _, err := Process(opts); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("session file permissions = %04o, want 0600", got)
	}
}

// Amending a local commit replaces it: the old sha is unreachable, so the
// attribution moves to the new one.
func TestProcessFollowsRewrittenCommits(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	code := lines(3, "func rewritten%d() error { return errors.New(\"agent wrote this\") }")
	f.agentWrite(t0, "x.go", code, nil)
	writeLog(t, filepath.Join(state, "events.jsonl"), f.recs)

	before := f.commit(t0.Add(time.Minute), "me@example.com", "wip", map[string]string{"x.go": code})
	if c := f.process(t, state, t0.Add(time.Hour)).Sessions[0].Commits(); len(c) != 1 || c[0].SHA != before {
		t.Fatalf("before amend: %+v", c)
	}
	f.git(t0.Add(2*time.Minute), "me@example.com", "commit", "-q", "--amend", "-m", "better message")
	after := f.git(t0, "me@example.com", "rev-parse", "HEAD")
	c := f.process(t, state, t0.Add(time.Hour)).Sessions[0].Commits()
	if len(c) != 1 || c[0].SHA != after || c[0].Subject != "better message" {
		t.Errorf("after amend: %+v, want only %s", c, after[:7])
	}
}

// Edits folded in separate runs still count AI lines across the whole session.
func TestProcessFoldsIncrementally(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	f.agentWrite(t0, "x.go", "func a() { return firstVersion() }\nfunc b() { return keep() }\n", nil)
	writeLog(t, logPath, f.recs)
	f.process(t, state, t0)

	f.recs = nil
	f.agentWrite(t0.Add(time.Second), "x.go", "func a() { return secondVersion() }\nfunc b() { return keep() }\n",
		"func a() { return firstVersion() }\nfunc b() { return keep() }\n")
	writeLog(t, logPath, f.recs)
	res := f.process(t, state, t0)
	if s := res.Sessions[0]; len(s.Edits) != 2 || s.AILines() != 2 {
		t.Errorf("edits=%d ailines=%d, want 2 and 2 (secondVersion + keep)", len(s.Edits), s.AILines())
	}
}

// retitle changes a stored commit's subject, so a test can tell a result
// reused from the store (still retitled) from one matched again.
func retitle(t *testing.T, stateDir, sha, subject string) {
	t.Helper()
	st := Store{Dir: filepath.Join(stateDir, "sessions")}
	sessions, _, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		for i, c := range s.Commits() {
			if c.SHA == sha {
				s.Attribution.Commits[i].Subject = subject
				if err := st.Save(s); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
	}
	t.Fatalf("no stored commit %s", sha[:7])
}

// A new commit recomputes the session's attribution, but commits matched
// before with the same edits aren't matched again.
func TestProcessMatchesOnlyNewCommits(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	code := lines(4, "func generated%d() string { return \"value from the agent\" }")
	f.agentWrite(t0, "gen.go", code, nil)
	writeLog(t, filepath.Join(state, "events.jsonl"), f.recs)
	first := f.commit(t0.Add(time.Minute), "me@example.com", "add gen", map[string]string{"gen.go": code})
	res := f.process(t, state, t0.Add(time.Hour))
	computed := res.Sessions[0].Attribution.ComputedAt
	retitle(t, state, first, "from the store")

	second := f.commit(t0.Add(2*time.Minute), "me@example.com", "more", map[string]string{"gen.go": code + "func human() {}\n"})
	res = f.process(t, state, t0.Add(2*time.Hour))
	s := res.Sessions[0]
	if s.Attribution.ComputedAt.Equal(computed) {
		t.Fatal("attribution not recomputed after a new commit")
	}
	if c := s.Commits(); len(c) != 1 || c[0].SHA != first || c[0].Subject != "from the store" {
		t.Errorf("commits = %+v, want only %s, reused from the store", c, first[:7])
	}
	n := 0
	for _, shas := range s.Attribution.Matched {
		n += len(shas)
	}
	if n != 2 {
		t.Errorf("matched = %v, want both %s and %s", s.Attribution.Matched, first[:7], second[:7])
	}
}

// An edit folded after a commit was matched, but made before it (within the
// clock slack), changes what the commit is matched with: it is matched again.
func TestProcessRematchesCommitsNewEditsApplyTo(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	one := lines(4, "func first%d() string { return \"written by the agent\" }")
	two := lines(4, "func second%d() string { return \"also by the agent\" }")
	f.agentWrite(t0, "x.go", one, nil)
	writeLog(t, logPath, f.recs)
	at := t0.Add(time.Minute)
	sha := f.commit(at, "me@example.com", "both", map[string]string{"x.go": one + two})
	if c := f.process(t, state, t0.Add(time.Hour)).Sessions[0].Commits(); len(c) != 1 || c[0].Survived() != 4 {
		t.Fatalf("before the late edit: %+v, want %s with 4 lines", c, sha[:7])
	}
	retitle(t, state, sha, "from the store")

	f.recs = nil
	f.agentWrite(at.Add(time.Second), "x.go", one+two, one)
	writeLog(t, logPath, f.recs)
	c := f.process(t, state, t0.Add(2*time.Hour)).Sessions[0].Commits()
	if len(c) != 1 || c[0].Survived() != 8 || c[0].Subject != "both" {
		t.Errorf("after the late edit: %+v, want %s with 8 lines, matched again", c, sha[:7])
	}
}

// A commit git failed to read isn't taken to hold none of the lines: it is
// matched again on the next run, once it can be read.
func TestProcessRematchesCommitsGitFailedToRead(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	f.git(t0, "me@example.com", "config", "gc.auto", "0") // keep objects loose, to hide one below
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	code := lines(4, "func generated%d() string { return \"value from the agent\" }")
	f.agentWrite(t0, "gen.go", code, nil)
	writeLog(t, filepath.Join(state, "events.jsonl"), f.recs)
	sha := f.commit(t0.Add(time.Minute), "me@example.com", "add gen", map[string]string{"gen.go": code})

	// Hide the file's blob: git can't show it, though the commit still lists it.
	blob := f.git(t0, "me@example.com", "rev-parse", sha+":gen.go")
	object := filepath.Join(f.root, ".git", "objects", blob[:2], blob[2:])
	if _, err := os.Stat(object); err != nil {
		t.Skipf("blob %s isn't a loose object (packed by git config?): %v", blob[:7], err)
	}
	if err := os.Rename(object, object+".hidden"); err != nil {
		t.Fatal(err)
	}
	if c := f.process(t, state, t0.Add(time.Hour)).Sessions[0].Commits(); len(c) != 0 {
		t.Fatalf("with the blob hidden: %+v, want none", c)
	}
	if err := os.Rename(object+".hidden", object); err != nil {
		t.Fatal(err)
	}
	if c := f.process(t, state, t0.Add(2*time.Hour)).Sessions[0].Commits(); len(c) != 1 || c[0].SHA != sha || c[0].Survived() != 4 {
		t.Errorf("once readable: %+v, want %s with 4 lines", c, sha[:7])
	}
}

// A failed read only makes the sessions that read it retry: another session
// reading another file of the same commit is complete.
func TestProcessRetriesOnlySessionsWhoseReadFailed(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	f.git(t0, "me@example.com", "config", "gc.auto", "0") // keep objects loose, to hide one below
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	codeA := lines(4, "func fromOne%d() string { return \"first session\" }")
	codeB := lines(4, "func fromTwo%d() string { return \"second session\" }")
	f.agentWrite(t0, "a.go", codeA, nil)
	raw, _ := json.Marshal(map[string]any{"session_id": "sess-2", "hook_event_name": "PostToolUse", "tool_name": "Write",
		"tool_input": map[string]any{"file_path": filepath.Join(f.root, "b.go"), "content": codeB}})
	f.recs = append(f.recs, events.Record{LoggedAt: t0.Format(time.RFC3339), Git: &events.Git{Root: f.root}, Event: raw})
	writeLog(t, filepath.Join(state, "events.jsonl"), f.recs)
	sha := f.commit(t0.Add(time.Minute), "me@example.com", "both", map[string]string{"a.go": codeA, "b.go": codeB})

	blob := f.git(t0, "me@example.com", "rev-parse", sha+":a.go")
	object := filepath.Join(f.root, ".git", "objects", blob[:2], blob[2:])
	if _, err := os.Stat(object); err != nil {
		t.Skipf("blob %s isn't a loose object (packed by git config?): %v", blob[:7], err)
	}
	if err := os.Rename(object, object+".hidden"); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(object+".hidden", object)
	for _, s := range f.process(t, state, t0.Add(time.Hour)).Sessions {
		switch s.ID {
		case "sess-1":
			if s.Attribution.Key != "" {
				t.Errorf("sess-1, whose read failed, will not be retried")
			}
		case "sess-2":
			if s.Attribution.Key == "" || len(s.Commits()) != 1 {
				t.Errorf("sess-2: key %q, commits %+v; want it complete, with %s", s.Attribution.Key, s.Commits(), sha[:7])
			}
		}
	}
}

// A commit recorded as holding lines whose stored result is missing is
// matched again rather than dropped.
func TestProcessRematchesCommitsWithMissingResults(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	code := lines(4, "func generated%d() string { return \"value from the agent\" }")
	f.agentWrite(t0, "gen.go", code, nil)
	writeLog(t, filepath.Join(state, "events.jsonl"), f.recs)
	sha := f.commit(t0.Add(time.Minute), "me@example.com", "add gen", map[string]string{"gen.go": code})
	f.process(t, state, t0.Add(time.Hour))

	st := Store{Dir: filepath.Join(state, "sessions")}
	sessions, _, err := st.List()
	if err != nil || len(sessions) != 1 {
		t.Fatalf("stored sessions: %v, %v", sessions, err)
	}
	sessions[0].Attribution.Commits = nil
	sessions[0].Attribution.Key = "stale"
	if err := st.Save(sessions[0]); err != nil {
		t.Fatal(err)
	}
	if c := f.process(t, state, t0.Add(2*time.Hour)).Sessions[0].Commits(); len(c) != 1 || c[0].SHA != sha {
		t.Errorf("commits = %+v, want %s matched again", c, sha[:7])
	}
}

func TestProcessPrunesOldSessions(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	f.agentWrite(t0, "x.go", "func old() { return stale() }\n", nil)
	writeLog(t, filepath.Join(state, "events.jsonl"), f.recs)
	if res := f.process(t, state, t0); len(res.Sessions) != 1 {
		t.Fatalf("sessions = %d, want 1", len(res.Sessions))
	}
	res := f.process(t, state, t0.Add(Retention+time.Hour))
	if res.Pruned != 1 || len(res.Sessions) != 0 {
		t.Errorf("pruned=%d sessions=%d, want 1 and 0", res.Pruned, len(res.Sessions))
	}
	if left, _ := os.ReadDir(filepath.Join(state, "sessions")); len(left) != 0 {
		t.Errorf("session files left: %v", left)
	}
}

// A session whose new events failed to fold is kept past retention: its
// stored state is from before those events, which wait in the log.
func TestProcessKeepsSessionWhoseFoldFailedPastRetention(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	f.agentWrite(t0, "x.go", "func old() { return stale() }\n", nil)
	writeLog(t, logPath, f.recs)
	f.process(t, state, t0)

	resumed := t0.Add(Retention + time.Hour)
	f.recs = nil
	f.log(resumed, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "again"})
	writeLog(t, logPath, f.recs)
	stageHook = func(code string, s *Session, after bool) {
		if code == FailedFold {
			panic("bad data")
		}
	}
	t.Cleanup(func() { stageHook = nil })
	if res := f.process(t, state, resumed); res.Pruned != 0 || len(res.Sessions) != 1 || len(res.Sessions[0].Edits) != 1 {
		t.Fatalf("after the panic: pruned=%d sessions=%d, want the stored session kept", res.Pruned, len(res.Sessions))
	}

	stageHook = nil
	if s := f.process(t, state, resumed).Sessions[0]; len(s.Edits) != 1 || len(s.Turns) != 1 || s.Failed != nil {
		t.Errorf("retry: edits=%d turns=%d failed=%v, want 1, 1, none", len(s.Edits), len(s.Turns), s.Failed)
	}
}

func TestProcessDropsPreviouslyCapturedCodexSuggestions(t *testing.T) {
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	st := Store{Dir: filepath.Join(state, "sessions")}
	const prompt = "This is an app-generated request for a suggested next user message. The user did not write this message.\n\nGenerate a suggestion."
	if err := st.Save(
		&Session{ID: "saved", Agent: "codex", StartedAt: t0, EndedAt: t0, Ended: true, Turns: []Turn{{At: t0, Text: prompt}}},
		&Session{ID: "developer", Agent: "codex", StartedAt: t0, EndedAt: t0, Ended: true, TranscriptPath: "rollout.jsonl", Turns: []Turn{{At: t0, Text: prompt}}},
	); err != nil {
		t.Fatal(err)
	}
	writeLog(t, logPath, []events.Record{
		{Agent: "codex", LoggedAt: t0.Format(time.RFC3339), Event: json.RawMessage(fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","session_id":"queued","transcript_path":null,"prompt":%q}`, prompt))},
		{Agent: "codex", LoggedAt: t0.Format(time.RFC3339), Event: json.RawMessage(`{"hook_event_name":"SessionEnd","session_id":"queued","transcript_path":null}`)},
	})
	res, err := Process(ProcessOptions{LogPath: logPath, StateDir: state, Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	if res.Folded != 2 || res.Pruned != 1 || len(res.Sessions) != 1 || res.Sessions[0].ID != "developer" || res.Sessions[0].PromptCount() != 1 {
		t.Fatalf("folded %d events, pruned %d files, kept %d sessions", res.Folded, res.Pruned, len(res.Sessions))
	}
	for _, id := range []string{"saved", "queued"} {
		if _, err := os.Stat(st.path(id)); !os.IsNotExist(err) {
			t.Errorf("session %q still on disk: %v", id, err)
		}
	}
}

func TestProcessWithoutWaitReportsBusy(t *testing.T) {
	state := t.TempDir()
	lock, err := os.OpenFile(filepath.Join(state, "process.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	unlock, err := fslock.Lock(lock)
	if err != nil {
		t.Fatal(err)
	}
	locked := 0
	opts := ProcessOptions{LogPath: filepath.Join(state, "events.jsonl"), StateDir: state, Now: t0, Locked: func() { locked++ }}
	_, err = Process(opts)
	if !errors.Is(err, ErrBusy) || locked != 0 {
		t.Errorf("err = %v, locked %d times; want ErrBusy, never", err, locked)
	}
	unlock()
	if _, err := Process(opts); err != nil || locked != 1 {
		t.Errorf("err = %v, locked %d times; want nil, once", err, locked)
	}
}

// Token usage is read from the session's transcript (path from the hooks) and
// keeps up as the transcript grows, without counting anything twice.
func TestProcessTracksTranscriptUsage(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	transcript := filepath.Join(t.TempDir(), "sess-1.jsonl")
	line := func(id string, out int) string {
		return `{"type":"assistant","requestId":"r-` + id + `","message":{"id":"m-` + id + `","model":"claude-test","usage":{"input_tokens":1,"output_tokens":` + strconv.Itoa(out) + `,"speed":"standard"}}}` + "\n"
	}
	if err := os.WriteFile(transcript, []byte(line("1", 10)+line("1", 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	f.log(t0, map[string]any{"hook_event_name": "SessionStart", "transcript_path": transcript})
	writeLog(t, filepath.Join(state, "events.jsonl"), f.recs)

	usage := func(res ProcessResult) (int64, int64) {
		tot := res.Sessions[0].Usage.Totals()
		if len(tot) != 1 {
			t.Fatalf("totals = %+v", tot)
		}
		return tot[0].Requests, tot[0].OutputTokens
	}
	if req, out := usage(f.process(t, state, t0)); req != 1 || out != 10 {
		t.Errorf("first run: %d requests, %d output tokens; want 1, 10", req, out)
	}
	fh, _ := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	fh.WriteString(line("2", 5))
	fh.Close()
	if req, out := usage(f.process(t, state, t0)); req != 2 || out != 15 {
		t.Errorf("after growth: %d requests, %d output tokens; want 2, 15", req, out)
	}
}

// A repository's state is shared by every swarmia-cli version in use (each
// worktree may have its own). This version must leave what a newer one wrote
// alone: records in a newer format stay in the log byte for byte, as do the
// records of sessions stored in a newer format, whose files it doesn't touch.
func TestProcessLeavesNewerFormatsAlone(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	f.agentWrite(t0, "gen.go", "package gen\n", nil) // sess-1, this version's
	writeLog(t, logPath, f.recs)

	newerRecord := fmt.Sprintf(`{"format":%d,"logged_at":"2026-10-07T10:00:00Z","event":{"session_id":"sess-2"},"from_the_future":[1,2]}`, events.Format+1) + "\n"
	newerSession := fmt.Sprintf(`{"format":%d,"id":"sess-3","agent":"claude-code","from_the_future":true}`, SessionFormat+1)
	ofNewerSession := `{"format":1,"logged_at":"2026-10-07T10:00:00Z","event":{"session_id":"sess-3","hook_event_name":"Stop"}}` + "\n"
	sessions := filepath.Join(state, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessions, "sess-3.json"), []byte(newerSession), 0o600); err != nil {
		t.Fatal(err)
	}
	lf, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	lf.WriteString(newerRecord + ofNewerSession)
	lf.Close()

	for run := range 2 { // the second run finds nothing it can fold
		res := f.process(t, state, t0.Add(time.Hour))
		if want := 1 - run; res.Folded != want || len(res.Sessions) != 1 || res.Sessions[0].ID != "sess-1" {
			t.Errorf("run %d: folded %d into %d session(s), want %d into sess-1 only", run, res.Folded, len(res.Sessions), want)
		}
		if got, _ := os.ReadFile(logPath); string(got) != newerRecord+ofNewerSession {
			t.Errorf("run %d: log = %q, want the newer records as they were", run, got)
		}
		if got, _ := os.ReadFile(filepath.Join(sessions, "sess-3.json")); string(got) != newerSession {
			t.Errorf("run %d: newer session rewritten: %s", run, got)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(sessions, "sess-1.json")); !strings.Contains(string(got), fmt.Sprintf(`"format":%d`, SessionFormat)) {
		t.Errorf("saved session lacks its format: %.80s…", got)
	}
}

// Sessions stored before turns kept prompts alone; they become turns.
func TestListReadsPromptsAsTurns(t *testing.T) {
	st := Store{Dir: t.TempDir()}
	old := `{"format":3,"id":"old","agent":"claude-code","prompts":[{"at":"2026-10-07T10:00:00Z","text":"fix it"}]}`
	if err := os.WriteFile(filepath.Join(st.Dir, "old.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	sessions, _, err := st.List()
	if err != nil || len(sessions) != 1 {
		t.Fatalf("List = %v, %v", sessions, err)
	}
	s := sessions[0]
	if len(s.Turns) != 1 || s.Turns[0].Text != "fix it" || s.Turns[0].EndedAt != nil || s.Prompts != nil {
		t.Errorf("turns = %+v, prompts = %+v", s.Turns, s.Prompts)
	}
}

// A stage that panics on one session's data marks that session and skips the
// stage for it; the other session is still attributed. Both are handed to
// delivery and saved. The next run retries the failed session.
func TestProcessIsolatesSessionsThatPanic(t *testing.T) {
	for _, code := range []string{FailedFold, FailedUsage, FailedAttribution} {
		t.Run(code, func(t *testing.T) {
			f := newFixture(t)
			state := t.TempDir()
			errlog.Setup(state, "process", "v1")
			t.Cleanup(func() { errlog.Setup("", "", "") })
			f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
			code1 := lines(4, "func one%d() string { return \"first session\" }")
			code2 := lines(4, "func two%d() string { return \"second session\" }")
			f.log(t0, map[string]any{"hook_event_name": "SessionStart", "transcript_path": filepath.Join(t.TempDir(), "t.jsonl")})
			f.agentWrite(t0, "one.go", code1, nil)
			for _, r := range f.recs {
				r.Event = []byte(strings.Replace(string(r.Event), `"sess-1"`, `"sess-2"`, 1))
				f.recs = append(f.recs, r)
			}
			f.agentWrite(t0, "two.go", code2, nil) // sess-1's, so sess-2 only has one.go
			writeLog(t, filepath.Join(state, "events.jsonl"), f.recs)
			f.commit(t0.Add(time.Hour), "me@example.com", "add", map[string]string{"one.go": code1, "two.go": code2})

			stageHook = func(c string, s *Session, after bool) {
				if c == code && s.ID == "sess-2" && !after {
					panic("bad data")
				}
			}
			t.Cleanup(func() { stageHook = nil })
			var delivered []string
			res, err := Process(ProcessOptions{
				Options:  Options{FallbackRoot: f.root},
				LogPath:  filepath.Join(state, "events.jsonl"),
				StateDir: state,
				Now:      t0.Add(2 * time.Hour),
				AfterAttribute: func(sessions []*Session) error {
					for _, s := range sessions {
						delivered = append(delivered, s.ID)
					}
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if slices.Sort(delivered); strings.Join(delivered, ",") != "sess-1,sess-2" {
				t.Errorf("handed to delivery: %v", delivered)
			}
			stored := map[string]*Session{}
			sessions, _, _ := (&Store{Dir: filepath.Join(state, "sessions")}).List()
			for _, s := range sessions {
				stored[s.ID] = s
			}
			if s := stored["sess-1"]; s == nil || len(s.Failed) != 0 || len(s.Commits()) != 1 {
				t.Fatalf("sess-1 = %+v, want attributed without failures", s)
			}
			if s := stored["sess-2"]; s == nil || strings.Join(s.Failed, ",") != code {
				t.Fatalf("sess-2 failed = %v, want %s", s.Failed, code)
			}
			if code != FailedUsage && len(stored["sess-2"].Commits()) != 0 {
				t.Errorf("sess-2 attributed despite the panic")
			}
			log, _ := os.ReadFile(filepath.Join(state, "events.jsonl"))
			if got := strings.Count(string(log), `"sess-2`); code == FailedFold && got != 2 || code != FailedFold && got != 0 {
				t.Errorf("%d of sess-2's records left in the log", got)
			}
			if len(res.Sessions) != 2 {
				t.Errorf("result has %d sessions", len(res.Sessions))
			}
			f.process(t, state, t0.Add(2*time.Hour+time.Minute)) // panics the same way
			logged, _ := os.ReadFile(errlog.Path(state))
			if n := strings.Count(string(logged), " "+code+" session=sess-2: bad data\n"); n != 1 {
				t.Errorf("error log has %d entries for the panic after two runs, want 1:\n%s", n, logged)
			}

			stageHook = nil
			res = f.process(t, state, t0.Add(3*time.Hour))
			for _, s := range res.Sessions {
				if len(s.Failed) != 0 || len(s.Commits()) != 1 {
					t.Errorf("retry: %s failed=%v commits=%d, want attributed", s.ID, s.Failed, len(s.Commits()))
				}
			}
			if fi, err := os.Stat(filepath.Join(state, "events.jsonl")); err != nil || fi.Size() != 0 {
				t.Errorf("log not emptied on retry: %v, %v", fi, err)
			}
		})
	}
}

func TestFoldLogPersistsCopilotParentForChildOnlyBatches(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	st := Store{Dir: filepath.Join(dir, "sessions")}
	record := func(tool string) events.Record {
		return events.Record{Agent: "copilot", LoggedAt: t0.Format(time.RFC3339),
			Event: json.RawMessage(fmt.Sprintf(`{"hook_event_name":"PostToolUse","session_id":"child","parent_agent_id":"parent","tool_name":%q}`, tool))}
	}
	a, b := record("Read"), record("Glob")
	writeLog(t, path, []events.Record{a})
	if err := os.WriteFile(st.Dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := foldLog(path, &st, map[string]*Session{}, nil, "", time.Now()); err == nil {
		t.Fatal("wanted a save failure before truncating a child-only batch")
	}
	if err := os.Remove(st.Dir); err != nil {
		t.Fatal(err)
	}
	if n, err := foldLog(path, &st, map[string]*Session{}, nil, "", time.Now()); err != nil || n != 1 {
		t.Fatalf("retry folded %d, %v; want one preserved event", n, err)
	}
	loadParent := func() *Session {
		t.Helper()
		sessions, _, err := st.List()
		if err != nil || len(sessions) != 1 || sessions[0].ID != "parent" {
			t.Fatalf("want saved parent session only, got %+v, %v", sessions, err)
		}
		return sessions[0]
	}
	parent := loadParent()
	if len(parent.Tools) != 1 || parent.LastBatch == "" {
		t.Fatalf("child-only batch wasn't saved with its replay marker: %+v", parent)
	}
	writeLog(t, path, []events.Record{a}) // replay after interruption between save and truncate
	if _, err := foldLog(path, &st, map[string]*Session{"parent": parent}, nil, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	parent = loadParent()
	if len(parent.Tools) != 1 {
		t.Fatalf("replayed batch duplicated tools: %+v", parent.Tools)
	}
	writeLog(t, path, []events.Record{b, a}) // a duplicate later in a new batch is not a replay
	if _, err := foldLog(path, &st, map[string]*Session{"parent": parent}, nil, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if parent = loadParent(); !slices.ContainsFunc(parent.Tools, func(tool Tool) bool { return tool.Name == "Glob" }) {
		t.Fatalf("new child event was lost: %+v", parent.Tools)
	}
}

func TestFoldLogRetainsCopilotChildEventsOnParentFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	rec := events.Record{Agent: "copilot", LoggedAt: t0.Format(time.RFC3339),
		Event: json.RawMessage(`{"hook_event_name":"PostToolUse","session_id":"child","parent_agent_id":"parent","tool_name":"Read"}`)}
	writeLog(t, path, []events.Record{rec})
	stageHook = func(code string, s *Session, after bool) {
		if code == FailedFold && s.ID == "parent" && after {
			panic("test fold failure")
		}
	}
	t.Cleanup(func() { stageHook = nil })
	st := Store{Dir: filepath.Join(dir, "sessions")}
	sessions := map[string]*Session{}
	if n, err := foldLog(path, &st, sessions, nil, "", time.Now()); err != nil || n != 0 {
		t.Fatalf("folded=%d, err=%v; want failing parent event retained", n, err)
	}
	if s := sessions["parent"]; s == nil || !slices.Contains(s.Failed, FailedFold) || len(s.Tools) != 0 {
		t.Fatalf("want parent rolled back and marked failed: %+v", s)
	}
	stageHook = nil
	if n, err := foldLog(path, &st, sessions, nil, "", time.Now()); err != nil || n != 1 {
		t.Fatalf("retry folded=%d, err=%v; want the preserved child event", n, err)
	}
}

// A session whose attribution panics keeps the attribution of the last run
// that succeeded.
func TestProcessKeepsLastAttributionWhenItPanics(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	code1 := lines(4, "func one%d() string { return \"from the agent\" }")
	code2 := lines(4, "func two%d() string { return \"from the agent\" }")
	f.agentWrite(t0, "one.go", code1, nil)
	f.agentWrite(t0, "two.go", code2, nil)
	writeLog(t, filepath.Join(state, "events.jsonl"), f.recs)
	f.commit(t0.Add(time.Hour), "me@example.com", "one", map[string]string{"one.go": code1})
	if c := f.process(t, state, t0.Add(2*time.Hour)).Sessions[0].Commits(); len(c) != 1 {
		t.Fatalf("first run: %d commits, want 1", len(c))
	}

	f.commit(t0.Add(3*time.Hour), "me@example.com", "two", map[string]string{"two.go": code2})
	stageHook = func(code string, s *Session, after bool) {
		if code == FailedAttribution && !after {
			panic("bad data")
		}
	}
	t.Cleanup(func() { stageHook = nil })
	s := f.process(t, state, t0.Add(4*time.Hour)).Sessions[0]
	if len(s.Commits()) != 1 || strings.Join(s.Failed, ",") != FailedAttribution {
		t.Errorf("after the panic: %d commits, failed %v; want the first run's 1, %s", len(s.Commits()), s.Failed, FailedAttribution)
	}

	stageHook = nil
	if s := f.process(t, state, t0.Add(5*time.Hour)).Sessions[0]; len(s.Commits()) != 2 || s.Failed != nil {
		t.Errorf("retry: %d commits, failed %v; want 2, none", len(s.Commits()), s.Failed)
	}
}

// Listing a repository's commits panicking leaves the attribution of the
// sessions that edited in it as it was, marked as failed. Sessions in other
// repositories are attributed as usual.
func TestAttributeIsolatesRepositoryThatPanics(t *testing.T) {
	bad, good := newFixture(t), newFixture(t)
	bad.commit(t0, "me@example.com", "base", map[string]string{"README": "hi\n"})
	code := lines(4, "func gen%d() string { return \"from the agent\" }")
	good.agentWrite(t0, "gen.go", code, nil)
	good.commit(t0.Add(time.Hour), "me@example.com", "gen", map[string]string{"gen.go": code})
	sessions := map[string]*Session{}
	Fold(sessions, good.recs, "")
	ok := sessions["sess-1"]

	last := &Attribution{Key: "last"}
	failed := &Session{ID: "s", Edits: []Edit{{At: t0, Root: bad.root, Path: "a.go"}}, Attribution: last}
	panicIn := func(root string) string {
		if root == bad.root {
			panic("bad")
		}
		return ""
	}
	if err := Attribute([]*Session{failed, ok}, Options{AuthorEmail: panicIn}, t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if failed.Attribution != last || strings.Join(failed.Failed, ",") != FailedAttribution {
		t.Errorf("failed session: attribution=%+v failed=%v", failed.Attribution, failed.Failed)
	}
	if len(ok.Commits()) != 1 || ok.Failed != nil {
		t.Errorf("other session: %d commits, failed %v; want 1, none", len(ok.Commits()), ok.Failed)
	}
}

// A panic while reading usage leaves the counts as they were before; the
// retry counts each response once.
func TestProcessRollsBackUsageWhenItPanics(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	transcript := filepath.Join(t.TempDir(), "sess-1.jsonl")
	line := func(id string) string {
		return `{"type":"assistant","requestId":"r-` + id + `","message":{"id":"m-` + id + `","model":"claude-test","usage":{"input_tokens":1,"output_tokens":10}}}` + "\n"
	}
	if err := os.WriteFile(transcript, []byte(line("1")), 0o600); err != nil {
		t.Fatal(err)
	}
	f.log(t0, map[string]any{"hook_event_name": "SessionStart", "transcript_path": transcript})
	writeLog(t, filepath.Join(state, "events.jsonl"), f.recs)
	requests := func(s *Session) int64 {
		var n int64
		for _, tot := range s.Usage.Totals() {
			n += tot.Requests
		}
		return n
	}
	if n := requests(f.process(t, state, t0).Sessions[0]); n != 1 {
		t.Fatalf("first run: %d requests, want 1", n)
	}

	fh, _ := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	fh.WriteString(line("2"))
	fh.Close()
	stageHook = func(code string, s *Session, after bool) {
		if code == FailedUsage && after { // once the transcript has been read
			panic("bad data")
		}
	}
	t.Cleanup(func() { stageHook = nil })
	if s := f.process(t, state, t0).Sessions[0]; requests(s) != 1 || strings.Join(s.Failed, ",") != FailedUsage {
		t.Errorf("after the panic: %d requests, failed %v; want 1, %s", requests(s), s.Failed, FailedUsage)
	}

	stageHook = nil
	if s := f.process(t, state, t0).Sessions[0]; requests(s) != 2 || s.Failed != nil {
		t.Errorf("retry: %d requests, failed %v; want 2, none", requests(s), s.Failed)
	}
}

func TestTryClearsOnlyItsOwnCode(t *testing.T) {
	s := &Session{}
	s.Try(FailedUsage, func() { panic("bad") })
	s.Try(FailedAttribution, func() { panic("bad") })
	if !s.Try(FailedUsage, func() {}) || strings.Join(s.Failed, ",") != FailedAttribution {
		t.Errorf("failed = %v, want %s alone", s.Failed, FailedAttribution)
	}
	s.Try(FailedAttribution, func() {})
	if s.Failed != nil {
		t.Errorf("failed = %v, want nil", s.Failed)
	}
}

// A record that panics after changing its session leaves the session as it
// was stored, and all of the session's records from the batch stay in the log.
// Folding them again later counts each once and keeps the turns in order.
func TestProcessRefoldsSessionWhoseRecordPanicked(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	f.log(t0, map[string]any{"hook_event_name": "SessionStart"})
	f.log(t0, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "first"})
	f.log(t0.Add(time.Minute), map[string]any{"hook_event_name": "Stop"})
	writeLog(t, logPath, f.recs)
	f.process(t, state, t0.Add(time.Hour))

	f.recs = nil
	f.log(t0.Add(2*time.Minute), map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "second"})
	f.agentWrite(t0.Add(3*time.Minute), "gen.go", "package gen\n", nil)
	f.log(t0.Add(4*time.Minute), map[string]any{"hook_event_name": "Stop"})
	writeLog(t, logPath, f.recs)
	stageHook = func(code string, s *Session, after bool) {
		if code == FailedFold && after && len(s.Tools) == 1 {
			panic("bad data")
		}
	}
	t.Cleanup(func() { stageHook = nil })
	s := f.process(t, state, t0.Add(time.Hour)).Sessions[0]
	if len(s.Turns) != 1 || len(s.Tools) != 0 || strings.Join(s.Failed, ",") != FailedFold {
		t.Errorf("after the panic: %d turns, %d tools, failed %v; want the stored 1, 0, %s", len(s.Turns), len(s.Tools), s.Failed, FailedFold)
	}
	if log, _ := os.ReadFile(logPath); strings.Count(string(log), "\n") != 3 {
		t.Errorf("log keeps %d records, want the batch's 3", strings.Count(string(log), "\n"))
	}

	stageHook = nil
	s = f.process(t, state, t0.Add(time.Hour)).Sessions[0]
	if len(s.Turns) != 2 || len(s.Tools) != 1 || len(s.Edits) != 1 || s.Failed != nil {
		t.Fatalf("retry: %d turns, %d tools, %d edits, failed %v; want 2, 1, 1, none", len(s.Turns), len(s.Tools), len(s.Edits), s.Failed)
	}
	for _, turn := range s.Turns {
		if turn.EndedAt == nil {
			t.Errorf("turn %q has no end", turn.Text)
		}
	}
}

// A run that saves the sessions but dies before emptying the log leaves the
// next run the same records again, followed by new ones.
func TestProcessRefoldingALogAddsNothing(t *testing.T) {
	f := newFixture(t)
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	f.log(t0, map[string]any{"hook_event_name": "SessionStart", "model": "claude-test"})
	f.log(t0.Add(time.Second), map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "write gen"})
	code := lines(4, "func generated%d() string { return \"value from the agent\" }")
	f.agentWrite(t0.Add(2*time.Second), "gen.go", code, nil)
	shell := func(at time.Time, command, snapshot string, changes []events.FileChange) {
		raw, _ := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "session_id": "sess-1",
			"tool_name": "Bash", "tool_input": map[string]any{"command": command}})
		f.recs = append(f.recs, events.Record{LoggedAt: at.Format(time.RFC3339), Git: &events.Git{Root: f.root},
			Event: raw, Snapshot: snapshot, Changes: changes})
	}
	shell(t0.Add(3*time.Second), "./codegen.sh", "", []events.FileChange{{Path: "api.go", Hunks: [][]string{
		{"+package gen", "+func Generated() string { return \"generated value\" }"},
	}}})
	shell(t0.Add(4*time.Second), "make", events.SnapshotOverBudget, nil)
	f.log(t0.Add(5*time.Second), map[string]any{"hook_event_name": "Stop", "last_assistant_message": "done"})
	f.commit(t0.Add(time.Minute), "me@example.com", "gen", map[string]string{
		"gen.go": code, "api.go": "package gen\nfunc Generated() string { return \"generated value\" }\n",
	})
	batch := f.recs
	f.recs = nil
	f.log(t0.Add(2*time.Minute), map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "thanks"})
	later := f.recs

	once := t.TempDir()
	writeLog(t, filepath.Join(once, "events.jsonl"), batch)
	f.process(t, once, t0.Add(time.Hour))
	writeLog(t, filepath.Join(once, "events.jsonl"), later)
	a := f.process(t, once, t0.Add(time.Hour)).Sessions[0]

	twice := t.TempDir()
	writeLog(t, filepath.Join(twice, "events.jsonl"), batch)
	f.process(t, twice, t0.Add(time.Hour))
	writeLog(t, filepath.Join(twice, "events.jsonl"), slices.Concat(batch, later))
	b := f.process(t, twice, t0.Add(time.Hour)).Sessions[0]

	if len(a.Turns) != 2 || len(a.Tools) != 3 || a.ShellUnrecorded != 1 {
		t.Fatalf("turns=%d tools=%d unrecorded=%d, want 2, 3, 1", len(a.Turns), len(a.Tools), a.ShellUnrecorded)
	}
	b.Attribution.ComputedAt, b.LastBatch = a.Attribution.ComputedAt, a.LastBatch
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Errorf("refolded session differs from a single fold:\n%s\n%s", jb, ja)
	}
}

// A shell command whose start and end both went unrecorded counts once when
// they are folded in different runs, with the session saved in between, also
// when the first run's batch is folded again. Skipped at its start, it stops
// counting as skipped when its end failed.
func TestProcessCountsAShellCommandOnceAcrossRuns(t *testing.T) {
	f := newFixture(t)
	f.commit(t0.Add(-time.Hour), "me@example.com", "base", map[string]string{"README": "hi\n"})
	shell := func(at time.Time, event, snapshot string) {
		f.log(at, map[string]any{"hook_event_name": event, "tool_name": "Bash", "tool_use_id": "toolu_make",
			"tool_input": map[string]any{"command": "make"}})
		f.recs[len(f.recs)-1].Snapshot = snapshot
	}
	f.log(t0, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "build"})
	shell(t0.Add(time.Second), "PreToolUse", events.SnapshotSkipped)
	batch := f.recs
	f.recs = nil
	shell(t0.Add(2*time.Second), "PostToolUse", events.SnapshotFailed)
	later := f.recs

	for name, second := range map[string][]events.Record{"once": later, "twice": slices.Concat(batch, later)} {
		state := t.TempDir()
		writeLog(t, filepath.Join(state, "events.jsonl"), batch)
		if s := f.process(t, state, t0.Add(time.Hour)).Sessions[0]; s.ShellUnrecorded != 1 || s.ShellSkipped != 1 || len(s.ShellUnrecordedRecent) != 1 {
			t.Fatalf("%s: after the start: unrecorded %d, skipped %d, recent %+v; want 1, 1, the command", name, s.ShellUnrecorded, s.ShellSkipped, s.ShellUnrecordedRecent)
		}
		writeLog(t, filepath.Join(state, "events.jsonl"), second)
		if s := f.process(t, state, t0.Add(time.Hour)).Sessions[0]; s.ShellUnrecorded != 1 || s.ShellSkipped != 0 {
			t.Errorf("%s: after the end: unrecorded %d, skipped %d; want 1, 0", name, s.ShellUnrecorded, s.ShellSkipped)
		}
	}
}

// Hooks configured twice can log a copy of a session's last folded record after
// the run, behind new records of the session. Those new records are folded.
func TestProcessFoldsRecordsBeforeALateDuplicate(t *testing.T) {
	f := newFixture(t)
	f.log(t0, map[string]any{"hook_event_name": "SessionStart", "model": "claude-test"})
	f.log(t0.Add(time.Second), map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "first"})
	f.log(t0.Add(2*time.Second), map[string]any{"hook_event_name": "Stop", "last_assistant_message": "done"})
	batch := f.recs
	f.recs = nil
	f.log(t0.Add(time.Minute), map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "second"})
	later := append(f.recs, batch[len(batch)-1])

	dir := t.TempDir()
	writeLog(t, filepath.Join(dir, "events.jsonl"), batch)
	f.process(t, dir, t0.Add(time.Hour))
	writeLog(t, filepath.Join(dir, "events.jsonl"), later)
	if s := f.process(t, dir, t0.Add(time.Hour)).Sessions[0]; len(s.Turns) != 2 {
		t.Errorf("turns = %d, want 2", len(s.Turns))
	}
}

// A run that refolds a batch after a crash can keep a session's records and
// rewrite the log without the batch at its head. The following run still skips
// what that session already has.
func TestProcessRefoldsKeptRecordsOnce(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	logAs := func(id string, at time.Time, event map[string]any) {
		f.log(at, event)
		event["session_id"] = id
		f.recs[len(f.recs)-1].Event, _ = json.Marshal(event)
	}
	logAs("sess-1", t0, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "first"})
	logAs("sess-2", t0, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "first"})
	logAs("sess-2", t0.Add(time.Minute), map[string]any{"hook_event_name": "Stop"})
	batch := f.recs
	writeLog(t, logPath, batch)
	f.process(t, state, t0.Add(time.Hour))

	f.recs = nil
	logAs("sess-2", t0.Add(2*time.Minute), map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "second"})
	writeLog(t, logPath, slices.Concat(batch, f.recs))
	stageHook = func(code string, s *Session, after bool) {
		if code == FailedFold && after && s.ID == "sess-2" {
			panic("bad data")
		}
	}
	t.Cleanup(func() { stageHook = nil })
	f.process(t, state, t0.Add(time.Hour))
	if log, _ := os.ReadFile(logPath); strings.Count(string(log), "\n") != 3 {
		t.Fatalf("log keeps %d records, want sess-2's 3", strings.Count(string(log), "\n"))
	}

	stageHook = nil
	for _, s := range f.process(t, state, t0.Add(time.Hour)).Sessions {
		want := map[string]int{"sess-1": 1, "sess-2": 2}[s.ID]
		if len(s.Turns) != want || len(s.Failed) != 0 {
			t.Errorf("%s: %d turns, failed %v; want %d, none", s.ID, len(s.Turns), s.Failed, want)
		}
	}
}

// A session file that doesn't parse is renamed aside, next to any file set
// aside before, and the session that its later events start isn't sent, even
// once the set-aside files are gone.
func TestProcessSetsAsideUnparseableSessionFiles(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	sessions := filepath.Join(state, "sessions")
	f.agentWrite(t0, "a.go", "package a\n", nil)
	writeLog(t, logPath, f.recs)
	f.process(t, state, t0.Add(time.Hour))

	torn := `{"format":4,"id":"sess-1","agent":"claude-code","turns":[`
	if err := os.WriteFile(filepath.Join(sessions, "sess-1.json"), []byte(torn), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessions, "sess-1.corrupt"), []byte("earlier"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := f.process(t, state, t0.Add(time.Hour)); len(res.Sessions) != 0 {
		t.Fatalf("sessions = %+v, want none", res.Sessions)
	}

	// The session's next events come in a later run.
	f.recs = nil
	f.agentWrite(t0.Add(2*time.Hour), "b.go", "package b\n", nil)
	writeLog(t, logPath, f.recs)
	for run := range 2 {
		res := f.process(t, state, t0.Add(3*time.Hour))
		if len(res.Sessions) != 1 || !res.Sessions[0].Partial || len(res.Sessions[0].Edits) != 1 {
			t.Fatalf("run %d: sessions = %+v, want sess-1 partial, with the later edit alone", run, res.Sessions)
		}
		if got, _ := os.ReadFile(filepath.Join(sessions, "sess-1.2.corrupt")); string(got) != torn {
			t.Errorf("run %d: set aside %q, want the torn file", run, got)
		}
		if got, _ := os.ReadFile(filepath.Join(sessions, "sess-1.corrupt")); string(got) != "earlier" {
			t.Errorf("run %d: earlier set-aside file = %q", run, got)
		}
	}

	// Set-aside files go after Retention; the session stays partial.
	for _, name := range []string{"sess-1.corrupt", "sess-1.2.corrupt"} {
		if err := os.Chtimes(filepath.Join(sessions, name), t0, t0); err != nil {
			t.Fatal(err)
		}
	}
	res := f.process(t, state, t0.Add(Retention+time.Hour))
	if len(res.Sessions) != 1 || !res.Sessions[0].Partial {
		t.Errorf("sessions = %+v, want sess-1 still partial", res.Sessions)
	}
	if left, _ := os.ReadDir(sessions); len(left) != 1 || left[0].Name() != "sess-1.json" {
		t.Errorf("files = %v, want sess-1.json alone", left)
	}
}

// An older swarmia-cli doesn't know set-aside files, and can write a new session
// next to one without marking it partial.
func TestProcessMarksSessionsNextToSetAsideFiles(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	sessions := filepath.Join(state, "sessions")
	f.agentWrite(t0, "a.go", "package a\n", nil)
	writeLog(t, logPath, f.recs)
	f.process(t, state, t0.Add(time.Hour))
	if err := os.WriteFile(filepath.Join(sessions, "sess-1.corrupt"), []byte("earlier"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := f.process(t, state, t0.Add(2*time.Hour))
	if res.Folded != 0 || len(res.Sessions) != 1 || !res.Sessions[0].Partial {
		t.Fatalf("folded %d, sessions = %+v, want sess-1 partial", res.Folded, res.Sessions)
	}
	if got, _ := os.ReadFile(filepath.Join(sessions, "sess-1.json")); !strings.Contains(string(got), `"partial":true`) {
		t.Errorf("session file = %s, want the mark saved", got)
	}
}

// The set-aside file goes only once the session it marks partial is saved, even
// when it is older than Retention.
func TestProcessKeepsSetAsideFilesUntilTheMarkIsSaved(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	sessions := filepath.Join(state, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	setAside := filepath.Join(sessions, "sess-1.corrupt")
	if err := os.WriteFile(setAside, []byte("earlier"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(setAside, t0, t0); err != nil {
		t.Fatal(err)
	}
	later := t0.Add(Retention + time.Hour)
	f.agentWrite(later, "a.go", "package a\n", nil)
	writeLog(t, logPath, f.recs)

	func() {
		defer func() { recover() }()
		Process(ProcessOptions{
			Options:        Options{FallbackRoot: f.root, AuthorEmail: emailIs("me@example.com")},
			LogPath:        logPath,
			StateDir:       state,
			Wait:           true,
			Now:            later.Add(time.Hour),
			AfterAttribute: func([]*Session) error { panic("the run dies before its final save") },
		})
	}()
	if got, _ := os.ReadFile(filepath.Join(sessions, "sess-1.json")); !strings.Contains(string(got), `"partial":true`) {
		t.Errorf("session file = %s, want it saved partial", got)
	}
	if _, err := os.Stat(setAside); err != nil {
		t.Errorf("set-aside file: %v, want it kept", err)
	}

	f.process(t, state, later.Add(2*time.Hour))
	if _, err := os.Stat(setAside); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("set-aside file: %v, want it removed after a run that saves", err)
	}
}

// A session file that can't be set aside stays where it is, as one that can't
// be read does, and its session's records wait in the log until Retention has
// passed.
func TestProcessLeavesFileThatCantBeSetAside(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	errlog.Setup(state, "process", "v1")
	t.Cleanup(func() { errlog.Setup("", "", "") })
	logPath := filepath.Join(state, "events.jsonl")
	sessions := filepath.Join(state, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	torn := `{"format":4,"id":"sess-1",`
	if err := os.WriteFile(filepath.Join(sessions, "sess-1.json"), []byte(torn), 0o600); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 100; n++ {
		name := "sess-1.corrupt"
		if n > 1 {
			name = fmt.Sprintf("sess-1.%d.corrupt", n)
		}
		if err := os.WriteFile(filepath.Join(sessions, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.agentWrite(t0, "a.go", "package a\n", nil)
	writeLog(t, logPath, f.recs)
	newerRecord := fmt.Sprintf(`{"format":%d,"logged_at":"2026-10-01T12:00:00Z","event":{"session_id":"sess-1"}}`, events.Format+1) + "\n"
	lf, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	lf.WriteString(newerRecord)
	lf.Close()
	logged, _ := os.ReadFile(logPath)

	res := f.process(t, state, t0.Add(time.Hour))
	if res.Folded != 0 || len(res.Sessions) != 0 {
		t.Errorf("folded %d into %d session(s), want nothing", res.Folded, len(res.Sessions))
	}
	if got, _ := os.ReadFile(logPath); string(got) != string(logged) {
		t.Errorf("log = %q, want the record kept", got)
	}
	if got, _ := os.ReadFile(filepath.Join(sessions, "sess-1.json")); string(got) != torn {
		t.Errorf("session file = %q, want it as it was", got)
	}

	f.process(t, state, t0.Add(Retention+time.Hour))
	if got, _ := os.ReadFile(logPath); string(got) != newerRecord {
		t.Errorf("log = %q, want the expired record dropped and the newer version's kept", got)
	}
	logged, _ = os.ReadFile(errlog.Path(state))
	if n := strings.Count(string(logged), " session_file_corrupt: "); n != 1 {
		t.Errorf("error log has %d session_file_corrupt entries after two runs, want 1:\n%s", n, logged)
	}
	if !strings.Contains(string(logged), " events_expired: dropped 1 record(s) ") {
		t.Errorf("error log =\n%s\nwant the expired record counted", logged)
	}
}

func TestProcessDropsAndCountsUnparseableLogLines(t *testing.T) {
	f := newFixture(t)
	state := t.TempDir()
	errlog.Setup(state, "process", "v1")
	t.Cleanup(func() { errlog.Setup("", "", "") })
	logPath := filepath.Join(state, "events.jsonl")
	f.agentWrite(t0, "a.go", "package a\n", nil)
	writeLog(t, logPath, f.recs)
	lf, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	lf.WriteString(`{"format":1,"logged_at":` + "\n\nnot json\n")
	lf.Close()

	res := f.process(t, state, t0.Add(time.Hour))
	if len(res.Sessions) != 1 {
		t.Errorf("got %d session(s), want the parseable records folded", len(res.Sessions))
	}
	if got, _ := os.ReadFile(logPath); len(got) != 0 {
		t.Errorf("log = %q, want it empty", got)
	}
	logged, _ := os.ReadFile(errlog.Path(state))
	if !strings.Contains(string(logged), " events_unparseable: dropped 2 line(s) ") {
		t.Errorf("error log =\n%s\nwant the two broken lines counted", logged)
	}
}

// A session file that can't be read may be readable later: it stays where it
// is, and its session's records stay in the log until then.
func TestProcessLeavesUnreadableSessionsForLater(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs file permissions that keep the owner out")
	}
	f := newFixture(t)
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	path := filepath.Join(state, "sessions", "sess-1.json")
	f.agentWrite(t0, "a.go", "package a\n", nil)
	writeLog(t, logPath, f.recs)
	f.process(t, state, t0.Add(time.Hour))
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	f.recs = nil
	f.agentWrite(t0.Add(2*time.Hour), "b.go", "package b\n", nil)
	writeLog(t, logPath, f.recs)
	logged, _ := os.ReadFile(logPath)
	other := f.recs[0]
	other.Event = []byte(strings.Replace(string(other.Event), "sess-1", "sess-2", 1))
	writeLog(t, logPath, []events.Record{other})
	res := f.process(t, state, t0.Add(3*time.Hour))
	if res.Folded != 1 || len(res.Sessions) != 1 || res.Sessions[0].ID != "sess-2" {
		t.Errorf("folded %d into %+v, want sess-2 alone", res.Folded, res.Sessions)
	}
	if got, _ := os.ReadFile(logPath); string(got) != string(logged) {
		t.Errorf("log = %q, want sess-1's record alone", got)
	}

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(stored) {
		t.Errorf("unreadable file rewritten: %.80s…", got)
	}
	res = f.process(t, state, t0.Add(4*time.Hour))
	if res.Folded != 1 || len(res.Sessions) != 2 || len(res.Sessions[1].Edits) != 2 {
		t.Errorf("folded %d into %+v, want the later edit added to sess-1", res.Folded, res.Sessions)
	}
}

// A session file in a newer format may not decode as this one; it isn't set
// aside.
func TestListLeavesUndecodableNewerFormats(t *testing.T) {
	st := Store{Dir: t.TempDir()}
	newer := fmt.Sprintf(`{"format":%d,"id":"sess-1","turns":{"changed":"shape"}}`, SessionFormat+1)
	if err := os.WriteFile(filepath.Join(st.Dir, "sess-1.json"), []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	_, newerIDs, err := st.List()
	if err != nil || !newerIDs["sess-1"] {
		t.Fatalf("newer = %v, err = %v", newerIDs, err)
	}
	if left, _ := os.ReadDir(st.Dir); len(left) != 1 || left[0].Name() != "sess-1.json" {
		t.Errorf("files = %v, want sess-1.json alone", left)
	}
}

// A run that reads Copilot's events before they have the turn's end, as the
// one its SessionEnd hook starts can, waits a little for it.
func TestProcessAwaitsCopilotReply(t *testing.T) {
	replyPoll = 10 * time.Millisecond
	t.Cleanup(func() { replyPoll = 250 * time.Millisecond })
	state := t.TempDir()
	logPath := filepath.Join(state, "events.jsonl")
	transcript := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user.message","data":{"content":"fix it"}}`+"\n"+
		`{"type":"assistant.message","data":{"content":"Fixed."}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopped := t0.Add(time.Minute)
	record := func(at time.Time, payload string) events.Record {
		return events.Record{LoggedAt: at.Format(time.RFC3339), Agent: "copilot", Event: json.RawMessage(payload)}
	}
	writeLog(t, logPath, []events.Record{
		record(t0, `{"hook_event_name":"UserPromptSubmit","session_id":"s","timestamp":"`+t0.Format(time.RFC3339Nano)+`","prompt":"fix it"}`),
		record(stopped, `{"hook_event_name":"Stop","session_id":"s","timestamp":"`+stopped.Format(time.RFC3339Nano)+`","transcript_path":"`+transcript+`"}`),
		record(stopped, `{"hook_event_name":"SessionEnd","session_id":"s","timestamp":"`+stopped.Format(time.RFC3339Nano)+`"}`),
	})
	go func() {
		time.Sleep(50 * time.Millisecond)
		f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return
		}
		fmt.Fprintf(f, `{"type":"hook.start","data":{"hookType":"agentStop","input":{"sessionId":"s","timestamp":%d}}}`+"\n", stopped.UnixMilli())
		f.Close()
	}()
	res, err := Process(ProcessOptions{StateDir: state, LogPath: logPath, Now: stopped.Add(time.Second)})
	if err != nil || len(res.Sessions) != 1 || len(res.Sessions[0].Turns) != 1 {
		t.Fatalf("got %+v, %v", res, err)
	}
	if turn := res.Sessions[0].Turns[0]; turn.Response != "Fixed." || turn.ReplyKey != "" {
		t.Errorf("turn = %+v", turn)
	}
}

// A session is stored before it is sent: the run may be killed right after, and a worktree
// removed before the next.
func TestProcessSavesBeforeSending(t *testing.T) {
	dir := t.TempDir()
	st := Store{Dir: filepath.Join(dir, "sessions")}
	if err := st.Save(&Session{ID: "s", Agent: "claude-code", Root: "/w", StartedAt: t0, EndedAt: t0}); err != nil {
		t.Fatal(err)
	}
	want := Worktree{CommonDir: "/c", Slug: "h/app", Prompts: true}
	stored := map[string]Worktree{}
	_, err := Process(ProcessOptions{StateDir: dir, LogPath: filepath.Join(dir, "events.jsonl"), Now: t0,
		Options: Options{Worktree: func(string) (Worktree, bool) { return want, true }},
		AfterAttribute: func([]*Session) error {
			sessions, _, err := (&Store{Dir: st.Dir}).List()
			if len(sessions) == 1 {
				stored = sessions[0].Worktrees
			}
			return err
		}})
	if err != nil || stored["/w"] != want {
		t.Errorf("stored %+v when sending (%v), want %+v", stored, err, want)
	}
}

func TestProcessSendsNothingItCouldNotSave(t *testing.T) {
	dir := t.TempDir()
	st := Store{Dir: filepath.Join(dir, "sessions")}
	if err := st.Save(&Session{ID: "s", Agent: "claude-code", Root: "/w", StartedAt: t0, EndedAt: t0}); err != nil {
		t.Fatal(err)
	}
	sent := false
	_, err := Process(ProcessOptions{StateDir: dir, LogPath: filepath.Join(dir, "events.jsonl"), Now: t0,
		Options: Options{Worktree: func(string) (Worktree, bool) {
			os.RemoveAll(st.Dir) // from here on, a file is in the way of the directory
			return Worktree{CommonDir: "/c"}, os.WriteFile(st.Dir, nil, 0o600) == nil
		}},
		AfterAttribute: func([]*Session) error { sent = true; return nil }})
	if err == nil || sent {
		t.Errorf("sent: %v, error: %v", sent, err)
	}
}
