package cmd

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/config"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/fslock"
	"github.com/swarmia/swarmia-cli/internal/launcher"
)

// check is the outcome of one environment check.
type check struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // checkOK, checkWarn, checkFail or checkSkip
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
	path    string // the file a codex-trust check is about
}

const (
	checkOK   = "ok"
	checkWarn = "warn"
	checkFail = "fail"
	checkSkip = "skip"
)

// envInput is what the environment checks look at.
type envInput struct {
	// projectDir is where the agent starts: Claude Code reads project
	// settings there. repoRoot is its repository's root, "" outside one.
	projectDir string
	repoRoot   string
	// fromAgent is set when Claude Code runs the checks ($CLAUDE_PROJECT_DIR
	// is set), so projectDir is where it started.
	fromAgent bool
	stateDir  string // the event log's directory
	cfg       config.Config
	cfgErr    error
	offline   bool
}

func environmentChecks(env envInput) []check {
	if !env.fromAgent && env.repoRoot != "" && !claudeProjectHooks(env.projectDir) {
		// A terminal in a subdirectory with no hooks of its own says nothing about where the agent
		// starts, so check the root's hooks. monorepoChecks covers sessions started in subprojects.
		env.projectDir = env.repoRoot
	}
	var out []check
	hooks, versions := hookChecks(env)
	out = append(out, hooks...)
	out = append(out, versionUpgradeChecks(env.stateDir, versions)...)
	out = append(out, codexTrustChecks(env)...)
	out = append(out, monorepoChecks(env)...)
	out = append(out, stateDirChecks(env.stateDir)...)
	if c, ok := filesystemCheck(env.repoRoot); ok {
		out = append(out, c)
	}
	out = append(out, endpointCheck(env))
	return out
}

// claudeProjectHooks reports whether Claude Code's project or local settings
// in dir run swarmia-cli's log-hook.
func claudeProjectHooks(dir string) bool {
	for _, path := range agent.ClaudeCode.ProjectHooksFiles(dir, "") {
		if hooksFileRunsLogHook(path) {
			return true
		}
	}
	return false
}

// hookFile is a settings file that may hold swarmia-cli's hooks.
type hookFile struct {
	agent *agent.Agent
	scope agent.Scope
	path  string
	// inactive says why its hooks don't run for sessions started in the
	// project directory, or is "".
	inactive string
}

// hookFiles lists the settings files whose hooks run, or might be expected
// to run, for sessions started in env.projectDir.
func hookFiles(env envInput) []hookFile {
	var out []hookFile
	for _, ag := range agent.All {
		for _, path := range ag.ProjectHooksFiles(env.projectDir, env.repoRoot) {
			out = append(out, hookFile{agent: ag, scope: scopeOf(ag, env.projectDir, path), path: path})
		}
		if ag == agent.ClaudeCode && env.repoRoot != "" && !samePath(env.repoRoot, env.projectDir) {
			for _, path := range ag.ProjectHooksFiles(env.repoRoot, env.repoRoot) {
				out = append(out, hookFile{agent: ag, scope: scopeOf(ag, env.repoRoot, path), path: path,
					inactive: "Claude Code reads project settings only from the directory it starts in, " +
						displayPath(env.repoRoot, env.projectDir) + ", not the repository root"})
			}
		}
		if path, err := ag.HooksFile(env.projectDir, agent.ScopeUser); err == nil {
			out = append(out, hookFile{agent: ag, scope: agent.ScopeUser, path: path})
		}
	}
	return out
}

func scopeOf(ag *agent.Agent, dir, path string) agent.Scope {
	if p, err := ag.HooksFile(dir, agent.ScopeLocal); err == nil && p == path {
		return agent.ScopeLocal
	}
	return agent.ScopeProject
}

func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b) || sameFile(a, b)
}

// distinctLogHookCommands are the distinct commands in a settings file that
// run swarmia-cli's log-hook. A missing file has none.
func distinctLogHookCommands(path string) ([]string, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	doc, err := readJSONObject(path)
	if err != nil {
		return nil, err
	}
	var out []string
	hooks, _ := doc["hooks"].(map[string]any)
	for _, groups := range hooks {
		gs, _ := groups.([]any)
		for _, g := range gs {
			gm, _ := g.(map[string]any)
			for _, h := range asSlice(gm, "hooks") {
				if c := hookCommand(h); runsSwarmia(c, "log-hook") && !slices.Contains(out, c) {
					out = append(out, c)
				}
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// hookChecks checks that every swarmia-cli hook for the project runs a
// swarmia-cli that exists and works. It also returns the versions the active
// hooks run.
func hookChecks(env envInput) ([]check, []string) {
	var out []check
	var versions []string
	active := map[*agent.Agent]bool{}  // has hooks that run for the project
	project := map[*agent.Agent]bool{} // ... at project or local scope
	user := map[*agent.Agent]bool{}    // has user-scope hooks
	logging := map[*agent.Agent][]loggingHook{}
	files := hookFiles(env)
	for _, f := range files {
		switch {
		case f.inactive != "":
		case f.scope == agent.ScopeUser:
			user[f.agent] = user[f.agent] || hooksFileRunsLogHookAtAll(f.path)
		default:
			project[f.agent] = project[f.agent] || hooksFileLogs(f.path, binaryOnPath)
		}
	}
	for _, f := range files {
		cmds, err := distinctLogHookCommands(f.path)
		where := f.agent.Title + " " + string(f.scope) + " hooks (" + displayPath(env.repoRoot, f.path) + ")"
		if err != nil {
			out = append(out, check{Name: "hooks", Status: checkFail, Message: where + ": can't read: " + homeRelative(err.Error()),
				Hint: f.agent.Title + " can't run hooks from a file it can't parse either."})
			continue
		}
		for _, c := range cmds {
			if f.inactive != "" {
				if project[f.agent] || user[f.agent] {
					continue // other hooks run instead
				}
				status := checkWarn
				if env.fromAgent {
					status = checkFail
				}
				out = append(out, check{Name: "hooks", Status: status, Message: where + ": don't run for a session started here: " + f.inactive,
					Hint: "Start the agent from the repository root, or install the hooks at user scope: `swarmia-cli install --scope user`."})
				break
			}
			if f.scope == agent.ScopeUser && strings.Contains(c, skipIfProjectHooksFlag) && project[f.agent] {
				out = append(out, check{Name: "hooks", Status: checkOK, Message: where + ": stand down here, as the project's own hooks run"})
				continue
			}
			active[f.agent] = true
			if !runsFromPath(c) || binaryOnPath() {
				logging[f.agent] = append(logging[f.agent], loggingHook{displayPath(env.repoRoot, f.path), c})
			}
			chk, ver := hookBinaryCheck(env, f, where, c)
			out = append(out, chk)
			if ver != "" && !slices.Contains(versions, ver) {
				versions = append(versions, ver)
			}
		}
	}
	if len(active) == 0 && len(out) == 0 {
		out = append(out, check{Name: "hooks", Status: checkFail, Message: "no swarmia-cli hooks run for this project, so swarmia-cli doesn't record its sessions",
			Hint: "Run `swarmia-cli install` (see its --scope)."})
	}
	for _, ag := range agent.All {
		if c, ok := loggedTwiceCheck(ag, logging[ag]); ok {
			out = append(out, c)
		}
	}
	return out, versions
}

// loggingHook is a log-hook command that logs for the project, and the file it's in.
type loggingHook struct{ file, command string }

// loggedTwiceCheck warns when more than one of an agent's hook commands logs for the project, so
// each event is logged once by each. Claude Code runs identical commands once.
func loggedTwiceCheck(ag *agent.Agent, hooks []loggingHook) (check, bool) {
	var seen, files []string
	for _, h := range hooks {
		key := h.file + "\x00" + h.command
		if ag == agent.ClaudeCode {
			key = h.command
		}
		if slices.Contains(seen, key) {
			continue
		}
		seen = append(seen, key)
		if !slices.Contains(files, h.file) {
			files = append(files, h.file)
		}
	}
	if len(seen) < 2 {
		return check{}, false
	}
	times := fmt.Sprintf("%d times", len(seen))
	if len(seen) == 2 {
		times = "twice"
	}
	return check{Name: "hooks", Status: checkWarn,
		Message: fmt.Sprintf("%s: %d hooks run swarmia-cli log-hook (%s), so every event is logged %s",
			ag.Title, len(seen), strings.Join(files, ", "), times),
		Hint: "Keep one of them and remove the others."}, true
}

// hookTarget is the swarmia-cli a hook command runs.
type hookTarget struct {
	path   string // "" if it can't be found
	shown  string // how to show it: relative to the repository or home
	onPath bool   // found by name on $PATH
	inRepo bool   // relative to the repository, quietly skipped if missing
}

var (
	claudeRelRe = regexp.MustCompile(`\$\{?CLAUDE_PROJECT_DIR\}?"?/([^"\s]+)`)
	codexRelRe  = regexp.MustCompile(`\$d/([^"\s]+)"`)
)

// resolveHookCommand finds the swarmia-cli a hook command runs, as the hook
// would from a session started in projectDir.
func resolveHookCommand(command, projectDir string) hookTarget {
	if rest, ok := strings.CutPrefix(command, onPathCommand(binaryName, "")); ok {
		command = binaryName + " " + rest
	}
	if m := claudeRelRe.FindStringSubmatch(command); m != nil {
		return hookTarget{path: filepath.Join(projectDir, filepath.FromSlash(m[1])), shown: m[1], inRepo: true}
	}
	if m := codexRelRe.FindStringSubmatch(command); m != nil {
		// As codexRootedCommand: the nearest directory up from where the hook runs.
		for d := projectDir; ; d = filepath.Dir(d) {
			if p := filepath.Join(d, filepath.FromSlash(m[1])); isExecutable(p) {
				return hookTarget{path: p, shown: m[1], inRepo: true}
			}
			if filepath.Dir(d) == d {
				return hookTarget{shown: m[1], inRepo: true}
			}
		}
	}
	word := firstShellWord(command)
	if rest, ok := strings.CutPrefix(word, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			word = filepath.Join(home, rest)
		}
	}
	if rest, ok := strings.CutPrefix(word, "$HOME/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			word = filepath.Join(home, rest)
		}
	}
	if !strings.ContainsRune(word, '/') {
		found, err := exec.LookPath(word)
		if err != nil {
			return hookTarget{shown: word, onPath: true}
		}
		abs, _ := filepath.Abs(found)
		return hookTarget{path: abs, shown: displayPath("", abs), onPath: true}
	}
	return hookTarget{path: word, shown: displayPath("", word)}
}

// firstShellWord is the first word of a sh command: unquoted up to a space,
// or single-quoted as shellQuote writes it.
func firstShellWord(command string) string {
	command = strings.TrimSpace(command)
	var b strings.Builder
	for i := 0; i < len(command); i++ {
		switch c := command[i]; {
		case c == '\'':
			end := strings.IndexByte(command[i+1:], '\'')
			if end < 0 {
				b.WriteString(command[i+1:])
				return b.String()
			}
			b.WriteString(command[i+1 : i+1+end])
			i += end + 1
		case c == '"':
			end := strings.IndexByte(command[i+1:], '"')
			if end < 0 {
				b.WriteString(command[i+1:])
				return b.String()
			}
			b.WriteString(command[i+1 : i+1+end])
			i += end + 1
		case c == ' ' || c == '\t':
			return b.String()
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// shellActivatedDirs are parts of a path that a shell's start-up files put on
// $PATH, which a hook's shell may not have.
var shellActivatedDirs = []string{"/mise/", "/.asdf/", "/.nvm/", "/.volta/", "/.local/share/fnm/"}

// hookBinaryCheck checks the swarmia-cli the hook command c, in f, runs, and
// returns its version ("" if unknown).
func hookBinaryCheck(env envInput, f hookFile, where, c string) (check, string) {
	t := resolveHookCommand(c, env.projectDir)
	fail := func(msg, hint string) (check, string) {
		return check{Name: "hooks", Status: checkFail, Message: where + ": " + msg, Hint: hint}, ""
	}
	switch {
	case !t.inRepo && !strings.Contains(filepath.Base(t.shown), "swarmia"):
		// Don't show the command: it may set a token.
		return check{Name: "hooks", Status: checkSkip, Message: where + ": not checked: doctor can't tell which swarmia-cli its command runs"}, ""
	case t.inRepo && !isExecutable(t.path):
		hint := "Reinstall the hooks with `swarmia-cli install`."
		switch {
		case strings.HasPrefix(t.shown, "node_modules/"):
			hint = "Install the repository's npm dependencies (for example `pnpm install` or `npm install`)."
		case t.shown == launcher.Path:
			hint = "Check out the launcher, or write it with `swarmia-cli install --launcher`."
		case t.shown == binaryName:
			hint = "Build swarmia-cli at the repository root."
		}
		return fail(t.shown+" isn't in the repository, so the hooks quietly do nothing", hint)
	case t.path == "":
		return fail("run "+t.shown+" from $PATH, which doesn't have it in this shell",
			"Install swarmia-cli on $PATH, or reinstall the hooks with an absolute path: `swarmia-cli install --scope local` or `--scope user`.")
	case !isExecutable(t.path):
		return fail(t.shown+" doesn't exist or isn't executable", "Reinstall the hooks with `swarmia-cli install`.")
	}
	ver, pending := binaryVersion(t.path)
	msg := where + ": run " + t.shown
	if ver != "" {
		msg += " " + ver
	}
	chk := check{Name: "hooks", Status: checkOK, Message: msg}
	if pending {
		switch state, detail := launcherDownload(ver); state {
		case "failed":
			return fail(fmt.Sprintf("run %s, whose download of swarmia-cli %s failed: %s", t.shown, ver, detail),
				"Hooks record nothing until it succeeds; they retry every 10 minutes. Run `"+t.shown+" version` to see the error.")
		case "running":
			chk.Message += " (the launcher is downloading it)"
		default:
			chk.Message += " (the launcher downloads it on first use)"
		}
	}
	switch {
	case t.onPath && containsAny(t.path, shellActivatedDirs):
		chk.Status = checkWarn
		chk.Message += ", found by name on $PATH in " + displayPath("", filepath.Dir(t.path))
		chk.Hint = "That directory is on $PATH only where your shell's start-up files add it, which an agent started from an IDE or the Dock may not run. " +
			"Install the hooks with an absolute path: `swarmia-cli install --scope local` or `--scope user`."
	case strings.Contains(t.path, "/mise/installs/") && !strings.Contains(t.path, "/latest/"),
		strings.Contains(t.path, "/Cellar/"):
		chk.Status = checkWarn
		chk.Message += ", by a path that names one installed version"
		chk.Hint = "Upgrading swarmia-cli can remove that path. Reinstall the hooks (`swarmia-cli install --scope local` or `--scope user`) to use one that survives upgrades."
	}
	if older, ok := compareVersions(ver, version); ok && older < 0 && chk.Status == checkOK {
		chk.Status = checkWarn
		chk.Message += ", older than this swarmia-cli " + version
		switch {
		case strings.Contains(t.path, "node_modules/"):
			chk.Hint = "Upgrade the repository's @swarmia/cli dependency, or run your package manager's install if it's already upgraded."
		case pending || launcher.PinnedVersion(readHead(t.path)) != "":
			chk.Hint = "Upgrade the launcher with `swarmia-cli install --launcher`, and commit it."
		default:
			chk.Hint = "Upgrade it, or reinstall the hooks to point at this one."
		}
	}
	return chk, ver
}

func containsAny(s string, parts []string) bool {
	for _, p := range parts {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// readHead is the start of the file at path, enough to tell a launcher.
func readHead(path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, 64<<10))
	return data
}

// binaryVersion is the version of the swarmia-cli at path, as far as doctor
// can tell without running it ("" if it can't). For a launcher, it's the
// pinned version: pending is set when the launcher hasn't downloaded it yet.
func binaryVersion(path string) (ver string, pending bool) {
	if pinned := launcher.PinnedVersion(readHead(path)); pinned != "" {
		cache, err := launcher.CacheDir()
		return pinned, err != nil || !isExecutable(filepath.Join(cache, pinned, binaryName))
	}
	if self, err := os.Executable(); err == nil && sameFile(path, self) {
		return version, false
	}
	return npmPackageVersion(path), false
}

// npmPackageVersion is the version in the package.json of the @swarmia/cli
// package whose bin/ holds path, or "".
func npmPackageVersion(path string) string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Base(filepath.Dir(real)) != "bin" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(real)), "package.json"))
	if err != nil {
		return ""
	}
	var pkg struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if json.Unmarshal(data, &pkg) != nil || pkg.Name != "@swarmia/cli" {
		return ""
	}
	return pkg.Version
}

// launcherDownload says how the launcher's download of ver went: "running",
// "failed" with what it logged, or "" if it hasn't started one. A download
// logs next to the version's cache directory, and removes the log when it
// succeeds. A failed one usually ends the log with its own "swarmia-cli: "
// message; a log left longer than the launcher's lock lasts means it failed
// or was stopped either way.
func launcherDownload(ver string) (state, detail string) {
	cache, err := launcher.CacheDir()
	if err != nil {
		return "", ""
	}
	log := filepath.Join(cache, ver) + ".log"
	fi, err := os.Stat(log)
	if err != nil {
		return "", ""
	}
	data, err := os.ReadFile(log)
	if err != nil {
		return "failed", "its log can't be read: " + homeRelative(err.Error())
	}
	text := strings.TrimSpace(string(data))
	lines := strings.Split(text, "\n")
	switch {
	case strings.HasPrefix(lines[len(lines)-1], "swarmia-cli: "):
	case time.Since(fi.ModTime()) <= launcherLockExpiry:
		return "running", ""
	case text == "":
		return "failed", "it stopped without saying why"
	}
	return "failed", truncate(homeRelative(strings.Join(lines, " ")), 300)
}

// launcherLockExpiry is how long a launcher keeps a download's lock, so no
// other hook starts one.
const launcherLockExpiry = 10 * time.Minute

var releaseVersionRe = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)`)

// compareVersions compares two release versions (1.2.3, v1.2.3, or a build
// after one, 1.2.3-4-gabcdef) by their numbers: -1, 0 or 1. ok is false
// unless both are release versions.
func compareVersions(a, b string) (int, bool) {
	ma, mb := releaseVersionRe.FindStringSubmatch(a), releaseVersionRe.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return 0, false
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(ma[i])
		y, _ := strconv.Atoi(mb[i])
		if x != y {
			if x < y {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

// versionUpgradeChecks reports what Swarmia said about upgrading the versions
// the hooks run.
func versionUpgradeChecks(stateDir string, versions []string) []check {
	var out []check
	for _, v := range versions {
		u, ok := deliver.UpgradeFor(stateDir, v)
		if !ok {
			continue
		}
		c := check{Name: "upgrade", Status: checkWarn, Message: fmt.Sprintf("Swarmia asks swarmia-cli %s to be upgraded: %s", v, u.Message)}
		if u.Required {
			c.Status = checkFail
			c.Message = fmt.Sprintf("Swarmia no longer accepts sessions from swarmia-cli %s, so none are sent until it's upgraded: %s", v, u.Message)
		}
		out = append(out, c)
	}
	return out
}

// codexTrustChecks warns about swarmia-cli hooks Codex skips because they
// aren't trusted.
func codexTrustChecks(env envInput) []check {
	var out []check
	for _, path := range codexHooksFiles(env.repoRoot) {
		untrusted, err := untrustedCodexHooks(path)
		if err != nil {
			out = append(out, check{Name: "codex-trust", Status: checkWarn, path: path,
				Message: "can't tell whether Codex trusts the hooks in " + displayPath(env.repoRoot, path) + ": " + homeRelative(err.Error())})
			continue
		}
		if len(untrusted) == 0 {
			continue
		}
		out = append(out, check{Name: "codex-trust", Status: checkWarn, path: path,
			Message: fmt.Sprintf("Codex skips %d swarmia-cli hook(s) in %s until you trust them", len(untrusted), displayPath(env.repoRoot, path)),
			Hint:    "Run /hooks in Codex and approve them, or `swarmia-cli install --trust`."})
	}
	return out
}

// projectMarkers are files or directories that make a directory look like a
// project of its own, where someone may start a coding agent.
var projectMarkers = []string{".claude", "package.json", "go.mod", "pyproject.toml", "Cargo.toml", "pom.xml",
	"build.gradle", "build.gradle.kts", "Gemfile", "composer.json"}

// skippedDirs aren't searched for subprojects.
var skippedDirs = []string{"node_modules", "vendor", "dist", "build", "target", "testdata", "third_party"}

const (
	subprojectDepth   = 3
	subprojectMaxDirs = 2000
)

// subprojects lists the directories below root, a few levels deep, that look
// like projects of their own (see projectMarkers), relative to root.
func subprojects(root string) []string {
	var out []string
	type dir struct {
		rel   string
		depth int
	}
	queue, visited := []dir{{".", 0}}, 0
	for len(queue) > 0 && visited < subprojectMaxDirs {
		d := queue[0]
		queue = queue[1:]
		visited++
		entries, err := os.ReadDir(filepath.Join(root, d.rel))
		if err != nil {
			continue
		}
		if d.depth > 0 && slices.ContainsFunc(entries, func(e os.DirEntry) bool { return slices.Contains(projectMarkers, e.Name()) }) {
			out = append(out, filepath.ToSlash(d.rel))
		}
		if d.depth == subprojectDepth {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || slices.Contains(skippedDirs, e.Name()) {
				continue
			}
			queue = append(queue, dir{filepath.Join(d.rel, e.Name()), d.depth + 1})
		}
	}
	slices.Sort(out)
	return out
}

// monorepoChecks warns when Claude Code's hooks are only in the repository
// root's project settings and the repository has subprojects: a session
// started in one of them isn't recorded.
func monorepoChecks(env envInput) []check {
	if env.repoRoot == "" || !samePath(env.repoRoot, env.projectDir) {
		return nil // hookChecks says whether hooks run where it was started
	}
	ag := agent.ClaudeCode
	if user, err := ag.HooksFile(env.repoRoot, agent.ScopeUser); err == nil && hooksFileRunsLogHookAtAll(user) {
		return nil
	}
	rootHooks := false
	for _, path := range ag.ProjectHooksFiles(env.repoRoot, env.repoRoot) {
		rootHooks = rootHooks || hooksFileRunsLogHook(path)
	}
	if !rootHooks {
		return nil
	}
	var uncovered []string
	for _, sub := range subprojects(env.repoRoot) {
		covered := false
		for _, path := range ag.ProjectHooksFiles(filepath.Join(env.repoRoot, filepath.FromSlash(sub)), env.repoRoot) {
			covered = covered || hooksFileRunsLogHook(path)
		}
		if !covered {
			uncovered = append(uncovered, sub)
		}
	}
	if len(uncovered) == 0 {
		return nil
	}
	examples := strings.Join(uncovered[:min(len(uncovered), 3)], ", ")
	if len(uncovered) > 3 {
		examples += fmt.Sprintf(" and %d more", len(uncovered)-3)
	}
	return []check{{Name: "monorepo", Status: checkWarn,
		Message: "Claude Code's hooks are only in the repository root's project settings, and it has subprojects (" + examples +
			"). Claude Code reads project settings only from the directory it starts in, so swarmia-cli doesn't record sessions started in a subproject.",
		Hint: "Start Claude Code from the repository root, or install the hooks at user scope: `swarmia-cli install --scope user`."}}
}

// hooksFileRunsLogHookAtAll reports whether a settings file runs
// swarmia-cli's log-hook in any way, including one that stands down for
// project hooks.
func hooksFileRunsLogHookAtAll(path string) bool {
	cmds, err := distinctLogHookCommands(path)
	return err == nil && len(cmds) > 0
}

// stateDirChecks checks that the state directory, or the directory it will be
// created in, is writable, that file locks work in it, and that no one else
// can write to it.
func stateDirChecks(dir string) []check {
	shown := displayPath("", dir)
	probe, note := dir, ""
	for !dirExists(probe) {
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe, note = parent, " (not created yet; the first hook creates it)"
	}
	f, err := os.CreateTemp(probe, ".doctor-*")
	if err != nil {
		return []check{{Name: "state-dir", Status: checkFail, Message: "can't write to " + displayPath("", probe) + ": " + homeRelative(err.Error()),
			Hint: "Hooks record nothing while they can't write there. Fix its permissions, or set $SWARMIA_STATE_DIR to a writable directory where the agent starts."}}
	}
	defer os.Remove(f.Name())
	defer f.Close()
	out := []check{lockCheck(f)}
	out[0].Message = shown + note + ": " + out[0].Message
	if dirExists(dir) {
		// A command run as another user, such as root, can leave these behind.
		var err error
		if g, e := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_WRONLY|os.O_APPEND, 0); e == nil {
			g.Close()
		} else if !errors.Is(e, os.ErrNotExist) {
			err = e
		}
		if sessions := filepath.Join(dir, "sessions"); err == nil && dirExists(sessions) {
			if g, e := os.CreateTemp(sessions, ".doctor-*"); e == nil {
				g.Close()
				os.Remove(g.Name())
			} else {
				err = e
			}
		}
		if err != nil {
			out = append(out, check{Name: "state-dir", Status: checkFail, Message: shown + ": " + homeRelative(err.Error()),
				Hint: "Hooks and runs fail while they can't write there. Make its files yours again (chown)."})
		}
		if who := othersCanWrite(dir); who != "" {
			out = append(out, check{Name: "state-dir-permissions", Status: checkWarn,
				Message: shown + ": " + who,
				Hint:    "Others could change what is recorded and sent for you. Make it writable only by you (chmod 700), or use a directory that is."})
		}
	}
	return out
}

// lockCheck checks that an exclusive lock on f keeps another descriptor of
// the same file from taking it, as hooks and runs in other processes rely on.
func lockCheck(f *os.File) check {
	fail := func(msg string) check {
		return check{Name: "state-dir", Status: checkFail, Message: msg,
			Hint: "Hooks running at the same time can then corrupt the log. Set $SWARMIA_STATE_DIR, where the agent starts, to a directory on a local disk."}
	}
	unlock, ok, err := fslock.TryLock(f)
	if err != nil {
		return fail(fmt.Sprintf("writable, but file locks fail: %v", err))
	}
	if !ok {
		return fail("writable, but a new file can't be locked")
	}
	defer unlock()
	g, err := os.Open(f.Name())
	if err != nil {
		return fail("writable, but a file written there can't be read back: " + homeRelative(err.Error()))
	}
	defer g.Close()
	unlock2, ok, err := fslock.TryLock(g)
	if err != nil {
		return fail(fmt.Sprintf("writable, but file locks fail: %v", err))
	}
	if ok {
		unlock2()
		return fail("writable, but file locks aren't exclusive")
	}
	return check{Name: "state-dir", Status: checkOK, Message: "writable, and file locks work"}
}

// filesystemCheck warns when the repository is on a network filesystem, or
// on Windows' disk through WSL, where every file access is slow. ok is false
// when there's nothing to say.
func filesystemCheck(root string) (check, bool) {
	if root == "" {
		return check{}, false
	}
	kind := slowFilesystem(root)
	if kind == "" {
		return check{}, false
	}
	return check{Name: "filesystem", Status: checkWarn,
		Message: "the repository is on " + kind + ", where every file access is slow",
		Hint:    "Snapshots of shell commands may then run over their time budget, and their edits go unrecorded. A clone on a local disk avoids that."}, true
}

// endpointTimeout limits the reachability check.
const endpointTimeout = 5 * time.Second

// endpointCheck checks that the endpoint answers, through the proxy the
// environment configures: one request without the token.
func endpointCheck(env envInput) check {
	c := check{Name: "endpoint"}
	switch {
	case env.cfgErr != nil:
		c.Status, c.Message = checkFail, "endpoint not checked: the configuration can't be read: "+homeRelative(env.cfgErr.Error())
		return c
	case env.cfg.Token == "":
		return check{Name: "token", Status: checkFail, Message: "no token is configured, so swarmia-cli doesn't send sessions to Swarmia",
			Hint: "Create an API token with the swarmia-cli scope in Swarmia's settings (API tokens), and add it to " +
				"`.swarmia.json` at the repository root, which your team can commit: {\"token\": \"swm_cli_…\"}. " +
				"For yourself only, put it in ~/.config/swarmia/config.json or $SWARMIA_TOKEN instead."}
	case env.offline:
		c.Status, c.Message = checkSkip, "endpoint not checked (--offline)"
		return c
	}
	return probeEndpoint(env.cfg.Endpoint, endpointTimeout)
}

// probeEndpoint makes one HEAD request to endpoint and describes the outcome.
func probeEndpoint(endpoint string, timeout time.Duration) check {
	c := check{Name: "endpoint"}
	req, err := http.NewRequest(http.MethodHead, endpoint, nil)
	if err != nil {
		c.Status, c.Message = checkFail, "invalid endpoint: "+err.Error()
		return c
	}
	req.Header.Set("User-Agent", "swarmia-cli/"+version)
	via := ""
	if proxy, err := http.ProxyFromEnvironment(req); err == nil && proxy != nil {
		via = " via proxy " + (&url.URL{Scheme: proxy.Scheme, Host: proxy.Host}).String()
	}
	client := &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusProxyAuthRequired {
			c.Status, c.Message = checkFail, req.URL.Host+via+": the proxy asks for authentication (HTTP 407)"
			c.Hint = "swarmia-cli doesn't authenticate to proxies other than with credentials in $HTTPS_PROXY."
			return c
		}
		host := req.URL.Host + via
		switch code := resp.StatusCode; {
		case code < 300, code == http.StatusUnauthorized, code == http.StatusNotFound, code == http.StatusMethodNotAllowed:
			c.Status, c.Message = checkOK, "connected to "+host
		case code < 400:
			c.Status, c.Message = checkWarn, fmt.Sprintf("%s redirects to %s (HTTP %d)", host, resp.Header.Get("Location"), code)
			c.Hint = "Swarmia's endpoint doesn't redirect: a proxy or a captive portal may be in the way."
		default:
			c.Status, c.Message = checkWarn, fmt.Sprintf("%s answered HTTP %d", host, code)
			c.Hint = "That may come from a proxy that blocks it rather than from Swarmia."
		}
		return c
	}
	c.Status = checkFail
	c.Message, c.Hint = describeNetError(req.URL.Host+via, err, timeout)
	return c
}

// describeNetError explains a failed request to host.
func describeNetError(host string, err error, timeout time.Duration) (msg, hint string) {
	var verify *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var dns *net.DNSError
	var netErr net.Error
	interception := "A proxy or security software that inspects TLS traffic may be replacing the certificate. " +
		"swarmia-cli trusts the certificates in your system's trust store, or in $SSL_CERT_FILE on Linux. " +
		"Ask your IT team for the proxy's root certificate and add it there."
	switch {
	case errors.As(err, &hostname):
		return host + ": TLS certificate is for another host (" + hostname.Error() + ")", interception
	case errors.As(err, &verify):
		issuer := ""
		if len(verify.UnverifiedCertificates) > 0 {
			issuer = certIssuer(verify.UnverifiedCertificates[0])
		}
		return host + ": TLS certificate isn't trusted" + issuer, interception
	case errors.As(err, &unknown):
		issuer := ""
		if unknown.Cert != nil {
			issuer = certIssuer(unknown.Cert)
		}
		return host + ": TLS certificate isn't trusted" + issuer, interception
	case errors.As(err, &dns):
		return host + ": can't resolve " + dns.Name, "Check your network connection and DNS."
	case errors.As(err, &netErr) && netErr.Timeout():
		return fmt.Sprintf("%s: no answer within %v", host, timeout), "A firewall may block outbound connections to it (TCP port 443)."
	}
	return host + ": " + homeRelative(err.Error()), "A firewall may block outbound connections to it (TCP port 443)."
}

func certIssuer(cert *x509.Certificate) string {
	name := cert.Issuer.CommonName
	if len(cert.Issuer.Organization) > 0 {
		name = strings.Join(cert.Issuer.Organization, ", ")
		if cert.Issuer.CommonName != "" {
			name += " (" + cert.Issuer.CommonName + ")"
		}
	}
	if name == "" {
		return ""
	}
	return " (issued by " + name + ")"
}

// homeRelative abbreviates the home directory to ~ in s.
func homeRelative(s string) string {
	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		s = strings.ReplaceAll(s, home, "~")
	}
	return s
}
