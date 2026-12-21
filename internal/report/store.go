package report

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/fslock"
)

// Retention is how long a session is kept after its last activity.
const Retention = 30 * 24 * time.Hour

// SessionFormat is the version of the session file format this binary writes
// and reads. Binaries of different versions share a repository's state (every
// worktree does, and each may have its own swarmia-cli), so bump it when an
// older binary would lose or misread something in a new session file: older
// binaries then leave such sessions, and their events, alone. A field that
// an older binary can drop at little cost, such as LastBatch, Failed or
// ShellUnrecordedRecent, needs no bump, so older binaries keep folding the
// session.
const SessionFormat = 7 // 2: tools carry status and exit_code; 3: edits, commits and AI lines carry their worktree; 4: prompts become turns, with their end and the agent's reply; 5: sessions can be partial; 6: usage records the session start it skips lines before; 7: sessions carry their wrapper

// Store keeps one JSON file per session under Dir. Files are owner-only: they
// hold prompts and the agent's code.
type Store struct {
	Dir string
	// checksums tracks the bytes read or saved during a locked Process run.
	checksums map[string][sha256.Size]byte
	// setAside lists the unparseable session files List found or moved aside.
	setAside []setAsideFile
	// leftInPlace holds the names, without .json, of the session files List
	// couldn't read or set aside. Their sessions' records stay in the log (see
	// foldLog).
	leftInPlace map[string]bool
}

// setAsideFile is a session file List couldn't parse, renamed to
// <name>.corrupt (or <name>.<n>.corrupt) and kept for a person to look at
// until Retention has passed.
type setAsideFile struct {
	path    string
	name    string // the session file's name without .json
	modTime time.Time
}

const corruptSuffix = ".corrupt"

func (st *Store) path(id string) string {
	return filepath.Join(st.Dir, safeFileName(id)+".json")
}

// List loads every stored session, newest first. Files it can't read are
// skipped (see leftInPlace), and files it can't parse are set aside (see
// setAside). Sessions stored by a newer swarmia-cli, in a format this one
// doesn't know, aren't loaded but listed in newer by id, to be left alone.
func (st *Store) List() (sessions []*Session, newer map[string]bool, err error) {
	st.checksums = make(map[string][sha256.Size]byte)
	st.setAside = nil
	st.leftInPlace = map[string]bool{}
	entries, err := os.ReadDir(st.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	m := map[string]*Session{}
	newer = map[string]bool{}
	for _, e := range entries {
		path := filepath.Join(st.Dir, e.Name())
		if strings.HasSuffix(e.Name(), corruptSuffix) {
			if info, err := e.Info(); err == nil {
				name, _, _ := strings.Cut(e.Name(), ".")
				st.setAside = append(st.setAside, setAsideFile{path, name, info.ModTime()})
			}
			continue
		}
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			errlog.Error("session_file_unreadable", "", err)
			st.leftInPlace[strings.TrimSuffix(e.Name(), ".json")] = true
			continue
		}
		var s Session
		if json.Unmarshal(data, &s) != nil || s.ID == "" {
			var head struct {
				Format int    `json:"format"`
				ID     string `json:"id"`
			}
			if json.Unmarshal(data, &head) == nil && head.ID != "" && head.Format > SessionFormat {
				newer[head.ID] = true // a newer format may not decode as this one
				continue
			}
			st.moveAside(path)
			continue
		}
		if s.Format > SessionFormat {
			newer[s.ID] = true
			continue
		}
		st.checksums[path] = sha256.Sum256(data)
		if len(s.Prompts) > 0 { // format 3 and earlier: prompts, which are turns
			s.Turns, s.Prompts = append(s.Prompts, s.Turns...), nil
		}
		s.Turns = slices.DeleteFunc(s.Turns, func(t Turn) bool {
			return agent.IsSuggestionPrompt(s.Agent, s.TranscriptPath, t.Text)
		})
		m[s.ID] = &s
	}
	return sortedSessions(m), newer, nil
}

// moveAside renames an unparseable session file to the first free
// <name>.corrupt or <name>.<n>.corrupt, or else leaves it in place. Process
// holds its lock, so no other run takes the same name.
func (st *Store) moveAside(path string) {
	name := strings.TrimSuffix(filepath.Base(path), ".json")
	if info, err := os.Lstat(path); err == nil {
		for n := 1; n <= 100; n++ {
			to := filepath.Join(st.Dir, name+corruptSuffix)
			if n > 1 {
				to = filepath.Join(st.Dir, fmt.Sprintf("%s.%d%s", name, n, corruptSuffix))
			}
			if _, err := os.Lstat(to); !errors.Is(err, os.ErrNotExist) {
				continue
			}
			if os.Rename(path, to) == nil {
				errlog.Error("session_file_set_aside", "", fmt.Errorf("%s couldn't be parsed; moved it to %s", path, to))
				st.setAside = append(st.setAside, setAsideFile{to, name, info.ModTime()})
				return
			}
			break
		}
	}
	errlog.Error("session_file_corrupt", "", fmt.Errorf("%s couldn't be parsed or set aside", path))
	st.leftInPlace[name] = true
}

// markPartial marks the sessions whose earlier file was set aside: they hold
// only the events folded since, and would replace the whole session on the
// server. The mark is stored with the session, so it outlives the set-aside
// file.
func (st *Store) markPartial(byID map[string]*Session) {
	names := map[string]bool{}
	for _, f := range st.setAside {
		names[f.name] = true
	}
	for id, s := range byID {
		if names[safeFileName(id)] {
			s.Partial = true
		}
	}
}

// Save writes sessions atomically (temp file + rename), in SessionFormat.
// An unchanged file is reused only if it already has mode 0600.
func (st *Store) Save(sessions ...*Session) error {
	if err := os.MkdirAll(st.Dir, 0o700); err != nil {
		return err
	}
	if st.checksums == nil {
		st.checksums = make(map[string][sha256.Size]byte)
	}
	for _, s := range sessions {
		s.Format = SessionFormat
		data, err := json.Marshal(s)
		if err != nil {
			return err
		}
		path := st.path(s.ID)
		checksum := sha256.Sum256(data)
		if saved, ok := st.checksums[path]; ok && saved == checksum {
			if info, err := os.Lstat(path); err == nil && info.Mode() == 0o600 {
				continue
			}
		}
		tmp, err := os.CreateTemp(st.Dir, ".tmp-*")
		if err != nil {
			return err
		}
		_, werr := tmp.Write(data)
		cerr := tmp.Close()
		if err := errors.Join(werr, cerr); err != nil {
			os.Remove(tmp.Name())
			return err
		}
		if err := os.Rename(tmp.Name(), path); err != nil {
			return err
		}
		st.checksums[path] = checksum
	}
	return nil
}

// isEmptyCodexSession recognizes what remains after dropping a suggestion
// prompt. Keep live sessions in case later hooks report developer activity.
func (s *Session) isEmptyCodexSession() bool {
	return s.Agent == agent.Codex.Name && s.Ended && s.TranscriptPath == "" &&
		len(s.Turns) == 0 && len(s.Tools) == 0 && len(s.Edits) == 0 && s.Usage == nil
}

// Prune removes finished, empty Codex sessions without a transcript and
// sessions whose last event is older than Retention. A recently resumed
// session may go on, so retention uses EndedAt. Events received after
// deletion would make a new session that the server takes for the whole of it.
// A session marked FailedFold is kept: its newer events wait in the log.
func (st *Store) Prune(sessions []*Session, now time.Time) ([]*Session, int) {
	var kept []*Session
	pruned := 0
	for _, s := range sessions {
		if slices.Contains(s.Failed, FailedFold) {
			kept = append(kept, s)
			continue
		}
		emptyCodex := s.isEmptyCodexSession()
		if emptyCodex || now.Sub(s.EndedAt) > Retention {
			path := st.path(s.ID)
			err := os.Remove(path)
			if err == nil || errors.Is(err, os.ErrNotExist) {
				delete(st.checksums, path)
			}
			if err == nil {
				pruned++
				continue
			}
			if emptyCodex && errors.Is(err, os.ErrNotExist) {
				continue // foldLog skipped writing a new empty session
			}
		}
		kept = append(kept, s)
	}
	return kept, pruned
}

// removeSetAside removes set-aside files older than Retention. Call it only
// once the sessions marked partial because of them are saved.
func (st *Store) removeSetAside(now time.Time) {
	st.setAside = slices.DeleteFunc(st.setAside, func(f setAsideFile) bool {
		return now.Sub(f.modTime) > Retention && os.Remove(f.path) == nil
	})
}

// ProcessOptions configures Process.
type ProcessOptions struct {
	Options
	LogPath  string // the raw event log to fold in
	StateDir string // where sessions/ and the process lock live
	// Wait makes Process wait for a concurrent run to finish; otherwise it
	// returns ErrBusy at once (what background runs want).
	Wait bool
	Now  time.Time
	// AfterAttribute, if set, runs on the up-to-date sessions while the lock
	// is still held, before they are saved — delivery hooks in here.
	AfterAttribute func([]*Session) error
	// Locked, if set, runs as soon as the run holds the lock.
	Locked func()
	// Done, if set, runs before the lock is released, with the run's error,
	// or ErrPanicked while a panic unwinds.
	Done func(error)
}

// ErrPanicked is what Done gets for a run that panics.
var ErrPanicked = errors.New("swarmia-cli process run panicked")

// ErrBusy means another Process run holds the lock.
var ErrBusy = errors.New("another swarmia-cli process run is in progress")

// ProcessResult summarizes a Process run.
type ProcessResult struct {
	Folded   int // records folded in from the log
	Sessions []*Session
	Pruned   int
}

// Process brings the store up to date: it folds the raw log into session files
// and empties the log, attributes sessions to commits, and prunes sessions
// past retention. Only one run at a time proceeds (see Wait).
func Process(opts ProcessOptions) (ProcessResult, error) {
	unlock, err := processLock(opts.StateDir, opts.Wait)
	if err != nil {
		return ProcessResult{}, err
	}
	returned := false
	defer func() {
		if !returned && opts.Done != nil {
			opts.Done(ErrPanicked)
		}
		unlock()
	}()
	if opts.Locked != nil {
		opts.Locked()
	}
	res, err := processLocked(opts)
	returned = true
	if opts.Done != nil {
		opts.Done(err)
	}
	return res, err
}

func processLocked(opts ProcessOptions) (ProcessResult, error) {
	var res ProcessResult
	st := Store{Dir: filepath.Join(opts.StateDir, "sessions")}
	sessions, newer, err := st.List()
	if err != nil {
		return res, err
	}
	byID := map[string]*Session{}
	for _, s := range sessions {
		s.upgrade(opts.FallbackRoot)
		byID[s.ID] = s
	}
	if res.Folded, err = foldLog(opts.LogPath, &st, byID, newer, opts.FallbackRoot, opts.Now); err != nil {
		return res, err
	}
	st.markPartial(byID) // also those foldLog didn't touch, such as one an older swarmia-cli wrote

	sessions = sortedSessions(byID)
	sessions, res.Pruned = st.Prune(sessions, opts.Now)
	UpdateUsage(sessions)
	if err := Attribute(sessions, opts.Options, opts.Now); err != nil {
		return res, err
	}
	res.Sessions = sessions
	var hookErr error
	if opts.AfterAttribute != nil {
		hookErr = opts.AfterAttribute(sessions)
	}
	saveErr := st.Save(sessions...)
	if saveErr == nil {
		st.removeSetAside(opts.Now)
	}
	return res, errors.Join(saveErr, hookErr)
}

// foldLog claims the log's contents, folds them into the sessions and saves
// the affected ones, then empties the log — all under the log's lock, so
// concurrent hook appends land either in this batch or after it. If the run
// dies between saving and truncating, the next run gets the batch again, and
// Fold skips what each saved session already has.
//
// Records a newer swarmia-cli wrote, in a format this one doesn't know, and
// records of sessions stored in a newer format (newer, by id) stay in the log,
// byte for byte, for a newer swarmia-cli to fold. So do records of sessions
// whose file List left in place, for a later run, until Retention has passed,
// and all records of a session in which a record panicked (see Fold).
func foldLog(path string, st *Store, byID map[string]*Session, newer map[string]bool, fallbackRoot string, now time.Time) (int, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()
	unlock, err := fslock.Lock(f)
	if err != nil {
		return 0, fmt.Errorf("locking %s: %w", path, err)
	}
	defer unlock()

	data, err := io.ReadAll(f)
	if err != nil {
		return 0, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return 0, nil
	}
	type logLine struct {
		line  []byte
		id    string // its session's
		leave bool   // for a newer swarmia-cli or a later run to fold
	}
	var all []logLine
	var recs []events.Record
	touched := map[string]bool{}
	own := map[string][][]byte{} // each session's lines, in order
	expired, torn := 0, 0
	for line := range bytes.Lines(data) {
		rec, ok := events.Parse(line)
		if !ok {
			if len(bytes.TrimSpace(line)) > 0 {
				torn++ // a torn write
			}
			continue
		}
		var p struct {
			SessionID string `json:"session_id"`
		}
		json.Unmarshal(rec.Event, &p)
		leave := rec.Newer() || newer[p.SessionID]
		if !leave && st.leftInPlace[safeFileName(p.SessionID)] {
			if at, err := time.Parse(time.RFC3339, rec.LoggedAt); err == nil && now.Sub(at) > Retention {
				expired++
				continue // its session would have been pruned by now
			}
			leave = true
		}
		all = append(all, logLine{line, p.SessionID, leave})
		own[p.SessionID] = append(own[p.SessionID], line)
		if leave {
			continue
		}
		recs = append(recs, rec)
		if p.SessionID != "" {
			touched[p.SessionID] = true
		}
	}
	if len(recs) == 0 && expired == 0 {
		return 0, nil // nothing this version can fold; leave the log as it is
	}
	// A session's LastRecord marks a replay only if its lines in the log start
	// with its lines from the batch it came from. A rewrite of the log keeps
	// them in order. A copy of it elsewhere is an event logged twice.
	for id := range touched {
		if s, ok := byID[id]; ok && s.LastRecord != "" && !startsWithBatch(own[id], s.LastBatch) {
			s.LastRecord = ""
		}
	}
	failed := Fold(byID, recs, fallbackRoot)
	for id := range touched {
		if s, ok := byID[id]; ok && !failed[id] {
			s.LastBatch = batchID(own[id])
		}
	}
	st.markPartial(byID)
	var kept []byte
	folded := 0
	for _, l := range all {
		if !l.leave && !failed[l.id] {
			folded++
			continue
		}
		kept = append(kept, l.line...)
		if !bytes.HasSuffix(l.line, []byte("\n")) {
			kept = append(kept, '\n')
		}
	}
	var changed []*Session
	for id := range touched {
		if s, ok := byID[id]; ok && !s.isEmptyCodexSession() {
			changed = append(changed, s)
		}
	}
	if err := st.Save(changed...); err != nil {
		return 0, err // the log is left intact; the next run retries
	}
	if err := f.Truncate(0); err != nil {
		return 0, err
	}
	if len(kept) > 0 {
		if _, err := f.WriteAt(kept, 0); err != nil {
			return 0, err
		}
	}
	if expired > 0 {
		errlog.Error("events_expired", "", fmt.Errorf("dropped %d record(s) of %s older than retention whose session files are unreadable", expired, path))
	}
	if torn > 0 {
		errlog.Error("events_unparseable", "", fmt.Errorf("dropped %d line(s) of %s that couldn't be parsed", torn, path))
	}
	return folded, nil
}

func batchID(lines [][]byte) string {
	h := sha256.New()
	n := 0
	for _, l := range lines {
		h.Write(l)
		n += len(l)
		if !bytes.HasSuffix(l, []byte("\n")) {
			h.Write([]byte("\n"))
			n++
		}
	}
	return fmt.Sprintf("%d:%x", n, h.Sum(nil))
}

func startsWithBatch(lines [][]byte, batch string) bool {
	size, _, _ := strings.Cut(batch, ":")
	n, err := strconv.Atoi(size)
	if err != nil {
		return false
	}
	total := 0
	for k, l := range lines {
		if total == n {
			return batchID(lines[:k]) == batch
		}
		total += len(l)
		if !bytes.HasSuffix(l, []byte("\n")) {
			total++
		}
	}
	return total == n && batchID(lines) == batch
}

func processLock(stateDir string, wait bool) (func(), error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "process.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if wait {
		unlock, err := fslock.Lock(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		return func() { unlock(); f.Close() }, nil
	}
	unlock, ok, err := fslock.TryLock(f)
	if err != nil || !ok {
		f.Close()
		if err == nil {
			err = ErrBusy
		}
		return nil, err
	}
	return func() { unlock(); f.Close() }, nil
}

// safeFileName keeps a session id usable as a file name.
func safeFileName(id string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, id)
}
