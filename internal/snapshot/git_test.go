package snapshot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// isolateConfig gives the test a global git config of its own.
func isolateConfig(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", path)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// ran is a file that a command in git config leaves behind if git runs it, and
// that command; then is what git expects of the command after that.
func ran(t *testing.T, then string) (marker, command string) {
	t.Helper()
	marker = filepath.Join(t.TempDir(), "ran")
	return marker, "touch '" + marker + "'; " + then
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// recordedWithout checks that plain git status runs the command that leaves
// marker behind, but a snapshot doesn't, and still records a new file.
func (f *fixture) recordedWithout(marker string) {
	f.t.Helper()
	os.Remove(marker)
	_ = exec.Command("git", "-C", f.repo.Root, "--no-optional-locks", "status").Run()
	if !exists(marker) {
		f.t.Fatal("plain git status didn't run the command, so this tests nothing")
	}
	os.Remove(marker)
	got := f.run(func() { f.write("new.go", "package x\n") })
	if exists(marker) {
		f.t.Fatal("git ran a command from the worktree's config")
	}
	check(f.t, got, map[string][]string{"new.go": {"package x"}})
}

func TestFsmonitorHookIsNotRun(t *testing.T) {
	isolateConfig(t, "")
	f := newFixture(t)
	f.commit(map[string]string{"README": "hi\n"})
	marker, cmd := ran(t, "false")
	f.git(f.repo.Root, "config", "core.fsmonitor", cmd)
	f.recordedWithout(marker)
}

func TestIncludedConfigIsNotRun(t *testing.T) {
	isolateConfig(t, "")
	f := newFixture(t)
	f.commit(map[string]string{"README": "hi\n"})
	marker, cmd := ran(t, "false")
	f.git(f.repo.Root, "config", "--file", ".git/inc", "core.fsmonitor", cmd)
	f.git(f.repo.Root, "config", "include.path", "inc")
	f.recordedWithout(marker)
}

// A user's fsmonitor hook is often a path in each repository's .git/hooks.
func TestFsmonitorHookInRepositoryIsNotRun(t *testing.T) {
	isolateConfig(t, "[core]\n\tfsmonitor = .git/hooks/watch\n")
	f := newFixture(t)
	f.commit(map[string]string{"README": "hi\n"})
	marker, cmd := ran(t, "false")
	f.write(".git/hooks/watch", "#!/bin/sh\n"+cmd+"\n")
	if err := os.Chmod(filepath.Join(f.repo.Root, ".git/hooks/watch"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.recordedWithout(marker)
}

func TestFilterDriversAreNotRun(t *testing.T) {
	for _, setting := range []string{"clean", "process"} {
		for _, scope := range []string{"--local", "--worktree"} {
			t.Run(setting+scope, func(t *testing.T) {
				isolateConfig(t, "")
				f := newFixture(t)
				f.commit(map[string]string{".gitattributes": "README filter=a.process\n", "README": "hi\n"})
				marker, cmd := ran(t, "cat")
				if setting == "process" {
					marker, cmd = ran(t, "false")
				}
				f.git(f.repo.Root, "config", "extensions.worktreeConfig", "true")
				f.git(f.repo.Root, "config", scope, "filter.a.process."+setting, cmd)
				f.git(f.repo.Root, "config", scope, "filter.a.process.required", "true")
				f.write("README", "hi\n") // same content, new mtime: status re-cleans it
				f.recordedWithout(marker)
			})
		}
	}
}

// git -c can't name such a driver, so the worktree isn't snapshotted.
func TestFilterDriverWithEqualsSignIsNotRun(t *testing.T) {
	isolateConfig(t, "")
	f := newFixture(t)
	f.commit(map[string]string{".gitattributes": "README filter=a=b\n", "README": "hi\n"})
	marker, cmd := ran(t, "cat")
	f.git(f.repo.Root, "config", "filter.a=b.clean", cmd)
	f.write("README", "hi\n")
	_, err := f.store.Take(context.Background(), f.repo)
	if !errors.Is(err, errDriverName) || exists(marker) {
		t.Errorf("Take = %v, command ran: %v; want errDriverName, not run", err, exists(marker))
	}
}

func TestSubmoduleConfigIsNotRun(t *testing.T) {
	isolateConfig(t, "")
	f := newFixture(t)
	f.commit(map[string]string{"README": "hi\n"})
	sub := filepath.Join(f.repo.Root, "sub")
	f.git(f.repo.Root, "init", "-q", "sub")
	f.write("sub/.gitattributes", "f filter=x\n")
	f.write("sub/f", "hi\n")
	f.git(sub, "add", "-A")
	f.git(sub, "commit", "-q", "-m", "c")
	f.git(f.repo.Root, "add", "sub")
	f.git(f.repo.Root, "commit", "-q", "-m", "sub")
	marker, cmd := ran(t, "cat")
	f.git(sub, "config", "filter.x.clean", cmd)
	f.write("sub/f", "hi\n") // same content, new mtime: status re-cleans it
	f.recordedWithout(marker)
}

// partialClone makes the repository claim to be a partial clone that lacks the
// object at spec, and to need cmd to fetch it.
func (f *fixture) partialClone(spec, cmd string) {
	f.t.Helper()
	out, err := exec.Command("git", "-C", f.repo.Root, "rev-parse", spec).Output()
	if err != nil {
		f.t.Fatal(err)
	}
	sha := strings.TrimSpace(string(out))
	for _, kv := range [][2]string{{"core.repositoryformatversion", "1"}, {"extensions.partialClone", "origin"},
		{"remote.origin.url", f.t.TempDir()}, {"remote.origin.promisor", "true"},
		{"remote.origin.uploadpack", cmd}, {"protocol.file.allow", "always"}} {
		f.git(f.repo.Root, "config", kv[0], kv[1])
	}
	if err := os.Remove(filepath.Join(f.repo.Root, ".git", "objects", sha[:2], sha[2:])); err != nil {
		f.t.Fatal(err)
	}
}

func TestMissingTreeIsNotFetched(t *testing.T) {
	isolateConfig(t, "")
	f := newFixture(t)
	f.commit(map[string]string{"d/f": "hi\n"})
	marker, cmd := ran(t, "false")
	f.partialClone("HEAD:d", cmd)
	os.Remove(filepath.Join(f.repo.Root, ".git", "index"))
	if _, err := f.store.Take(context.Background(), f.repo); err == nil {
		t.Error("Take succeeded without the tree")
	}
	if exists(marker) {
		t.Error("git ran the remote's upload-pack")
	}
}

// Without the file's content before the command, all of it would seem authored.
func TestFileMissingFromPartialCloneIsNotCredited(t *testing.T) {
	isolateConfig(t, "")
	f := newFixture(t)
	f.commit(map[string]string{"old.go": "package old\n"})
	pre, err := f.store.Take(context.Background(), f.repo)
	if err != nil {
		t.Fatal(err)
	}
	marker, cmd := ran(t, "false")
	f.partialClone("HEAD:old.go", cmd)
	f.write("old.go", "package old\n\nfunc A() {}\n")
	f.write("new.go", "package x\n")
	changes, err := f.store.Changes(context.Background(), f.repo, pre)
	if !errors.Is(err, errMissingBlob) {
		t.Errorf("Changes = %v, want errMissingBlob", err)
	}
	if len(changes) != 1 || changes[0].Path != "new.go" {
		t.Errorf("changes = %+v, want new.go's only", changes)
	}
	if exists(marker) {
		t.Error("git ran the remote's upload-pack")
	}
}

// The user's own filters are off too: Git LFS, for one, runs the
// lfs.extension commands that a repository sets.
func TestUsersFilterIsNotRun(t *testing.T) {
	marker, cmd := ran(t, "cat")
	isolateConfig(t, "[filter \"up\"]\n\tclean = \""+cmd+"\"\n\trequired = true\n")
	f := newFixture(t)
	f.commit(map[string]string{"README": "hi\n", ".gitattributes": "README filter=up\n"})
	f.write("README", "hi\n") // same content, new mtime: status re-cleans it
	f.recordedWithout(marker)
}

// With filters off, files in Git LFS can look modified when they aren't. git
// has a pointer in their place, so their lines aren't the command's.
func TestLFSFilesAreNotCredited(t *testing.T) {
	isolateConfig(t, "")
	const pointer = "version https://git-lfs.github.com/spec/v1\noid sha256:0\nsize 4\n"
	f := newFixture(t)
	f.commit(map[string]string{"old.csv": pointer})
	got := f.run(func() {
		f.commit(map[string]string{"pulled.csv": pointer})
		f.write("old.csv", "a,b\n")
		f.write("pulled.csv", "c,d\n")
		f.write("new.go", "package x\n")
	})
	check(t, got, map[string][]string{"new.go": {"package x"}})
}

func TestBuiltInFsmonitorStaysOn(t *testing.T) {
	for config, want := range map[string]string{
		"":                               "false",
		"[core]\n\tfsmonitor = true\n":   "true",
		"[core]\n\tfsmonitor\n":          "true",
		"[core]\n\tfsmonitor = a-hook\n": "false",
	} {
		isolateConfig(t, config)
		opts, err := noCommands(context.Background(), newFixture(t).repo.Root)
		if want := []string{"-c", "core.fsmonitor=" + want}; err != nil || !reflect.DeepEqual(opts, want) {
			t.Errorf("%q: %q, %v; want %q", config, opts, err, want)
		}
	}
}
