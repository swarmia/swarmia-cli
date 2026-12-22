package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/gitrepo"
)

type fixture struct {
	t     *testing.T
	repo  gitrepo.Repo
	store Store
}

func newFixture(t *testing.T) *fixture {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, store: Store{Dir: filepath.Join(t.TempDir(), "snapshots")}}
	f.git(dir, "init", "-q", "-b", "main")
	if f.repo, err = gitrepo.Find(dir); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) git(dir string, args ...string) {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// gitMayFail runs git where failure is expected, e.g. a rebase that stops on
// a conflict, with env added to the fixture's.
func (f *fixture) gitMayFail(env []string, args ...string) {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", f.repo.Root}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_EDITOR=true")
	cmd.Env = append(cmd.Env, env...)
	_ = cmd.Run()
}

func (f *fixture) write(path, content string) {
	f.t.Helper()
	full := filepath.Join(f.repo.Root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) commit(files map[string]string) {
	f.t.Helper()
	for p, c := range files {
		f.write(p, c)
	}
	f.git(f.repo.Root, "add", "-A")
	f.git(f.repo.Root, "commit", "-q", "-m", "c")
}

// run snapshots, applies the "command", and returns the authored lines per
// path (non-blank added lines only).
func (f *fixture) run(command func()) map[string][]string {
	f.t.Helper()
	pre, err := f.store.Take(context.Background(), f.repo)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.Save("toolu_1", Pending{f.repo.Root: pre}); err != nil {
		f.t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // distinct mtimes on coarse filesystems
	command()
	loaded, ok := f.store.Load("toolu_1")
	if !ok {
		f.t.Fatal("snapshot not found after Save")
	}
	return f.authored(loaded[f.repo.Root])
}

// authored is the non-blank lines a command that started from pre authored, by
// path.
func (f *fixture) authored(pre Snapshot) map[string][]string {
	f.t.Helper()
	changes, err := f.store.Changes(context.Background(), f.repo, pre)
	if err != nil {
		f.t.Fatal(err)
	}
	got := map[string][]string{}
	for _, c := range changes {
		for _, h := range c.Hunks {
			for _, l := range h.Lines {
				if l.Added && strings.TrimSpace(l.Text) != "" {
					got[c.Path] = append(got[c.Path], l.Text)
				}
			}
		}
	}
	return got
}

func check(t *testing.T, got, want map[string][]string) {
	t.Helper()
	if len(want) == 0 && len(got) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("authored = %q\nwant      %q", got, want)
	}
}

func TestCommandCreatesFile(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"README": "hi\n"})
	got := f.run(func() { f.write("gen/api.go", "package gen\n\nfunc Generated() {}\n") })
	check(t, got, map[string][]string{"gen/api.go": {"package gen", "func Generated() {}"}})
}

func TestCommandAppendsToCleanFile(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"app.go": "package app\n\nfunc A() {}\n"})
	got := f.run(func() { f.write("app.go", "package app\n\nfunc A() {}\n\nfunc B() { return }\n") })
	check(t, got, map[string][]string{"app.go": {"func B() { return }"}})
}

// The human's uncommitted edits from before the command aren't the command's.
func TestCommandEditsAlreadyDirtyFile(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"app.go": "package app\n"})
	f.write("app.go", "package app\n\nfunc Human() {}\n")
	got := f.run(func() { f.write("app.go", "package app\n\nfunc Human() {}\n\nfunc Agent() {}\n") })
	check(t, got, map[string][]string{"app.go": {"func Agent() {}"}})
}

func TestFormatterRunAuthorsNothing(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"x.js": "const x = {a:1,b:2}\nfoo( x )\n"})
	got := f.run(func() { f.write("x.js", "const x = { a: 1, b: 2 };\nfoo(x);\n") })
	check(t, got, nil)
}

func TestGitStashAuthorsNothing(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"app.go": "package app\n\nfunc A() {}\n"})
	f.write("app.go", "package app\n") // human removed A
	got := f.run(func() { f.git(f.repo.Root, "stash", "-q") })
	check(t, got, nil)
}

// Committing inside the command moves HEAD but changes no content.
func TestGitCommitAuthorsNothing(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"app.go": "package app\n"})
	f.write("app.go", "package app\n\nfunc Human() {}\n")
	got := f.run(func() {
		f.git(f.repo.Root, "add", "-A")
		f.git(f.repo.Root, "commit", "-q", "-m", "wip")
	})
	check(t, got, nil)
}

func TestUntouchedDirtyAndBinaryFilesAreSkipped(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	f.write("a.go", "package a\n\nfunc Dirty() {}\n")
	got := f.run(func() { f.write("img.bin", "PNG\x00\x01binary\n") })
	check(t, got, nil)
}

// A second snapshot reuses stored blobs for files that didn't change.
func TestTakeReusesBlobsForUnchangedFiles(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	f.write("a.go", "package a\n\nfunc Dirty() {}\n")
	first, err := f.store.Take(context.Background(), f.repo)
	if err != nil {
		t.Fatal(err)
	}
	blob := f.store.blobPath(first.Files["a.go"].Blob)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(blob, old, old); err != nil {
		t.Fatal(err)
	}
	second, _ := f.store.Take(context.Background(), f.repo)
	if second.Files["a.go"].Blob != first.Files["a.go"].Blob {
		t.Fatal("blob changed for an unchanged file")
	}
	if fi, _ := os.Stat(blob); !fi.ModTime().Equal(old) {
		t.Error("blob was rewritten instead of reused")
	}
}

// With the hooks installed twice, both copies of a command's end run at once:
// only one may find its changes, or they're recorded twice.
func TestLoadClaimsTheSnapshot(t *testing.T) {
	f := newFixture(t)
	if err := f.store.Save("cmd", Pending{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.store.Load("cmd"); !ok {
		t.Fatal("snapshot not found after Save")
	}
	if _, ok := f.store.Load("cmd"); ok {
		t.Error("a second hook loaded the snapshot too")
	}
	f.store.Discard("cmd")
	if left, _ := os.ReadDir(filepath.Join(f.store.Dir, "pending")); len(left) != 0 {
		t.Errorf("left after Discard: %v", left)
	}

	// One it can't use isn't left for Discard, which only follows a Load that worked.
	if err := os.WriteFile(f.store.pendingPath("broken"), []byte(`{"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.store.Load("broken"); ok {
		t.Error("loaded a snapshot that doesn't parse")
	}
	if left, _ := os.ReadDir(filepath.Join(f.store.Dir, "pending")); len(left) != 0 {
		t.Errorf("left after a failed Load: %v", left)
	}
}

// Prune lists the pending snapshots, then reads them: one claimed in between
// still counts, under its new name.
func TestPruneFindsSnapshotsClaimedWhileItReads(t *testing.T) {
	f := newFixture(t)
	if err := f.store.Save("cmd", Pending{f.repo.Root: {Files: map[string]Entry{"a.go": {Blob: "b"}}}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.store.Dir, "pending")
	listed := filepath.Base(f.store.pendingPath("cmd"))
	if _, ok := f.store.Load("cmd"); !ok {
		t.Fatal("snapshot not found after Save")
	}
	data, err := readPending(dir, listed)
	if err != nil {
		t.Fatal(err)
	}
	var p Pending
	if err := json.Unmarshal(data, &p); err != nil || p[f.repo.Root].Files["a.go"].Blob != "b" {
		t.Errorf("read %s, %v; want the claimed snapshot", data, err)
	}
	f.store.Discard("cmd")
	if _, err := readPending(dir, listed); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err = %v once its command ended, want it not to exist", err)
	}
}

func TestPruneRemovesOldReceipts(t *testing.T) {
	f := newFixture(t)
	old := time.Now().Add(-48 * time.Hour)
	for _, dir := range []string{"copilot-receipts", "cursor-receipts"} {
		dir = filepath.Join(f.store.Dir, dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"old", "new"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("1"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(filepath.Join(dir, "old"), old, old); err != nil {
			t.Fatal(err)
		}
		f.prune(nil)
		if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != "new" {
			t.Errorf("%s: left %v, want new alone", dir, left)
		}
	}
}

func TestPruneRemovesStalePendingSnapshots(t *testing.T) {
	f := newFixture(t)
	if err := f.store.Save("stale", Pending{}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Save("fresh", Pending{}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(f.store.pendingPath("stale"), old, old); err != nil {
		t.Fatal(err)
	}
	f.prune(nil)
	if _, ok := f.store.Load("stale"); ok {
		t.Error("stale snapshot survived pruning")
	}
	if _, ok := f.store.Load("fresh"); !ok {
		t.Error("fresh snapshot was pruned")
	}
}

// blobCount is how many file contents the store holds.
func (f *fixture) blobCount() int {
	entries, _ := os.ReadDir(filepath.Join(f.store.Dir, "blobs"))
	return len(entries)
}

func (f *fixture) take() Snapshot {
	f.t.Helper()
	snap, err := f.store.Take(context.Background(), f.repo)
	if err != nil {
		f.t.Fatal(err)
	}
	return snap
}

// prune prunes the store now, calling settle where it would wait for hooks.
func (f *fixture) prune(settle func()) {
	f.t.Helper()
	if settle == nil {
		settle = func() {}
	}
	if err := f.store.prune(time.Now(), settle); err != nil {
		f.t.Fatal(err)
	}
}

// age makes everything in the store look older than blobs nothing needs are kept.
func (f *fixture) age() {
	f.t.Helper()
	at := time.Now().Add(-blobGrace - time.Minute)
	err := filepath.WalkDir(f.store.Dir, func(path string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		return os.Chtimes(path, at, at)
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// Binary files are never diffed, so their content isn't stored, and an
// unchanged one isn't read again.
func TestBinaryFilesAreNotStored(t *testing.T) {
	f := newFixture(t)
	f.write("dev.db", "text first\n\x00\x01") // the NUL isn't at the start
	first := f.take().Files["dev.db"]
	if !first.Binary || !first.Skipped || first.Blob != "" {
		t.Errorf("entry = %+v, want it skipped as binary", first)
	}
	if n := f.blobCount(); n != 0 {
		t.Errorf("stored %d blobs for a binary file", n)
	}

	// Text of the same size and mtime would be stored if the file was read.
	path := filepath.Join(f.repo.Root, "dev.db")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f.write("dev.db", strings.Repeat("x", int(fi.Size())))
	if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	if again := f.take().Files["dev.db"]; again != first {
		t.Errorf("entry = %+v, want %+v without reading the file again", again, first)
	}

	later := fi.ModTime().Add(time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if e := f.take().Files["dev.db"]; e.Binary || e.Skipped || e.Blob == "" {
		t.Errorf("entry = %+v, want a file that became text stored", e)
	}
}

// What a binary file held isn't known after the command, so text in its place
// (here the same text in another encoding) isn't credited to the command.
func TestBinaryFileTurnedIntoTextAuthorsNothing(t *testing.T) {
	f := newFixture(t)
	f.write("dirty.txt", "h\x00i\x00\n\x00")
	f.commit(map[string]string{"committed.txt": "h\x00i\x00\n\x00"})
	f.write("dirty.txt", "h\x00o\x00\n\x00")
	check(t, f.run(func() {
		f.write("dirty.txt", "ho\n")
		f.write("committed.txt", "hi\n")
	}), nil)

	if err := os.Remove(filepath.Join(f.repo.Root, "committed.txt")); err != nil {
		t.Fatal(err)
	}
	check(t, f.run(func() { f.write("committed.txt", "hi\n") }), nil)

	// What it held is known again once it is text, though still binary in HEAD.
	check(t, f.run(func() { f.write("committed.txt", "hi\nnew\n") }), map[string][]string{
		"committed.txt": {"new"},
	})
}

// A command that only rewrote a file with the same content, or restored it from
// HEAD, authored nothing in it, even if its content from before is missing.
func TestMissingContentOfFilesTheCommandAuthoredNothingIn(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"restored.go": "package a\n"})
	f.write("restored.go", "package b\n")
	f.write("same.go", "package a\n\nvar B = 1\n")
	pre := f.take()
	if err := os.RemoveAll(filepath.Join(f.store.Dir, "blobs")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // distinct mtimes on coarse filesystems
	f.write("restored.go", "package a\n")
	f.write("same.go", "package a\n\nvar B = 1\n")
	check(t, f.authored(pre), nil)
}

// A file whose content can't be stored, on a full disk say, is tried again at
// the next snapshot. Until then what a command authors in it is unknown.
func TestContentThatCannotBeStored(t *testing.T) {
	f := newFixture(t)
	blobs := filepath.Join(f.store.Dir, "blobs")
	if err := os.MkdirAll(f.store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobs, nil, 0o600); err != nil { // not a directory
		t.Fatal(err)
	}
	f.write("a.go", "package a\n")
	f.write("untouched.go", "package a\n")
	pre := f.take()
	f.write("a.go", "package a\n\nfunc A() {}\n")
	f.write("new.go", "package a\n")
	changes, err := f.store.Changes(context.Background(), f.repo, pre)
	if !errors.Is(err, errMissingBlob) {
		t.Errorf("err = %v, want %v", err, errMissingBlob)
	}
	if len(changes) != 1 || changes[0].Path != "new.go" {
		t.Errorf("changes = %+v, want new.go's alone", changes)
	}

	if err := os.Remove(blobs); err != nil {
		t.Fatal(err)
	}
	check(t, f.run(func() { f.write("untouched.go", "package a\n\nvar B = 1\n") }), map[string][]string{
		"untouched.go": {"var B = 1"},
	})
}

// What a command authors in a file that couldn't be read before it is unknown.
func TestFileUnreadableBeforeTheCommand(t *testing.T) {
	f := newFixture(t)
	f.write("a.go", "package a\n")
	full := filepath.Join(f.repo.Root, "a.go")
	if err := os.Chmod(full, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(full); err == nil {
		t.Skip("permissions don't apply here (root, or Windows)")
	}
	pre := f.take()
	if err := os.Chmod(full, 0o600); err != nil {
		t.Fatal(err)
	}
	f.write("a.go", "package a\n\nfunc A() {}\n")
	if changes, err := f.store.Changes(context.Background(), f.repo, pre); !errors.Is(err, errMissingBlob) || len(changes) != 0 {
		t.Errorf("changes = %+v, err = %v, want none and %v", changes, err, errMissingBlob)
	}
}

// A file that changes between commands leaves a blob behind each time. Those
// go once they're older than any hook that may still be about to use them.
func TestPruneRemovesBlobsNoSnapshotRefersTo(t *testing.T) {
	f := newFixture(t)
	f.write("dev.log", "one\n")
	f.take()
	f.write("dev.log", "one\ntwo\n")
	latest := f.take().Files["dev.log"]

	f.prune(nil)
	if n := f.blobCount(); n != 2 {
		t.Fatalf("%d blobs after pruning fresh ones, want both kept", n)
	}
	f.age()
	f.prune(nil)
	if n := f.blobCount(); n != 1 {
		t.Errorf("%d blobs left, want only the latest snapshot's", n)
	}
	if _, err := os.Stat(f.store.blobPath(latest.Blob)); err != nil {
		t.Errorf("the latest snapshot's blob was pruned: %v", err)
	}
}

// A command may run for longer than blobs are kept, while other commands'
// snapshots move on. What it started from must still be there when it ends.
func TestPruneKeepsBlobsOfARunningCommand(t *testing.T) {
	f := newFixture(t)
	f.write("a.go", "package a\n\nfunc Human() {}\n")
	if err := f.store.Save("slow", Pending{f.repo.Root: f.take()}); err != nil {
		t.Fatal(err)
	}
	f.write("a.go", "package a\n\nfunc Human() {}\n\nfunc Slow() {}\n")
	f.take() // another command's: the worktree's latest no longer has the first content
	f.age()
	f.prune(nil)

	pre, ok := f.store.Load("slow")
	if !ok {
		t.Fatal("the running command's snapshot was pruned")
	}
	f.prune(nil) // and again while the hook finds its changes
	check(t, f.authored(pre[f.repo.Root]), map[string][]string{"a.go": {"func Slow() {}"}})

	f.store.Discard("slow")
	f.prune(nil)
	if n := f.blobCount(); n != 1 {
		t.Errorf("%d blobs once the command is done, want only the latest snapshot's", n)
	}
}

// A hook may have taken an old blob's name from the latest snapshot and not
// have saved its own yet, when another hook replaces the latest one. Nothing
// says the blob is in use until the first hook is done, which Prune waits for.
func TestPruneWaitsForRunningHooks(t *testing.T) {
	f := newFixture(t)
	f.write("a.go", "package a\n\nfunc Human() {}\n")
	f.take()
	f.age()
	pre := f.take() // the first hook's
	f.write("a.go", "package a\n\nfunc Human() {}\n\nfunc Slow() {}\n")
	f.take() // another hook's
	f.prune(func() {
		if err := f.store.Save("slow", Pending{f.repo.Root: pre}); err != nil {
			t.Fatal(err)
		}
	})
	check(t, f.authored(pre), map[string][]string{"a.go": {"func Slow() {}"}})
}

// A blob whose content a file gets back while Prune waits stays too.
func TestPruneKeepsBlobsUsedAgainWhileItWaits(t *testing.T) {
	f := newFixture(t)
	f.write("a.go", "package a\n")
	old := f.take().Files["a.go"]
	f.write("a.go", "package a\n\nfunc A() {}\n")
	f.take()
	f.age()
	f.prune(func() {
		f.write("a.go", "package a\n")
		f.store.entry(f.repo.Root, "a.go", Entry{}) // a hook that hasn't saved anything yet
	})
	if _, err := os.Stat(f.store.blobPath(old.Blob)); err != nil {
		t.Errorf("a blob in use again was pruned: %v", err)
	}
}

// Prune only waits when there is something to delete.
func TestPruneDoesNotWaitForNothing(t *testing.T) {
	f := newFixture(t)
	f.prune(func() { t.Error("waited with no store") })
	f.write("a.go", "package a\n")
	f.take()
	f.age()
	f.prune(func() { t.Error("waited with every blob in use") })
}

// Background runs that end together don't all scan and delete the same blobs.
func TestPruneSkipsWhileAnotherRunPrunes(t *testing.T) {
	f := newFixture(t)
	f.write("a.go", "package a\n")
	f.take()
	f.write("a.go", "package a\n\nfunc A() {}\n")
	f.take()
	f.age()
	f.prune(func() {
		f.prune(func() { t.Error("a second run pruned at the same time") })
	})
	if n := f.blobCount(); n != 1 {
		t.Errorf("%d blobs, want only the latest snapshot's", n)
	}
}

// Files that don't parse, such as one a killed hook left half-written, don't
// stop pruning. A pending snapshot that can't be read may be readable when its
// command ends, so then no blob is deleted.
func TestPruneWithUnreadableSnapshots(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "1\n")
	f.take()
	f.write("a.txt", "2\n")
	f.take()
	if err := f.store.Save("cmd", Pending{}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"last", "pending"} {
		if err := os.WriteFile(filepath.Join(f.store.Dir, dir, ".tmp-1"), []byte(`{"a.txt":{"si`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A directory in its place can't be read as a file, even by root.
	unreadable := f.store.pendingPath("unreadable")
	if err := os.Mkdir(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}
	f.age()
	if err := f.store.prune(time.Now(), func() {}); err == nil {
		t.Error("no error for a pending snapshot that can't be read")
	}
	if n := f.blobCount(); n != 2 {
		t.Errorf("%d blobs, want none deleted", n)
	}
	if err := os.Remove(unreadable); err != nil {
		t.Fatal(err)
	}
	f.prune(nil)
	if n := f.blobCount(); n != 1 {
		t.Errorf("%d blobs, want files that don't parse ignored", n)
	}
}

func TestPruneReportsBlobsItCannotDelete(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "1\n")
	f.take()
	f.write("a.txt", "2\n")
	f.take()
	// A directory with a file in it can't be deleted as a file, even by root.
	blobs := filepath.Join(f.store.Dir, "blobs")
	if err := os.MkdirAll(filepath.Join(blobs, "0", "file"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.age()
	at := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(blobs, "0"), at, at); err != nil {
		t.Fatal(err)
	}
	if err := f.store.prune(time.Now(), func() {}); err == nil {
		t.Error("no error for a blob that can't be deleted")
	}
	if n := f.blobCount(); n != 2 {
		t.Errorf("%d blobs, want the other unused one deleted", n)
	}

	if err := os.RemoveAll(blobs); err != nil {
		t.Fatal(err)
	}
	f.prune(nil) // nothing was stored yet: no error
	if err := os.WriteFile(blobs, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.store.prune(time.Now(), func() {}); err == nil {
		t.Error("no error for blobs that can't be listed")
	}
}

// expiring is a context that runs out of time once expired says so.
type expiring struct {
	context.Context
	expired func() bool
}

func (c expiring) Err() error {
	if c.expired() {
		return context.DeadlineExceeded
	}
	return nil
}

// A snapshot that runs out of time leaves the next one less to do: what it
// stored, and what was stored before for the files it didn't get to, is kept.
func TestSnapshotOverBudgetKeepsWhatItStored(t *testing.T) {
	f := newFixture(t)
	takeUntil := func(blobs int) {
		t.Helper()
		ctx := expiring{context.Background(), func() bool { return f.blobCount() >= blobs }}
		if _, err := f.store.Take(ctx, f.repo); !errors.Is(err, ErrBudget) {
			t.Fatalf("err = %v, want %v", err, ErrBudget)
		}
		f.age()
		f.prune(nil)
	}
	f.write("a.txt", "a\n")
	f.write("b.txt", "b\n")
	takeUntil(1)
	if n := f.blobCount(); n != 1 {
		t.Errorf("%d blobs, want a.txt's kept", n)
	}
	f.take()
	f.write("a.txt", "new\n")
	takeUntil(3)
	if n := f.blobCount(); n != 2 {
		t.Errorf("%d blobs, want a.txt's new one and b.txt's kept", n)
	}
	last := f.store.readLast(f.repo.Root)
	if last["a.txt"].Blob != blobName([]byte("new\n")) || last["b.txt"].Blob != blobName([]byte("b\n")) {
		t.Errorf("latest snapshot = %+v", last)
	}
}

// Out of time, both sides give up with ErrBudget rather than record partial
// (or, with a base missing, inflated) changes.
func TestSnapshotsStopAtTheBudget(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"a.go": "package a\n"})
	f.write("a.go", "package a\n\nfunc A() {}\n")
	pre, err := f.store.Take(context.Background(), f.repo)
	if err != nil {
		t.Fatal(err)
	}
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.store.Take(done, f.repo); !errors.Is(err, ErrBudget) {
		t.Errorf("Take err = %v, want ErrBudget", err)
	}
	if _, err := f.store.Changes(done, f.repo, pre); !errors.Is(err, ErrBudget) {
		t.Errorf("Changes err = %v, want ErrBudget", err)
	}
}

// branches sets up main and feature diverging from a common base: feature adds
// a function to app.go, and both change conflict.txt. HEAD ends on feature.
func (f *fixture) branches() {
	f.t.Helper()
	f.commit(map[string]string{"app.go": "package app\n", "conflict.txt": "base\n"})
	f.git(f.repo.Root, "checkout", "-q", "-b", "feature")
	f.commit(map[string]string{"app.go": "package app\n\nfunc Feature() { return computeFeature() }\n", "conflict.txt": "feature\n"})
	f.git(f.repo.Root, "checkout", "-q", "main")
	f.commit(map[string]string{"conflict.txt": "main\n", "other.go": "package app\n"})
	f.git(f.repo.Root, "checkout", "-q", "feature")
}

// A rebase stopped on a conflict leaves the commit it's replaying staged
// but uncommitted: those lines, and the conflict markers, are git's.
func TestStoppedRebaseAuthorsNothing(t *testing.T) {
	f := newFixture(t)
	f.branches()
	got := f.run(func() { f.gitMayFail(nil, "rebase", "main") })
	if _, busy := f.repo.InProgress(); !busy {
		t.Fatal("rebase didn't stop")
	}
	check(t, got, nil)
}

func TestStoppedCherryPickAuthorsNothing(t *testing.T) {
	f := newFixture(t)
	f.branches()
	f.git(f.repo.Root, "checkout", "-q", "main")
	got := f.run(func() { f.gitMayFail(nil, "cherry-pick", "feature") })
	check(t, got, nil)
}

func TestStoppedMergeAuthorsNothing(t *testing.T) {
	f := newFixture(t)
	f.branches()
	f.git(f.repo.Root, "checkout", "-q", "main")
	got := f.run(func() { f.gitMayFail(nil, "merge", "-q", "feature") })
	check(t, got, nil)
}

// While a rebase is stopped, the agent's own resolution still counts.
func TestEditDuringStoppedRebaseIsAuthored(t *testing.T) {
	f := newFixture(t)
	f.branches()
	f.gitMayFail(nil, "rebase", "main")
	got := f.run(func() { f.write("conflict.txt", "main\nfeature\nresolved by the agent\n") })
	check(t, got, map[string][]string{"conflict.txt": {"resolved by the agent"}})
}

// A rebase stopped at `break` names no commit; whatever the command left in
// the worktree can't be told apart from git's, so nothing is recorded.
func TestRebaseStoppedWithoutSourceFailsClosed(t *testing.T) {
	f := newFixture(t)
	f.branches()
	editor := filepath.Join(t.TempDir(), "break.sh") // puts a `break` first in the todo list
	if err := os.WriteFile(editor, []byte("#!/bin/sh\n{ echo break; cat \"$1\"; } > \"$1.new\" && mv \"$1.new\" \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pre, err := f.store.Take(context.Background(), f.repo)
	if err != nil {
		t.Fatal(err)
	}
	f.gitMayFail([]string{"GIT_SEQUENCE_EDITOR=" + editor}, "rebase", "-i", "HEAD~1")
	if op, busy := f.repo.InProgress(); !busy || len(op.Sources) != 0 {
		t.Fatalf("want a rebase stopped at break, got busy=%v %+v", busy, op)
	}
	if _, err := f.store.Changes(context.Background(), f.repo, pre); !errors.Is(err, ErrUnknownSource) {
		t.Errorf("Changes err = %v, want ErrUnknownSource", err)
	}
}

// Popping a stash restores earlier changes, untracked files included.
func TestGitStashPopAuthorsNothing(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"app.go": "package app\n"})
	f.write("app.go", "package app\n\nfunc Stashed() { return earlierWork() }\n")
	f.write("new.go", "package app\n\nfunc Untracked() { return earlierWork() }\n")
	f.git(f.repo.Root, "stash", "-q", "-u")
	got := f.run(func() { f.git(f.repo.Root, "stash", "pop", "-q") })
	check(t, got, nil)
}
