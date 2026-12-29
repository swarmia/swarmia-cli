package snapshot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
)

// Snapshots run git in every worktree a session touched, even one the agent
// only read a file in, such as an extracted archive. Its own config can name
// commands for git to run, so what could run one is turned off here.

// gitCommand is a git command in root that fetches no objects missing from a
// partial clone, which runs the remote's upload-pack or a transport.
// GIT_ALLOW_PROTOCOL stops gits that don't know GIT_NO_LAZY_FETCH.
func gitCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
	return cmd
}

// errDriverName means a filter driver can't be turned off with git -c, which
// takes everything after the first "=" as the value.
var errDriverName = errors.New("git config has a filter driver with = in its name")

// noCommands returns the options that keep git status in root from running
// filter drivers and fsmonitor hooks; git's built-in fsmonitor stays on. The
// user's own are off too, as the repository can steer them: Git LFS runs the
// lfs.extension commands it sets, and an fsmonitor hook is often a path in its
// .git/hooks. git config, which this reads them with, runs no commands.
func noCommands(ctx context.Context, root string) ([]string, error) {
	out, err := gitCommand(ctx, root, "config", "--list", "-z").Output()
	if err != nil {
		return nil, err
	}
	fsmonitor := "false"
	var opts []string
	for _, entry := range strings.Split(string(out), "\x00") {
		key, value, hasValue := strings.Cut(entry, "\n")
		if key == "core.fsmonitor" {
			fsmonitor = "false"
			if value == "true" || !hasValue {
				fsmonitor = "true"
			}
			continue
		}
		if !strings.HasPrefix(key, "filter.") || !strings.HasSuffix(key, ".clean") && !strings.HasSuffix(key, ".process") {
			continue
		}
		driver := key[:strings.LastIndex(key, ".")]
		if strings.Contains(driver, "=") {
			return nil, errDriverName
		}
		// git fails on a required driver without a command.
		opts = append(opts, "-c", key+"=", "-c", driver+".required=false")
	}
	return append(opts, "-c", "core.fsmonitor="+fsmonitor), nil
}

// isLFSPointer reports whether a file's content in git is a Git LFS pointer:
// none of the file's own lines are ever committed.
func isLFSPointer(content string) bool {
	return strings.HasPrefix(content, "version https://git-lfs.github.com/spec/")
}
