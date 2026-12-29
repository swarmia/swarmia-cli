package snapshot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// Snapshots run git in every worktree a session touched, even one the agent
// only read a file in, such as an extracted archive. Its own config can name
// commands for git to run, so what could run one is turned off here:
//
//   - core.fsmonitor hooks and filter drivers, by configOverrides
//   - a promisor remote's upload-pack, ssh or other transport, which git runs
//     to fetch a missing object, by gitCommand's environment
//
// The user's own config (global, system or environment) keeps working, so
// files that Git LFS manages are still compared properly.

// gitCommand is a git command in root that fetches no missing objects.
// GIT_ALLOW_PROTOCOL does it for gits that don't know GIT_NO_LAZY_FETCH (2.45).
func gitCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
	return cmd
}

// errDriverName means a filter driver's name can't be overridden with git -c,
// which takes everything after the first "=" as the value.
var errDriverName = errors.New("the worktree's git config has a filter driver with = in its name")

// configOverrides returns the git options that keep git status from running
// commands set in the config of the worktree at root. git config, which it
// reads that with, runs none itself.
func configOverrides(ctx context.Context, root string) ([]string, error) {
	out, err := gitCommand(ctx, root, "config", "--list", "--show-scope", "--includes", "-z").Output()
	if err != nil {
		return nil, err
	}
	return overrides(string(out))
}

// overrides is configOverrides for what git config listed: a scope and a
// "key\nvalue" in turn, each ending in a NUL.
//
// What the repository sets of a filter driver is replaced by the user's setting,
// or by none. An fsmonitor is only kept if it is git's built-in one: even a
// hook in the user's config is often a path in the repository's .git/hooks.
func overrides(list string) ([]string, error) {
	fsmonitor := "false"
	users := map[string]string{}
	drivers := map[string]map[string]bool{} // name → what the repository sets of it
	fields := strings.Split(strings.TrimSuffix(list, "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		scope := fields[i]
		key, value, hasValue := strings.Cut(fields[i+1], "\n")
		if !hasValue {
			value = "true" // as git reads a key without "="
		}
		if key == "core.fsmonitor" {
			fsmonitor = "false"
			if value == "true" {
				fsmonitor = "true"
			}
			continue
		}
		rest, isFilter := strings.CutPrefix(key, "filter.")
		dot := strings.LastIndex(rest, ".")
		if !isFilter || dot < 0 {
			continue
		}
		switch scope {
		case "system", "global", "command":
			users[key] = value
		default:
			name, setting := rest[:dot], rest[dot+1:]
			if setting != "clean" && setting != "process" && setting != "required" {
				continue // git status doesn't use it
			}
			if drivers[name] == nil {
				drivers[name] = map[string]bool{}
			}
			drivers[name][setting] = true
		}
	}
	opts := []string{"-c", "core.fsmonitor=" + fsmonitor}
	names := make([]string, 0, len(drivers))
	for name := range drivers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if strings.Contains(name, "=") {
			return nil, errDriverName
		}
		disabled := false
		for _, setting := range []string{"clean", "process"} {
			if key := "filter." + name + "." + setting; drivers[name][setting] {
				opts = append(opts, "-c", key+"="+users[key])
				disabled = disabled || users[key] == ""
			}
		}
		// git fails on a required driver without a command. An empty process
		// disables the user's clean too, so that counts as well.
		if key := "filter." + name + ".required"; disabled {
			opts = append(opts, "-c", key+"=false")
		} else if drivers[name]["required"] {
			opts = append(opts, "-c", key+"="+users[key]) // empty is false
		}
	}
	return opts, nil
}
