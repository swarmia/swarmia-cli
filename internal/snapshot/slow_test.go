package snapshot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/gitrepo"
)

// expiresAfter is a context that runs out of time once Err has been asked n
// times. Take asks after git status and before each file; Changes the same.
func expiresAfter(n int) context.Context {
	calls := 0
	return expiring{context.Background(), func() bool {
		calls++
		return calls > n
	}}
}

// outOfTime is a context that has run out of time before git status starts.
func outOfTime() context.Context { return expiresAfter(0) }

// wantSkipped fails unless Before skips the worktree, as over budget.
func (f *fixture) wantSkipped(repo gitrepo.Repo) {
	f.t.Helper()
	pre, err := f.store.Before(context.Background(), []gitrepo.Repo{repo})
	if len(pre) != 0 || !errors.Is(err, errSkipped) || !errors.Is(err, ErrBudget) {
		f.t.Fatalf("Before = %v, %v; want it skipped, with ErrBudget", pre, err)
	}
}

// wantSnapshotted fails unless Before snapshots the worktree.
func (f *fixture) wantSnapshotted(repo gitrepo.Repo) {
	f.t.Helper()
	pre, err := f.store.Before(context.Background(), []gitrepo.Repo{repo})
	if err != nil || len(pre) != 1 {
		f.t.Fatalf("Before = %v, %v; want it snapshotted", pre, err)
	}
}

// beforeOverBudget runs Before on the worktree with ctx, which runs out of time.
func (f *fixture) beforeOverBudget(ctx context.Context, repo gitrepo.Repo) {
	f.t.Helper()
	if _, err := f.store.Before(ctx, []gitrepo.Repo{repo}); !errors.Is(err, ErrBudget) || errors.Is(err, errSkipped) {
		f.t.Fatalf("Before = %v, want ErrBudget, not skipped", err)
	}
}

// stall runs n snapshots of the worktree whose git status runs out of time.
func (f *fixture) stall(repo gitrepo.Repo, n int) {
	f.t.Helper()
	for range n {
		f.beforeOverBudget(outOfTime(), repo)
	}
}

// Snapshots whose git status runs out of time again and again would be no
// luckier with the next command, so the worktree is skipped until its index
// changes: the agent's own git status refreshing a stale one, say. One alone
// isn't enough: it may have met a cold file cache.
func TestWorktreeIsSkippedUntilItsIndexChanges(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	f.write("a.go", "package a\n\nfunc A() {}\n")
	f.stall(f.repo, slowStrikes-1)
	f.wantSnapshotted(f.repo)
	f.stall(f.repo, slowStrikes)
	f.wantSkipped(f.repo)
	f.wantSkipped(f.repo) // a skip doesn't end it

	f.git(f.repo.Root, "add", "a.go")
	f.wantSnapshotted(f.repo)
}

// Only snapshots in a row count: one whose git status finished in between, or
// a change to the index, starts the count again.
func TestOnlySnapshotsInARowCount(t *testing.T) {
	for name, between := range map[string]func(f *fixture){
		"snapshot":     func(f *fixture) { f.wantSnapshotted(f.repo) },
		"index change": func(f *fixture) { f.git(f.repo.Root, "add", "a.go") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.commit(map[string]string{"a.go": "package a\n"})
			f.write("a.go", "package a\n\nfunc A() {}\n")
			f.stall(f.repo, 1)
			between(f)
			f.stall(f.repo, slowStrikes-1)
			f.wantSnapshotted(f.repo)
		})
	}
}

// The worktree is skipped for firstSkip at first.
func TestWorktreeIsSkippedForAWhile(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	f.stall(f.repo, slowStrikes)
	sl, ok := f.store.readSlow(f.repo.Root)
	if !ok || sl.Strikes != slowStrikes {
		t.Fatalf("slow = %+v, %v; want %d strikes", sl, ok, slowStrikes)
	}
	index := indexStamp(f.repo)
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{sl.At, true},
		{sl.At.Add(firstSkip - time.Nanosecond), true},
		{sl.At.Add(firstSkip), false},
		{sl.At.Add(-time.Second), false}, // the clock went back: don't trust the count
	} {
		if got := f.store.isSlow(f.repo.Root, index, tc.at); got != tc.want {
			t.Errorf("isSlow %v after the last strike = %v, want %v", tc.at.Sub(sl.At), got, tc.want)
		}
	}

	f.age()
	f.ageSlow(maxSkip + slowWithin - time.Minute)
	f.prune(nil)
	if _, err := os.Stat(f.store.slowPath(f.repo.Root)); err != nil {
		t.Errorf("Prune removed a count still in a row: %v", err)
	}
	f.ageSlow(time.Minute)
	f.prune(nil)
	if _, err := os.Stat(f.store.slowPath(f.repo.Root)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Prune left the expired count: %v", err)
	}
	f.wantSnapshotted(f.repo)
}

// A snapshot that runs out of time while reading files keeps what it read (see
// TestSnapshotOverBudgetKeepsWhatItStored), so the next one gets further: it
// doesn't count against the worktree, and ends the count. A binary file
// counts as read: the next one doesn't read it.
func TestSnapshotsThatReadFilesAreNotSkipped(t *testing.T) {
	for name, first := range map[string]string{"text": "a\n", "binary": "a\x00"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.write("a.txt", first)
			f.write("b.txt", "b\n")
			f.write("c.txt", "c\n")
			f.stall(f.repo, 1)
			// After git status, a.txt; then after a.txt again, b.txt.
			for n, file := range []string{"a.txt", "b.txt"} {
				f.beforeOverBudget(expiresAfter(n+2), f.repo)
				if e := f.store.readLast(f.repo.Root)[file]; e.Blob == "" && !e.Binary {
					t.Fatalf("%s = %+v, want it read before the budget ran out", file, e)
				}
				if sl, ok := f.store.readSlow(f.repo.Root); ok {
					t.Fatalf("after reading %s: %+v, want the count ended", file, sl)
				}
			}
			f.stall(f.repo, 1)
			f.wantSnapshotted(f.repo)
		})
	}
}

// One that runs out of time before it reads any file would stop at the same
// file next time, even if it got through files it had read before.
func TestSnapshotsThatReadNoFileAreSkipped(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "a\n")
	f.take()
	f.write("b.txt", "b\n")
	last := time.Now().Add(-time.Hour)
	if err := os.Chtimes(f.store.lastPath(f.repo.Root), last, last); err != nil {
		t.Fatal(err)
	}

	// After git status and a.txt, unchanged since the last snapshot.
	for range slowStrikes {
		f.beforeOverBudget(expiresAfter(2), f.repo)
	}
	if fi, err := os.Stat(f.store.lastPath(f.repo.Root)); err != nil || !fi.ModTime().After(last) {
		t.Fatalf("the latest snapshot wasn't saved, so git status ran out of time instead: %v", err)
	}
	f.wantSkipped(f.repo)
}

// After a command, git status running out of time counts against the worktree
// too. A command that changed too many files to diff in time doesn't: the next
// one likely changes fewer, and git status did finish, which ends the count.
func TestChangesOverBudget(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	pre := Pending{f.repo.Root: f.take()}
	f.write("a.go", "package a\n\nfunc A() {}\n")
	afterOverBudget := func(ctx context.Context) {
		t.Helper()
		if _, err := f.store.After(ctx, pre); !errors.Is(err, ErrBudget) {
			t.Fatalf("After = %v, want ErrBudget", err)
		}
	}

	afterOverBudget(outOfTime())
	afterOverBudget(expiresAfter(1))
	for range slowStrikes - 1 {
		afterOverBudget(outOfTime())
	}
	f.wantSnapshotted(f.repo)

	for range slowStrikes {
		afterOverBudget(outOfTime())
	}
	f.wantSkipped(f.repo)
}

// Each worktree has its own index and is skipped on its own: a linked
// worktree's index isn't the main one's.
func TestWorktreesAreSkippedOneByOne(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	dir := filepath.Join(t.TempDir(), "linked")
	f.git(f.repo.Root, "worktree", "add", "-q", "-b", "linked", dir)
	linked, err := gitrepo.Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	if linked.GitDir == f.repo.GitDir {
		t.Fatal("the linked worktree shares the main one's git directory")
	}
	f.stall(linked, slowStrikes)
	f.wantSnapshotted(f.repo)
	f.wantSkipped(linked)

	f.write("b.go", "package a\n")
	f.git(f.repo.Root, "add", "b.go") // the main worktree's index
	f.wantSkipped(linked)
	f.git(linked.Root, "reset", "-q") // rewrites the linked worktree's index
	f.wantSnapshotted(linked)
}

// Snapshots that ran alongside each other (parallel tool calls) were slowed
// down by the same moment: they count once.
func TestSnapshotsAlongsideEachOtherCountOnce(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	start := time.Now()
	f.stall(f.repo, 1)
	f.store.countSlow(f.repo.Root, indexStamp(f.repo), start, true, errStalled) // started before the first was counted
	if sl, ok := f.store.readSlow(f.repo.Root); !ok || sl.Strikes != 1 {
		t.Fatalf("slow = %+v, %v; want 1 strike", sl, ok)
	}
	f.wantSnapshotted(f.repo)

	f.stall(f.repo, slowStrikes) // one after another
	f.wantSkipped(f.repo)
}

// withDeadline is ctx with a deadline left after it, which ctx doesn't keep.
type withDeadline struct {
	context.Context
	left time.Duration
}

func (c withDeadline) Deadline() (time.Time, bool) { return time.Now().Add(c.left), true }

// A snapshot left short of its Budget, by the hook finding the worktrees or a
// paused machine, getting nowhere says nothing about the worktree: it doesn't
// count. One left nearly all of it counts. One that gets somewhere ends the
// count, whatever time it had.
func TestSnapshotsLeftShortOfTimeDontCount(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	f.stall(f.repo, 1)
	short := withDeadline{outOfTime(), Budget * 8 / 10}
	f.beforeOverBudget(short, f.repo)
	if _, err := f.store.After(short, Pending{f.repo.Root: f.take()}); !errors.Is(err, ErrBudget) {
		t.Fatalf("After = %v, want ErrBudget", err)
	}
	if sl, ok := f.store.readSlow(f.repo.Root); !ok || sl.Strikes != 1 {
		t.Fatalf("slow = %+v, %v; want the 1 strike from before", sl, ok)
	}
	f.beforeOverBudget(withDeadline{outOfTime(), Budget}, f.repo)
	f.wantSkipped(f.repo)

	f.write("b.go", "package a\n")
	f.git(f.repo.Root, "add", "b.go") // ends the skip
	f.stall(f.repo, slowStrikes-1)
	if pre, err := f.store.Before(withDeadline{context.Background(), Budget * 8 / 10}, []gitrepo.Repo{f.repo}); err != nil || len(pre) != 1 {
		t.Fatalf("Before = %v, %v; want it snapshotted", pre, err)
	}
	f.stall(f.repo, slowStrikes-1)
	f.wantSnapshotted(f.repo)
}

// A command is marked as skipped only if every worktree it went unrecorded in
// was skipped, not when another ran out of time or failed.
func TestOnlySkipped(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	dir := filepath.Join(t.TempDir(), "linked")
	f.git(f.repo.Root, "worktree", "add", "-q", "-b", "linked", dir)
	linked, err := gitrepo.Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.stall(linked, slowStrikes)
	if _, err := f.store.Before(context.Background(), []gitrepo.Repo{f.repo, linked}); !OnlySkipped(err) {
		t.Errorf("Before = %v, want only skipped", err)
	}
	if _, err := f.store.Before(outOfTime(), []gitrepo.Repo{f.repo, linked}); OnlySkipped(err) || !errors.Is(err, ErrBudget) {
		t.Errorf("Before = %v, want one out of time", err)
	}
	for _, err := range []error{nil, ErrBudget, errStalled, errors.New("failed"), errors.Join(errSkipped, errors.New("failed"))} {
		if OnlySkipped(err) {
			t.Errorf("OnlySkipped(%v) = true", err)
		}
	}
}

// After still runs during a skip, for commands snapshotted before it: one
// that gets nowhere then leaves the skip as it is, and only one tried after
// the skip ended makes the next longer. One that gets somewhere ends it.
func TestStallsDuringASkipDontLengthenIt(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	pre := Pending{f.repo.Root: f.take()}
	f.stall(f.repo, slowStrikes)
	before, _ := f.store.readSlow(f.repo.Root)
	for range 2 {
		if _, err := f.store.After(outOfTime(), pre); !errors.Is(err, ErrBudget) {
			t.Fatalf("After = %v, want ErrBudget", err)
		}
	}
	if sl, _ := f.store.readSlow(f.repo.Root); sl != before {
		t.Fatalf("slow = %+v, want %+v, as before the stalls", sl, before)
	}
	f.wantSkipped(f.repo)

	if _, err := f.store.After(context.Background(), pre); err != nil {
		t.Fatal(err)
	}
	f.wantSnapshotted(f.repo)
}

// ageSlow moves the worktree's latest strike, and its file's mtime, back by d.
func (f *fixture) ageSlow(d time.Duration) {
	f.t.Helper()
	sl, ok := f.store.readSlow(f.repo.Root)
	if !ok {
		f.t.Fatal("no strikes")
	}
	sl.At = sl.At.Add(-d)
	f.store.writeSlow(f.repo.Root, sl)
	if err := os.Chtimes(f.store.slowPath(f.repo.Root), sl.At, sl.At); err != nil {
		f.t.Fatal(err)
	}
}

// Strikes slowWithin apart aren't in a row, whether or not Prune removed the
// older one: two cold caches hours apart don't make a worktree slow. Nor is
// one slowWithin after a skip ended: it takes slowStrikes more to start
// another.
func TestStrikesFarApartDontCount(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	f.stall(f.repo, 1)
	f.ageSlow(slowWithin)
	f.stall(f.repo, slowStrikes-1)
	f.wantSnapshotted(f.repo)

	f.stall(f.repo, slowStrikes)
	f.wantSkipped(f.repo)
	f.ageSlow(firstSkip + slowWithin)
	f.stall(f.repo, slowStrikes-1)
	f.wantSnapshotted(f.repo)
}

// A snapshot that gets nowhere right after a skip starts another, twice as
// long, up to maxSkip: a burst of load costs a minute, and a worktree that
// stays slow one snapshot every maxSkip. One that gets somewhere ends it all.
func TestSkipsGrowWhileTheWorktreeStaysSlow(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	f.stall(f.repo, slowStrikes)
	index, skip := indexStamp(f.repo), firstSkip
	for _, want := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, maxSkip, maxSkip} {
		f.ageSlow(skip) // the skip ends, and the next snapshot gets nowhere again
		f.stall(f.repo, 1)
		sl, _ := f.store.readSlow(f.repo.Root)
		if !f.store.isSlow(f.repo.Root, index, sl.At.Add(want-time.Nanosecond)) || f.store.isSlow(f.repo.Root, index, sl.At.Add(want)) {
			t.Fatalf("after %d strikes: not skipped for %v", sl.Strikes, want)
		}
		skip = want
	}

	f.ageSlow(skip)
	f.wantSnapshotted(f.repo)
	f.stall(f.repo, slowStrikes-1)
	f.wantSnapshotted(f.repo)
}

// Git writes the index by renaming a new file over it. Where mtimes are coarse,
// a rewrite in the same second with the same size, as git add of a changed
// file makes, still ends the skip.
func TestIndexRewriteKeepingSizeAndMtimeEndsTheSkip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file IDs on Windows; NTFS mtimes show every write")
	}
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	f.stall(f.repo, slowStrikes)
	f.wantSkipped(f.repo)

	index := filepath.Join(f.repo.GitDir, "index")
	before, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(index, data); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(index, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(index); err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("the rewrite changed the index's size or mtime: %v", err)
	}
	f.wantSnapshotted(f.repo)
}
