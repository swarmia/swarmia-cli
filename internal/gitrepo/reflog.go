package gitrepo

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// createdHere matches HEAD reflog messages of operations that create a commit
// in this checkout: commits (including amends), rebase and pull --rebase
// picks, cherry-picks, reverts and applied patches. Entries that only move HEAD
// to commits made elsewhere — checkout, reset, fast-forward pulls and merges,
// rebase start/finish — don't match.
var createdHere = regexp.MustCompile(`^(commit( \((initial|amend|merge)\))?|(rebase|pull --rebase)( -i| --interactive)? \((pick|reword|edit|squash|fixup)\)|cherry-pick|revert|am):`)

// CommitsCreatedByWorktree returns the commits created on this machine since
// the given time, by the worktree whose HEAD reflog shows it was created there,
// keyed by the worktree's git directory as WorktreeKey gives it. A commit
// rebased or cherry-picked into another worktree is created in both. Reflogs
// expire (90 days by default) and are local to a clone, so this complements
// rather than replaces other ways of finding one's commits. Reftable
// repositories, whose reflogs aren't plain files, yield an empty set.
func (r Repo) CommitsCreatedByWorktree(since time.Time) (map[string]map[string]bool, error) {
	dirs := []string{r.CommonDir}
	wts, _ := filepath.Glob(filepath.Join(r.CommonDir, "worktrees", "*"))
	dirs = append(dirs, wts...)

	byWorktree := map[string]map[string]bool{}
	for _, dir := range dirs {
		f, err := os.Open(filepath.Join(dir, "logs", "HEAD"))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return byWorktree, err
		}
		created := map[string]bool{}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			if sha, at, msg, ok := parseReflogLine(sc.Text()); ok && !at.Before(since) && createdHere.MatchString(msg) {
				created[sha] = true
			}
		}
		f.Close()
		byWorktree[worktreeKey(dir)] = created
	}
	return byWorktree, nil
}

// WorktreeKey identifies the worktree in CommitsCreatedByWorktree's result.
func (r Repo) WorktreeKey() string { return worktreeKey(r.GitDir) }

// worktreeKey spells a git directory the same way however it was reached.
func worktreeKey(dir string) string {
	if c, err := Canonical(dir); err == nil {
		return c
	}
	return filepath.Clean(dir)
}

// parseReflogLine splits "<old> <new> <name> <<email>> <unix time> <tz>\t<msg>".
func parseReflogLine(line string) (newSHA string, at time.Time, msg string, ok bool) {
	head, msg, found := strings.Cut(line, "\t")
	if !found {
		return "", time.Time{}, "", false
	}
	fields := strings.Fields(head)
	if len(fields) < 5 {
		return "", time.Time{}, "", false
	}
	secs, err := strconv.ParseInt(fields[len(fields)-2], 10, 64)
	if err != nil {
		return "", time.Time{}, "", false
	}
	return fields[1], time.Unix(secs, 0), msg, true
}
