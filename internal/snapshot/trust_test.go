package snapshot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ran is a file a command in the worktree's config leaves behind if git runs
// it; then is what git expects of the command after that.
func ran(t *testing.T, then string) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ran")
	return path, "touch '" + path + "'; " + then
}

// outside snapshots a worktree outside the project, expecting want, and fails
// if git ran the command that leaves marker behind.
func (f *fixture) outside(marker string, want error) {
	f.t.Helper()
	f.store.Project = f.t.TempDir()
	_, err := f.store.Take(context.Background(), f.repo)
	if _, serr := os.Stat(marker); serr == nil {
		f.t.Fatal("git ran a command from the worktree's config")
	}
	if !errors.Is(err, want) {
		f.t.Fatalf("Take = %v, want %v", err, want)
	}
}

func TestPlainWorktreeOutsideProjectIsSnapshotted(t *testing.T) {
	f := newFixture(t)
	f.git(f.repo.Root, "remote", "add", "origin", "https://github.com/acme/app.git")
	f.git(f.repo.Root, "config", "branch.main.remote", "origin")
	f.git(f.repo.Root, "config", "branch.main.merge", "refs/heads/main")
	f.outside("", nil)
}

func TestFsmonitorOutsideProjectIsNotRun(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"README": "hi\n"})
	marker, cmd := ran(t, "false")
	f.git(f.repo.Root, "config", "core.fsmonitor", cmd)
	f.outside(marker, ErrUntrustedWorktree)
}

func TestIncludedConfigOutsideProjectIsNotRun(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"README": "hi\n"})
	marker, cmd := ran(t, "false")
	f.write("inc", "[core]\n\tfsmonitor = \""+cmd+"\"\n")
	f.git(f.repo.Root, "config", "include.path", "../inc")
	f.outside(marker, ErrUntrustedWorktree)
}

func TestFilterOutsideProjectIsNotRun(t *testing.T) {
	f := newFixture(t)
	marker, cmd := ran(t, "cat")
	f.write(".gitattributes", "* filter=x\n")
	f.commit(map[string]string{"README": "hi\n"})
	f.git(f.repo.Root, "config", "filter.x.clean", cmd)
	os.Remove(marker)         // the commit ran it, as git add does
	f.write("README", "hi\n") // same content, new mtime: status re-cleans it
	f.outside(marker, ErrUntrustedWorktree)
}

// A repository claiming to be a partial clone with a tree missing makes git
// status fetch it, running the remote's upload-pack command.
func TestLazyFetchOutsideProjectIsNotRun(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"d/f": "hi\n"})
	marker, cmd := ran(t, "false")
	for _, kv := range [][2]string{{"core.repositoryformatversion", "1"}, {"extensions.partialClone", "origin"},
		{"remote.origin.url", f.t.TempDir()}, {"remote.origin.promisor", "true"}, {"remote.origin.uploadpack", cmd}} {
		f.git(f.repo.Root, "config", kv[0], kv[1])
	}
	tree, err := exec.Command("git", "-C", f.repo.Root, "rev-parse", "HEAD:d").Output()
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(string(tree))
	os.Remove(filepath.Join(f.repo.Root, ".git", "objects", sha[:2], sha[2:]))
	os.Remove(filepath.Join(f.repo.Root, ".git", "index"))
	f.outside(marker, ErrUntrustedWorktree)
}

// In the project the user started the agent in, git runs as it would for them.
func TestWorktreeInProjectIsTrusted(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"README": "hi\n"})
	f.git(f.repo.Root, "config", "filter.lfs.clean", "cat")
	f.store.Project = filepath.Dir(f.repo.Root)
	got := f.run(func() { f.write("new.go", "package x\n") })
	check(t, got, map[string][]string{"new.go": {"package x"}})
}

// Started in a subdirectory, the worktree it is in is still the project's.
func TestWorktreeAboveProjectDirIsTrusted(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"pkg/a.go": "package a\n"})
	f.git(f.repo.Root, "config", "filter.lfs.clean", "cat")
	f.store.Project = filepath.Join(f.repo.Root, "pkg")
	got := f.run(func() { f.write("new.go", "package x\n") })
	check(t, got, map[string][]string{"new.go": {"package x"}})
}

// The project directory may be a symlink to where the worktree is.
func TestProjectThroughSymlinkIsTrusted(t *testing.T) {
	f := newFixture(t)
	f.commit(map[string]string{"README": "hi\n"})
	f.git(f.repo.Root, "config", "filter.lfs.clean", "cat")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.repo.Root, link); err != nil {
		t.Fatal(err)
	}
	f.store.Project = link
	got := f.run(func() { f.write("new.go", "package x\n") })
	check(t, got, map[string][]string{"new.go": {"package x"}})
}
