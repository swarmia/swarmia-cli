// Package snapshot captures what a shell command run by an agent changed in the
// working tree. Before the command it records the dirty files (copying their
// content into a small content-addressed store); afterwards it diffs every file
// that changed and keeps only the lines the command authored.
//
// It runs inside agent hooks, so it is built to be cheap: one `git config` and
// one `git status` per snapshot, and file contents are only re-read when size
// or mtime changed since the previous snapshot of that worktree. A command may
// be snapshotted in several worktrees (see Scope), in parallel; each side of a
// command gets at most Budget, so it delays the agent by that much at worst.
package snapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/fslock"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
)

// Budget is the most time Take or Changes may spend; past it they give up
// with ErrBudget and the command's changes go unrecorded.
const Budget = 500 * time.Millisecond

// ErrBudget means a snapshot ran out of its Budget.
var ErrBudget = errors.New("snapshot exceeded its time budget")

// ErrUnknownSource means the command left a git operation stopped part way
// without saying which commit it is applying, so the worktree holds content
// from an unknown commit that must not be credited to the command.
var ErrUnknownSource = errors.New("git operation in progress with no known source commit")

// errMissingBlob means a file's content from before the command couldn't be read
// or stored, or is gone from the store, or a version of it in git is missing from
// a partial clone, so what the command authored in that file is unknown.
var errMissingBlob = errors.New("a file's content from before the command is missing")

// maxFileSize skips files too large to be hand-written source (bundles,
// fixtures, lockfiles of huge projects); they're never diffed.
const maxFileSize = 1 << 20

// Snapshot is the working tree's state before a command: HEAD plus every dirty
// file (modified, added, untracked or deleted, relative to HEAD). Busy says a
// git operation was already stopped part way (see gitrepo.Operation), and Stash
// is the latest stash entry.
type Snapshot struct {
	Head  string           `json:"head"`
	Files map[string]Entry `json:"files"`
	Busy  bool             `json:"busy,omitempty"`
	Stash string           `json:"stash,omitempty"`
}

// Entry is one dirty file. Blob names its content in the store, which lacks it if
// it couldn't be stored. It is empty for a deleted file, for one that couldn't be
// read, and for one that is never diffed (Skipped: too large, not a regular file
// or binary). Binary says it was the latter, so an unchanged one isn't read again.
type Entry struct {
	Size    int64  `json:"size"`
	MtimeNs int64  `json:"mtime_ns"`
	Blob    string `json:"blob,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
	Skipped bool   `json:"skipped,omitempty"`
	Binary  bool   `json:"binary,omitempty"`
}

// Change is what a command authored in one file.
type Change struct {
	Path  string
	Hunks []attribution.Hunk
}

// Store keeps pending snapshots and file contents under Dir.
type Store struct {
	Dir string
}

// pendingPath is where a command's Pending waits. The ".repos" suffix keeps
// older binaries, which kept one Snapshot there, from reading it.
func (s Store) pendingPath(id string) string {
	return filepath.Join(s.Dir, "pending", safeName(id)+pendingSuffix)
}

// claimedPath is where Load moves a command's Pending, so that only one hook
// finds its changes.
func (s Store) claimedPath(id string) string {
	return filepath.Join(s.Dir, "pending", safeName(id)+claimedSuffix)
}

const (
	pendingSuffix = ".repos.json"
	claimedSuffix = ".claimed.json"
)

func (s Store) blobPath(sum string) string { return filepath.Join(s.Dir, "blobs", sum) }

// lastPath keeps a worktree's latest snapshot, whose blobs the next one
// reuses.
func (s Store) lastPath(root string) string {
	return filepath.Join(s.Dir, "last", rootKey(root)+".json")
}

// rootKey names a worktree's files in the store.
func rootKey(root string) string {
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:8])
}

// Take snapshots the worktree's dirty files. If it runs out of time, it still
// keeps what it stored as the worktree's latest, so the next one gets further;
// errStalled says it got nowhere.
func (s Store) Take(ctx context.Context, repo gitrepo.Repo) (Snapshot, error) {
	st, err := repo.ReadState()
	if err != nil {
		return Snapshot{}, err
	}
	dirty, err := dirtyPaths(ctx, repo.Root)
	if errors.Is(err, ErrBudget) {
		return Snapshot{}, errStalled
	}
	if err != nil {
		return Snapshot{}, err
	}
	last := s.readLast(repo.Root)
	_, busy := repo.InProgress()
	snap := Snapshot{Head: st.Head, Files: map[string]Entry{}, Busy: busy, Stash: repo.Stash()}
	read := false
	for i, path := range dirty {
		if ctx.Err() != nil {
			for _, path := range dirty[i:] {
				if e, ok := last[path]; ok {
					snap.Files[path] = e
				}
			}
			s.writeLast(repo.Root, snap.Files)
			if !read {
				return Snapshot{}, errStalled // the next one would stop at the same file
			}
			return Snapshot{}, ErrBudget
		}
		e, fresh := s.entry(repo.Root, path, last[path])
		snap.Files[path] = e
		read = read || fresh
	}
	s.writeLast(repo.Root, snap.Files)
	return snap, nil
}

// entry stats a dirty file and stores its content, reusing the previous
// snapshot's blob when size and mtime are unchanged. Binary files are never
// diffed, so their content isn't stored. read says it read the file's content,
// which the next snapshot needn't do again unless the file changes.
func (s Store) entry(root, path string, prev Entry) (e Entry, read bool) {
	fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(path)))
	if err != nil {
		return Entry{Deleted: true}, false
	}
	e = Entry{Size: fi.Size(), MtimeNs: fi.ModTime().UnixNano()}
	if !fi.Mode().IsRegular() || fi.Size() > maxFileSize {
		e.Skipped = true
		return e, false
	}
	unchanged := prev.Size == e.Size && prev.MtimeNs == e.MtimeNs
	if unchanged && prev.Binary {
		e.Skipped, e.Binary = true, true
		return e, false
	}
	if unchanged && prev.Blob != "" {
		if _, err := os.Stat(s.blobPath(prev.Blob)); err == nil {
			e.Blob = prev.Blob
			return e, false
		}
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
	if err != nil {
		return e, false
	}
	if isBinary(data) {
		e.Skipped, e.Binary = true, true
		return e, true
	}
	e.Blob = blobName(data)
	blob := s.blobPath(e.Blob)
	fi, err = os.Stat(blob)
	if now := time.Now(); err == nil && now.Sub(fi.ModTime()) > blobGrace/2 {
		err = os.Chtimes(blob, now, now) // in use again: keep Prune off it until the snapshot is saved
	}
	if err != nil {
		_ = writeAtomic(blob, data) // if it fails, Changes finds the content missing
	}
	return e, true
}

// blobName is the name of a blob with the given content.
func blobName(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// isBinary reports whether a file's content is binary: it has a NUL byte.
func isBinary(data []byte) bool { return bytes.IndexByte(data, 0) >= 0 }

// Pending is what was snapshotted before a command: a Snapshot per worktree,
// by root.
type Pending map[string]Snapshot

// Save stores what was snapshotted until the command identified by id
// finishes.
func (s Store) Save(id string, p Pending) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return writeAtomic(s.pendingPath(id), data)
}

// Load retrieves what was saved for id, and claims it: another Load for id,
// from a second copy of the hook, finds nothing. Until Discard, the claimed
// copy keeps Prune off the blobs it refers to. One it can't use, it removes.
func (s Store) Load(id string) (Pending, bool) {
	claimed := s.claimedPath(id)
	if os.Rename(s.pendingPath(id), claimed) != nil {
		return nil, false
	}
	var p Pending
	if data, err := os.ReadFile(claimed); err != nil || json.Unmarshal(data, &p) != nil {
		os.Remove(claimed)
		return nil, false
	}
	return p, true
}

// Discard removes what Load claimed for id, once its command's changes are
// found. Only the caller whose Load succeeded may call it.
func (s Store) Discard(id string) { os.Remove(s.claimedPath(id)) }

// Unclaim gives back what Load claimed for id, for another Load to find: its
// command's changes were found but couldn't be logged. Only the caller whose
// Load succeeded may call it.
func (s Store) Unclaim(id string) { os.Rename(s.claimedPath(id), s.pendingPath(id)) }

// Changes diffs the worktree against the snapshot taken before a command and
// returns the lines the command authored in each file. Files the command
// deleted contribute nothing; lines it only reformatted or restored from git
// are excluded (see attribution.AuthoredOnly). Restored from git includes the
// commits a stopped rebase, cherry-pick, revert or merge is applying, their
// conflict markers, and a stash entry the command popped. If the command left
// such an operation stopped without saying which commit it applies, nothing
// is recorded (ErrUnknownSource): a gap beats crediting someone else's lines.
// A file whose content from before the command is missing is left out, and the
// other files' changes come with errMissingBlob; any other error comes alone.
// If git status runs out of time, the error is errStalled.
func (s Store) Changes(ctx context.Context, repo gitrepo.Repo, pre Snapshot) ([]Change, error) {
	st, err := repo.ReadState()
	if err != nil {
		return nil, err
	}
	op, busy := repo.InProgress()
	if busy && len(op.Sources) == 0 && (!pre.Busy || st.Head != pre.Head) {
		return nil, ErrUnknownSource
	}
	sources := op.Sources
	if pre.Stash != "" && repo.Stash() != pre.Stash {
		sources = append(sources, pre.Stash, pre.Stash+"^3") // popped or dropped; ^3 holds untracked files
	}
	dirty, err := dirtyPaths(ctx, repo.Root)
	if errors.Is(err, ErrBudget) {
		return nil, errStalled
	}
	if err != nil {
		return nil, err
	}
	candidates := map[string]bool{}
	for path := range pre.Files {
		candidates[path] = true
	}
	for _, path := range dirty {
		candidates[path] = true
	}

	var changes []Change
	var missing error
	for _, path := range sortedKeys(candidates) {
		if ctx.Err() != nil {
			return nil, ErrBudget
		}
		full := filepath.Join(repo.Root, filepath.FromSlash(path))
		fi, err := os.Lstat(full)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxFileSize {
			continue // deleted, not a file, or too large
		}
		prev, wasDirty := pre.Files[path]
		if prev.Skipped {
			continue
		}
		if wasDirty && !prev.Deleted && prev.Size == fi.Size() && prev.MtimeNs == fi.ModTime().UnixNano() {
			continue // untouched by the command
		}
		data, err := os.ReadFile(full)
		if err != nil || isBinary(data) {
			continue // unreadable or binary
		}
		after := string(data)

		preHead, err := gitShow(ctx, repo.Root, pre.Head, path)
		if errors.Is(err, errMissingBlob) {
			missing = err
			continue
		}
		if err != nil {
			return nil, err
		}
		before := preHead
		if wasDirty {
			before = ""
			if !prev.Deleted {
				blob, err := os.ReadFile(s.blobPath(prev.Blob))
				if err != nil || prev.Blob == "" {
					if prev.Blob != blobName(data) && after != preHead { // else it authored nothing
						missing = errMissingBlob
					}
					continue
				}
				before = string(blob)
			}
		}
		if before == after || isBinary([]byte(before)) || prev.Deleted && isBinary([]byte(preHead)) {
			continue
		}
		refs := []string{before, preHead}
		revs := sources
		if st.Head != pre.Head {
			revs = append([]string{st.Head}, revs...)
		}
		lacking := false
		for _, rev := range revs {
			content, err := gitShow(ctx, repo.Root, rev, path)
			if errors.Is(err, errMissingBlob) {
				missing, lacking = err, true
				break
			}
			if err != nil {
				return nil, err
			}
			refs = append(refs, content)
		}
		if lacking {
			continue
		}
		if busy {
			refs = append(refs, conflictMarkers(after))
		}
		hunks := attribution.AuthoredOnly(attribution.DiffHunks(before, after), after, refs...)
		if len(hunks) > 0 {
			changes = append(changes, Change{Path: path, Hunks: hunks})
		}
	}
	return changes, missing
}

// conflictMarkers returns the lines of content that are git's conflict
// markers, as a reference version: the command didn't write them, git did.
func conflictMarkers(content string) string {
	var out []string
	for _, l := range strings.Split(content, "\n") {
		for _, m := range []string{"<<<<<<<", "|||||||", "=======", ">>>>>>>"} {
			if rest, ok := strings.CutPrefix(l, m); ok && (rest == "" || rest[0] == ' ') {
				out = append(out, l)
			}
		}
	}
	return strings.Join(out, "\n")
}

// gitShow returns a file's content at rev: "" if it isn't there. It fails when
// it runs out of the budget, or with errMissingBlob when a partial clone lacks
// the content, since an empty base for a file that does exist would credit the
// command with all of it.
func gitShow(ctx context.Context, root, rev, path string) (string, error) {
	if rev == "" {
		return "", nil
	}
	out, err := gitCommand(ctx, root, "show", rev+":"+path).Output()
	if ctx.Err() != nil {
		return "", ErrBudget
	}
	if err == nil {
		return string(out), nil
	}
	// A new file is the common case, so its message saves a process.
	var exit *exec.ExitError
	if errors.As(err, &exit) && (bytes.Contains(exit.Stderr, []byte("does not exist in")) ||
		bytes.Contains(exit.Stderr, []byte("exists on disk, but not in"))) {
		return "", nil
	}
	exists := gitCommand(ctx, root, "rev-parse", "-q", "--verify", rev+":"+path).Run() == nil
	if ctx.Err() != nil {
		return "", ErrBudget
	}
	if exists {
		return "", errMissingBlob
	}
	return "", nil
}

const (
	// blobGrace is how long a blob is kept that no snapshot refers to. A hook
	// stores blobs before the snapshot that refers to them, so it has to be
	// longer than a hook takes.
	blobGrace = 10 * time.Minute
	// pruneSettle is how long Prune waits before it deletes blobs: long enough
	// for hooks already running, which get at most Budget, to finish.
	pruneSettle = 3 * time.Second
)

// Prune removes snapshots of commands that never reported back (the agent was
// interrupted), the latest snapshots of worktrees and the working sets of
// sessions that nothing has used for a while, counts of slow worktrees that
// Before no longer skips, Copilot's receipts of logged events (see
// claimCopilotEvent in cmd) after a day, and the blobs no remaining snapshot
// refers to. A file that changes between commands leaves a blob behind each
// time, so those go soon.
//
// It reads every snapshot and may wait for pruneSettle, so it is for background
// runs, not for hooks. It does nothing while another run prunes.
func (s Store) Prune(now time.Time) error {
	return s.prune(now, func() { time.Sleep(pruneSettle) })
}

func (s Store) prune(now time.Time, settle func()) error {
	// Without a lock file, as on a full disk, it prunes all the same: that frees space.
	if f, err := os.OpenFile(filepath.Join(s.Dir, "prune.lock"), os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		defer f.Close()
		unlock, ok, err := fslock.TryLock(f)
		if err == nil && !ok {
			return nil
		}
		if ok {
			defer unlock()
		}
	}
	week := now.Add(-7 * 24 * time.Hour)
	removeOlderThan(filepath.Join(s.Dir, "pending"), now.Add(-24*time.Hour))
	removeOlderThan(filepath.Join(s.Dir, "copilot-receipts"), now.Add(-24*time.Hour))
	removeOlderThan(filepath.Join(s.Dir, "last"), week)
	removeOlderThan(filepath.Join(s.Dir, "sessions"), week)
	removeOlderThan(filepath.Join(s.Dir, "slow"), now.Add(-maxSkip-slowWithin)) // past any inARow
	os.Remove(filepath.Join(s.Dir, "last.json"))                                // where older binaries kept the one worktree's

	inUse, err := s.blobsInUse()
	if err != nil {
		return err
	}
	cutoff := now.Add(-blobGrace)
	isUnused := func(path string) bool {
		if inUse[filepath.Base(path)] {
			return false
		}
		fi, err := os.Stat(path)
		return err == nil && fi.ModTime().Before(cutoff)
	}
	dir := filepath.Join(s.Dir, "blobs")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var unused []string
	for _, de := range entries {
		if path := filepath.Join(dir, de.Name()); isUnused(path) {
			unused = append(unused, path)
		}
	}
	if len(unused) == 0 {
		return nil
	}
	// A hook running now may use one of these without any file saying so: it
	// took the name from a snapshot that was replaced since, and hasn't saved its
	// own. Once it's done, its snapshot refers to the blob.
	settle()
	if inUse, err = s.blobsInUse(); err != nil {
		return err
	}
	var failed error // the last one: they likely all fail for the same reason
	for _, path := range unused {
		if isUnused(path) { // not if it was stored again since: entry made it look new
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				failed = err
			}
		}
	}
	return failed
}

// blobsInUse is the blobs that a worktree's latest snapshot or a command still
// running refers to. A latest snapshot that can't be read is left out: the next
// one stores its files again. So is a pending one that doesn't parse, as Load
// can't use it either. But one that exists and can't be read now may be
// readable when its command ends, so that is an error.
func (s Store) blobsInUse() (map[string]bool, error) {
	inUse := map[string]bool{}
	add := func(files map[string]Entry) {
		for _, e := range files {
			inUse[e.Blob] = true
		}
	}
	dir := filepath.Join(s.Dir, "last")
	entries, _ := os.ReadDir(dir)
	for _, de := range entries {
		var last map[string]Entry
		if data, err := os.ReadFile(filepath.Join(dir, de.Name())); err == nil && json.Unmarshal(data, &last) == nil {
			add(last)
		}
	}
	dir = filepath.Join(s.Dir, "pending")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, de := range entries {
		data, err := readPending(dir, de.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue // its command ended
		}
		if err != nil {
			return nil, err
		}
		var p Pending
		if json.Unmarshal(data, &p) == nil {
			for _, snap := range p {
				add(snap.Files)
			}
		}
	}
	return inUse, nil
}

// readPending reads a file listed in dir. A command's Pending that is gone may
// have been claimed by Load since it was listed, under a name the listing lacks.
func readPending(dir, name string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if base, ok := strings.CutSuffix(name, pendingSuffix); ok && errors.Is(err, os.ErrNotExist) {
		return os.ReadFile(filepath.Join(dir, base+claimedSuffix))
	}
	return data, err
}

func removeOlderThan(dir string, cutoff time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, de := range entries {
		if fi, err := de.Info(); err == nil && fi.ModTime().Before(cutoff) {
			os.Remove(filepath.Join(dir, de.Name()))
		}
	}
}

// dirtyPaths lists files that differ from HEAD (including untracked ones, but
// not ignored ones), relative to the worktree root. --no-optional-locks keeps
// git status from refreshing the index, which takes index.lock: a git command
// the agent runs at the same time (parallel tool calls) would fail on it.
// --ignore-submodules=all also keeps git from running in submodules, whose own
// config configOverrides doesn't see.
func dirtyPaths(ctx context.Context, root string) ([]string, error) {
	opts, err := configOverrides(ctx, root)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ErrBudget
		}
		return nil, err
	}
	out, err := gitCommand(ctx, root, append(opts, "--no-optional-locks", "status", "--porcelain=v1", "-z",
		"--untracked-files=all", "--no-renames", "--ignore-submodules=all")...).Output()
	if ctx.Err() != nil {
		return nil, ErrBudget
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, rec := range strings.Split(string(out), "\x00") {
		if len(rec) > 3 {
			paths = append(paths, rec[3:])
		}
	}
	return paths, nil
}

// Before skips a worktree once slowStrikes snapshots in a row there ran out of
// time without getting anywhere (errStalled): each within slowWithin of the
// one before, or of the end of the skip it started, and none alongside another
// (see countSlow). The next would likely stop at the same point, adding the
// whole Budget to every command for nothing. One such snapshot isn't enough: a
// cold file cache or a busy machine can slow a single git status down.
//
// The first skip lasts firstSkip. One that gets nowhere right after a skip
// starts another, twice as long, up to maxSkip (see skipFor): a burst of load
// costs a minute, and a worktree that stays slow one snapshot every maxSkip. A
// change to the worktree's index ends a skip sooner: the agent's own git
// status refreshes a stale index, the usual cause, and git add or a checkout
// change what status has to look at.
const (
	slowStrikes = 2
	slowWithin  = 10 * time.Minute
	firstSkip   = time.Minute
	maxSkip     = 10 * time.Minute
)

// skipFor is how long Before skips a worktree after strikes snapshots in a row
// there got nowhere: not at all before slowStrikes, then firstSkip, doubling
// with each strike after it, up to maxSkip.
func skipFor(strikes int) time.Duration {
	if strikes < slowStrikes {
		return 0
	}
	d := firstSkip
	for range strikes - slowStrikes {
		if d *= 2; d >= maxSkip {
			return maxSkip
		}
	}
	return d
}

// errStalled is the error of a snapshot that ran out of time without getting
// anywhere: git status didn't finish, or no file was read.
var errStalled = fmt.Errorf("got nowhere: %w", ErrBudget)

// errSkipped is Before's error for a worktree it skipped (see slowStrikes).
var errSkipped = fmt.Errorf("skipped: recent snapshots there got nowhere: %w", ErrBudget)

// OnlySkipped reports whether err, from Before, is only worktrees it skipped
// (see slowStrikes), not ones it ran out of time or failed in.
func OnlySkipped(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok { // errors.Join never holds none
		for _, e := range joined.Unwrap() {
			if !OnlySkipped(e) {
				return false
			}
		}
		return true
	}
	return err == errSkipped
}

// slow counts the snapshots in a row of a worktree that got nowhere with its
// index as it is: when the latest was, and the index's stamp from before it
// started.
type slow struct {
	At      time.Time `json:"at"`
	Index   stamp     `json:"index"`
	Strikes int       `json:"strikes"`
}

// stamp is a file's size, mtime and, where there is one, ID (see fileID);
// zero if it doesn't exist.
type stamp struct {
	Size    int64  `json:"size"`
	MtimeNs int64  `json:"mtime_ns"`
	ID      uint64 `json:"id,omitempty"`
}

// indexStamp is the stamp of the worktree's index, which git rewrites
// whenever it changes.
func indexStamp(repo gitrepo.Repo) stamp {
	fi, err := os.Stat(filepath.Join(repo.GitDir, "index"))
	if err != nil {
		return stamp{}
	}
	return stamp{Size: fi.Size(), MtimeNs: fi.ModTime().UnixNano(), ID: fileID(fi)}
}

func (s Store) slowPath(root string) string {
	return filepath.Join(s.Dir, "slow", rootKey(root)+".json")
}

// countSlow keeps count of the snapshots in a row of the worktree at root that
// got nowhere, from a snapshot's error, when it started, its index as it was
// then, and whether it had the full Budget (see fullBudget). One that got
// nowhere without the full Budget doesn't count. Nor does one that started
// before the last was counted: it ran alongside it (parallel tool calls),
// slowed down by the same moment. Nor does one during a skip (After, of a
// command snapshotted before it): only one tried after a skip ended makes the
// next longer. One that got nowhere with another index than the last, or not
// in a row with it (see inARow), starts the count again. One that got
// somewhere ends the count, whatever time it had: its git status finished,
// and in Take it read a file too. Other errors (git status failed, or didn't
// run) leave it.
func (s Store) countSlow(root string, index stamp, start time.Time, full bool, err error) {
	switch {
	case errors.Is(err, errStalled):
		if !full {
			return
		}
		sl := slow{At: time.Now(), Index: index, Strikes: 1}
		if prev, ok := s.readSlow(root); ok && prev.Index == index && inARow(prev, sl.At) {
			if prev.At.After(start) || sl.At.Sub(prev.At) < skipFor(prev.Strikes) {
				return
			}
			sl.Strikes = prev.Strikes + 1
		}
		s.writeSlow(root, sl)
	case err == nil, errors.Is(err, ErrBudget), errors.Is(err, errMissingBlob):
		os.Remove(s.slowPath(root))
	}
}

func (s Store) readSlow(root string) (slow, bool) {
	var sl slow
	data, err := os.ReadFile(s.slowPath(root))
	if err != nil || json.Unmarshal(data, &sl) != nil {
		return slow{}, false
	}
	return sl, true
}

func (s Store) writeSlow(root string, sl slow) {
	if data, err := json.Marshal(sl); err == nil {
		_ = writeAtomic(s.slowPath(root), data)
	}
}

// isSlow reports whether Before should skip the worktree at root at now: the
// latest snapshots there got nowhere, the last less than skipFor them ago, and
// its index is as it was then. A clock that went back ends the skip.
func (s Store) isSlow(root string, index stamp, now time.Time) bool {
	sl, ok := s.readSlow(root)
	since := now.Sub(sl.At)
	return ok && since >= 0 && since < skipFor(sl.Strikes) && index == sl.Index
}

// inARow reports whether a snapshot that got nowhere at now follows sl's
// strikes: less than slowWithin after the last, or after the end of the skip
// they started. A clock that went back starts the count again.
func inARow(sl slow, now time.Time) bool {
	since := now.Sub(sl.At)
	return since >= 0 && since < skipFor(sl.Strikes)+slowWithin
}

func (s Store) readLast(root string) map[string]Entry {
	last := map[string]Entry{}
	if data, err := os.ReadFile(s.lastPath(root)); err == nil {
		_ = json.Unmarshal(data, &last)
	}
	return last
}

func (s Store) writeLast(root string, files map[string]Entry) {
	if data, err := json.Marshal(files); err == nil {
		_ = writeAtomic(s.lastPath(root), data)
	}
}

// writeAtomic writes via a temp file and rename, so concurrent hooks never see
// a partial file.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// safeName keeps a tool_use_id usable as a file name.
func safeName(id string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, id)
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
