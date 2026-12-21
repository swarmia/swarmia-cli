package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/config"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
	"github.com/swarmia/swarmia-cli/internal/jsonedit"
	"github.com/swarmia/swarmia-cli/internal/launcher"
)

const binaryName = "swarmia-cli"

var (
	installDir    string
	installBinary string
	installDryRun bool
	installScopeF string
	installTrust  bool

	installLauncher        bool
	installLauncherVersion string
)

// skipIfProjectHooksFlag makes a user-scope log-hook stand down in projects
// that wire swarmia-cli themselves, so events aren't logged twice.
const skipIfProjectHooksFlag = "--skip-if-project-hooks"

var installCmd = &cobra.Command{
	Use:   "install",
	Short: "Install Swarmia hooks into supported coding agents found in this repo",
	Long: "install detects which supported coding agents are configured in this repository\n" +
		"(Claude Code, via a .claude directory; Codex, via a .codex directory) and adds\n" +
		"the Swarmia hooks to each one's settings.\n\n" +
		"It is idempotent: hooks already present are left alone, and unrelated settings and\n" +
		"hooks are preserved. Hooks for subcommands that no longer exist (process-logs) are\n" +
		"removed, and swarmia-cli hooks installed without a name (statusMessage) get one.\n\n" +
		"--scope picks the settings file:\n" +
		"  project  .claude/settings.json, .codex/hooks.json — committed, so hooks for\n" +
		"           everyone (default)\n" +
		"  local    .claude/settings.local.json — just you, in this checkout (Claude Code\n" +
		"           only: Codex has no personal per-project hooks file)\n" +
		"  user     ~/.claude/settings.json, ~/.codex/hooks.json — just you, in every\n" +
		"           project and worktree; stands down in projects that have their own\n" +
		"           swarmia-cli hooks\n\n" +
		"For project scope the command used to invoke swarmia-cli is auto-detected: a\n" +
		"swarmia-cli binary at the repo root (handy for local development), then a\n" +
		"launcher at " + launcher.Path + ", then an npm dependency in node_modules, then a\n" +
		"swarmia-cli on your $PATH. For local and user scope it is the absolute path of\n" +
		"the swarmia-cli running this install. Override with --binary.\n\n" +
		"--launcher writes (or upgrades) " + launcher.Path + ", a script to commit that\n" +
		"runs this swarmia-cli version for everyone in the repository, without npm: it\n" +
		"downloads the version's GitHub release on first use, checks it against the\n" +
		"checksums it holds, and caches it in ~/.cache/swarmia/cli. Writing it downloads\n" +
		"the release's checksums.\n\n" +
		"Codex runs a hook only once you have trusted it, normally by approving it with\n" +
		"/hooks inside Codex (each person, for project hooks too). --trust records that\n" +
		"approval for swarmia-cli's Codex hooks in your ~/.codex/config.toml instead.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := installDir
		if dir == "" {
			dir = projectDir()
		}
		scope := agent.Scope(installScopeF)
		if !slices.Contains(agent.Scopes, scope) {
			return fmt.Errorf("unknown --scope %q (want project, local or user)", installScopeF)
		}
		if err := runInstall(cmd.OutOrStdout(), dir, installOpts{
			binaryRef: installBinary, dryRun: installDryRun, scope: scope, trust: installTrust,
			launcher: installLauncher, launcherVersion: installLauncherVersion,
		}); err != nil {
			return err
		}
		if !installDryRun {
			writeInstallChecks(cmd.OutOrStdout(), dir, scope)
		}
		return nil
	},
}

// writeInstallChecks runs doctor's environment checks for the repository in
// dir, where install just wrote hooks at scope, and prints the problems they
// find. They don't fail the install.
func writeInstallChecks(out io.Writer, dir string, scope agent.Scope) {
	// The hooks are installed: a broken check mustn't fail that.
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(out, "\nCouldn't check the setup (%v); run `swarmia-cli doctor`.\n", r)
		}
	}()
	env := envInput{projectDir: dir}
	if repo, err := gitrepo.Find(dir); err == nil {
		env.repoRoot = repo.Root
	}
	if logFile := os.Getenv("SWARMIA_LOG_FILE"); logFile != "" {
		env.stateDir = filepath.Dir(logFile)
	} else if stateDir, err := repoStateDir(dir); err == nil {
		env.stateDir = stateDir
	} else {
		fmt.Fprintf(out, "\nCouldn't check the setup (%v); run `swarmia-cli doctor`.\n", err)
		return
	}
	env.cfg, env.cfgErr = config.Load(configDir(env.repoRoot))
	wrote, _ := agent.Codex.HooksFile(dir, scope)
	var problems []check
	for _, c := range environmentChecks(env) {
		if c.Name == "codex-trust" && wrote != "" && samePath(c.path, wrote) {
			continue // install has just said what Codex trusts there
		}
		if c.Status == checkWarn || c.Status == checkFail {
			problems = append(problems, c)
		}
	}
	if len(problems) == 0 {
		return
	}
	st := stylerFor(out)
	fmt.Fprintln(out, "\n"+st.bold("Problems found (see `swarmia-cli doctor`):"))
	writeChecks(out, st, problems, true)
}

func init() {
	installCmd.Flags().StringVar(&installDir, "dir", "", "repository directory to install into (default: $CLAUDE_PROJECT_DIR or cwd)")
	installCmd.Flags().StringVar(&installBinary, "binary", "", "override the auto-detected command used to invoke swarmia-cli in hooks")
	installCmd.Flags().BoolVar(&installDryRun, "dry-run", false, "report what would change without writing anything")
	installCmd.Flags().StringVar(&installScopeF, "scope", string(agent.ScopeProject), "where to install: project, local or user")
	installCmd.Flags().BoolVar(&installTrust, "trust", false, "trust swarmia-cli's Codex hooks in ~/.codex/config.toml, as approving them with /hooks would")
	installCmd.Flags().BoolVar(&installLauncher, "launcher", false, "write a launcher to commit at "+launcher.Path+" that runs this version, and point project hooks at it")
	installCmd.Flags().StringVar(&installLauncherVersion, "launcher-version", "", "the version the launcher runs (default: this one)")
	rootCmd.AddCommand(installCmd)
}

type installOpts struct {
	binaryRef string
	dryRun    bool
	scope     agent.Scope // "" means project
	trust     bool        // record trust for Codex hooks
	// launcher writes a launcher running launcherVersion (default: this
	// one) for project hooks to use.
	launcher        bool
	launcherVersion string
}

// agentConfig describes how to install into one supported coding agent:
// whether it is used for a scope (ok is false when it isn't, and why explains
// it), how its hooks run a swarmia-cli inside the repository, and the hooks to
// add to its settings. New agents plug in by appending to supportedAgents.
type agentConfig struct {
	*agent.Agent
	detected func(repoDir string, scope agent.Scope) (ok bool, why string)
	// inRepo is a hook command running the swarmia-cli at rel, relative to the
	// repository root, with args. It does nothing, quietly, when there's no
	// swarmia-cli at rel: a fresh clone or worktree has no node_modules yet.
	inRepo func(rel, args string) string
	// legacyInRepo is the command earlier versions wrote for inRepo's, if they
	// differ; install rewrites it to the current one. nil when there's none.
	legacyInRepo func(rel, args string) string
	hooks        []hookSpec
	// activate tells the user what's left to do once hooks are installed at
	// path (and does it, where asked and possible).
	activate func(out io.Writer, path string, opts installOpts) error
}

// binaryRef is how a hook finds swarmia-cli.
type binaryRef struct {
	rel    string // a path relative to the repository root (project scope), or
	cmd    string // a command as is: an absolute path or a name on $PATH
	source string // how it was chosen, for the user
}

// hookChanges counts what an install did (or, in a dry run, would do) to one
// agent's settings.
type hookChanges struct {
	added   int
	updated int
	named   int
	removed int
	guarded int // bare $PATH hooks guarded rather than updated
	// pathHooks: some hook runs swarmia-cli from $PATH; mixedHooks: others
	// run it another way.
	pathHooks, mixedHooks bool
}

func (c hookChanges) changed() bool {
	return c.added > 0 || c.updated > 0 || c.guarded > 0 || c.named > 0 || c.removed > 0
}

// hookStatusMessage names swarmia-cli's hooks: Codex lists hooks by it in
// /hooks ("Unnamed hook" without one), and Claude Code shows it while the
// hook runs.
const hookStatusMessage = "Swarmia: log session activity"

var supportedAgents = []agentConfig{claudeCodeAgent, codexAgent}

func runInstall(out io.Writer, repoDir string, opts installOpts) error {
	scope := opts.scope
	if scope == "" {
		scope = agent.ScopeProject
	}
	ref := binaryRef{cmd: opts.binaryRef, source: "--binary override"}
	if opts.launcher {
		if scope != agent.ScopeProject {
			return fmt.Errorf("--launcher is for project hooks, not --scope %s", scope)
		}
		if opts.binaryRef != "" {
			return errors.New("--launcher and --binary both say how hooks run swarmia-cli; pick one")
		}
		var err error
		if ref, err = writeLauncher(out, repoDir, opts); err != nil {
			return err
		}
	}
	if ref.cmd == "" && ref.rel == "" {
		if scope == agent.ScopeProject {
			ref = detectBinaryRef(repoDir)
		} else {
			ref = executableRef(repoDir, scope)
		}
	}
	fmt.Fprintf(out, "swarmia-cli: %s (%s)\n", ref, ref.source)

	detected := 0
	var pathHooks bool
	var mixedHooks []string
	for _, ag := range supportedAgents {
		path, err := ag.HooksFile(repoDir, scope)
		if noScope := (*agent.NoScopeError)(nil); errors.As(err, &noScope) {
			fmt.Fprintf(out, "%s: %v; use --scope user, skipping\n", ag.Title, err)
			continue
		}
		if err != nil {
			fmt.Fprintf(out, "%s: %v, skipping\n", ag.Title, err)
			continue
		}
		if ok, why := ag.detected(repoDir, scope); !ok {
			fmt.Fprintf(out, "%s: %s, skipping\n", ag.Title, why)
			continue
		}
		detected++
		res, err := installHooks(path, ag.hookCommand(ref, scope), ag.hookRewrites(ref, scope), ag.hooks, opts.dryRun)
		if err != nil {
			return fmt.Errorf("%s: %w", ag.Title, err)
		}
		rel := displayPath(repoDir, path)
		for _, dup := range duplicateHooks(ag.Agent, repoDir, scope) {
			fmt.Fprintf(out, "Warning: %s already runs swarmia-cli log-hook for this project; with both, every event is logged twice. Remove the hooks from one of them.\n",
				displayPath(repoDir, dup))
		}
		pathHooks = pathHooks || res.pathHooks
		if res.mixedHooks {
			mixedHooks = append(mixedHooks, rel)
		}
		if !res.changed() {
			fmt.Fprintf(out, "%s (%s): already configured\n", ag.Title, rel)
		} else {
			verb := "added"
			if opts.dryRun {
				verb = "would add"
			}
			msg := fmt.Sprintf("%s %d hook(s)", verb, res.added)
			if res.updated > 0 {
				msg += fmt.Sprintf(", updated %d hook(s) to the current command", res.updated)
			}
			if res.guarded > 0 {
				msg += fmt.Sprintf(", guarded %d hook(s) that run swarmia-cli from $PATH", res.guarded)
			}
			if res.named > 0 {
				msg += fmt.Sprintf(", named %d hook(s)", res.named)
			}
			if res.removed > 0 {
				msg += fmt.Sprintf(", removed %d obsolete hook(s)", res.removed)
			}
			fmt.Fprintf(out, "%s (%s): %s\n", ag.Title, rel, msg)
		}
		if err := ag.activate(out, path, opts); err != nil {
			return fmt.Errorf("%s: %w", ag.Title, err)
		}
	}

	if detected == 0 {
		fmt.Fprintln(out, "No supported coding agents detected in this repo. Nothing to do.")
	}
	for _, rel := range mixedHooks {
		fmt.Fprintf(out, "Warning: %s runs swarmia-cli from $PATH for some events and another way for others, so where only one works, those events aren't logged.\n"+
			"  Remove its swarmia-cli hooks and run install again.\n", rel)
	}
	if pathHooks && scope == agent.ScopeProject {
		fmt.Fprintln(out, "Warning: project hooks run swarmia-cli from $PATH, so they do nothing for teammates who don't have it there.\n"+
			"  To run one version for everyone, commit a launcher (--launcher) or add @swarmia/cli as an npm devDependency.")
	}
	return nil
}

// duplicateHooks lists the agent's other hooks files that already log this
// project's events, so installing into scope would log every event twice.
// User-scope hooks stand down where a project has its own, so they have none.
func duplicateHooks(ag *agent.Agent, repoDir string, scope agent.Scope) []string {
	if scope == agent.ScopeUser {
		return nil
	}
	var out []string
	for _, other := range agent.Scopes {
		if other == scope {
			continue
		}
		if path, err := ag.HooksFile(repoDir, other); err == nil && hooksFileRunsLogHook(path) {
			out = append(out, path)
		}
	}
	return out
}

// hookCommand is the command the agent's hooks run: log-hook, telling it
// which agent calls, and in user scope to stand down for project hooks.
func (ag agentConfig) hookCommand(ref binaryRef, scope agent.Scope) string {
	args := ag.hookArgs(scope)
	if ref.rel != "" {
		return ag.inRepo(ref.rel, args)
	}
	if ref.onPath() {
		return onPathCommand(ref.cmd, args)
	}
	return ref.cmd + " " + args
}

// onPathCommand runs name, found on $PATH, with args, and does nothing,
// quietly, for someone who doesn't have it there.
func onPathCommand(name, args string) string {
	return "command -v " + name + " >/dev/null 2>&1 || exit 0; exec " + name + " " + args
}

// hookRewrites maps old hook commands to what install rewrites them to. $PATH
// hooks move to the repository's own swarmia-cli if there is one.
func (ag agentConfig) hookRewrites(ref binaryRef, scope agent.Scope) map[string]string {
	args := ag.hookArgs(scope)
	command := ag.hookCommand(ref, scope)
	bare := binaryName + " " + args
	switch {
	case ref.onPath():
		return map[string]string{ref.cmd + " " + args: command}
	case ref.rel != "":
		out := map[string]string{bare: command, onPathCommand(binaryName, args): command}
		if ag.legacyInRepo != nil {
			out[ag.legacyInRepo(ref.rel, args)] = command
		}
		return out
	default:
		return map[string]string{bare: onPathCommand(binaryName, args)}
	}
}

func (ag agentConfig) hookArgs(scope agent.Scope) string {
	args := "log-hook"
	if ag.Agent != agent.ClaudeCode { // the default
		args += " --agent " + ag.Name
	}
	if scope == agent.ScopeUser {
		args += " " + skipIfProjectHooksFlag
	}
	return args
}

func (r binaryRef) String() string {
	if r.rel != "" {
		return "<repo>/" + r.rel
	}
	return r.cmd
}

// onPath reports whether hooks find swarmia-cli by name on $PATH.
func (r binaryRef) onPath() bool {
	return r.rel == "" && r.cmd == binaryName
}

// detectBinaryRef decides how project hooks should invoke swarmia-cli, in
// order of preference: a binary built at the repo root (local development),
// then a committed launcher, then an npm dependency (the @swarmia/cli
// package), then a binary on $PATH (global install).
func detectBinaryRef(repoDir string) binaryRef {
	if isExecutable(filepath.Join(repoDir, binaryName)) {
		return binaryRef{rel: binaryName, source: "local binary at repo root"}
	}
	if isExecutable(filepath.Join(repoDir, filepath.FromSlash(launcher.Path))) {
		return binaryRef{rel: launcher.Path, source: "launcher"}
	}
	if ref, ok := npmLauncherRef(repoDir); ok {
		return ref
	}
	if isExecutable(filepath.Join(repoDir, "node_modules", ".bin", binaryName)) {
		return binaryRef{rel: "node_modules/.bin/" + binaryName, source: "npm dependency (node_modules/.bin)"}
	}
	if _, err := exec.LookPath(binaryName); err == nil {
		return binaryRef{cmd: binaryName, source: "found on $PATH"}
	}
	return binaryRef{cmd: binaryName, source: "not found; assuming it will be on $PATH"}
}

// npmLauncherRef is the repository's @swarmia/cli dependency's launcher, if
// it has one. It's the package's own launcher, not node_modules/.bin: pnpm's
// .bin shim is itself a shell script that forks several processes, doubling the
// cost of every hook. npm and pnpm both provide this path for direct
// dependencies.
func npmLauncherRef(repoDir string) (binaryRef, bool) {
	rel := "node_modules/@swarmia/cli/bin/" + binaryName
	if !isExecutable(filepath.Join(repoDir, filepath.FromSlash(rel))) {
		return binaryRef{}, false
	}
	return binaryRef{rel: rel, source: "npm dependency (@swarmia/cli)"}, true
}

// executableRef is how personal installs (local, user scope) run swarmia-cli:
// the binary that installed them, so it needn't be on $PATH.
func executableRef(repoDir string, scope agent.Scope) binaryRef {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return binaryRef{cmd: binaryName, source: "can't resolve this binary's path; assuming swarmia-cli is on $PATH"}
	}
	return refForExecutable(exe, repoDir, scope)
}

// refForExecutable is the reference to the binary at exe, a real path, for
// hooks in scope: its absolute path, shell-quoted if needed. Run from the
// repository's npm dependency, though, exe is a platform package's binary at
// a path that can change with every upgrade (pnpm's is versioned:
// node_modules/.pnpm/@swarmia+cli-darwin-arm64@0.1.0/…), so hooks run the
// package's launcher instead, which finds whichever version is installed.
// Likewise, run from the repository's launcher, exe is a version in its cache,
// and hooks run the launcher, which runs whichever version it pins.
func refForExecutable(exe, repoDir string, scope agent.Scope) binaryRef {
	root, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		root = repoDir
	}
	ref, ok := binaryRef{}, false
	if strings.HasPrefix(exe, filepath.Join(root, "node_modules")+string(filepath.Separator)) {
		ref, ok = npmLauncherRef(root)
	} else if cache, err := launcher.CacheDir(); err == nil && isUnder(exe, cache) &&
		isExecutable(filepath.Join(root, filepath.FromSlash(launcher.Path))) {
		ref, ok = binaryRef{rel: launcher.Path, source: "launcher"}, true
	}
	if ok {
		if scope == agent.ScopeUser { // for every repository, not just this one
			ref = binaryRef{cmd: shellQuote(filepath.Join(root, filepath.FromSlash(ref.rel))), source: ref.source}
		}
		return ref
	}
	if path := stablePath(exe); path != exe {
		return binaryRef{cmd: shellQuote(path), source: "this swarmia-cli binary, by a path that survives upgrades"}
	}
	return binaryRef{cmd: shellQuote(exe), source: "this swarmia-cli binary"}
}

// stablePath is a path to exe, a real path, that keeps working when
// swarmia-cli is upgraded, or exe itself. Package managers keep each version
// in its own directory and link to the current one: Homebrew from its bin/
// (/opt/homebrew/bin/swarmia-cli → ../Cellar/swarmia-cli/1.2.3/bin/…), mise
// with a latest/ next to the versions
// (…/mise/installs/github-swarmia-swarmia-cli/latest → ./1.2.3). The real
// path is gone after the next upgrade and cleanup; those links aren't.
func stablePath(exe string) string {
	path := exe
	// On $PATH through a link, as with Homebrew. (mise's shims are links to
	// mise itself, so they don't resolve to exe.)
	if found, err := exec.LookPath(binaryName); err == nil {
		if abs, err := filepath.Abs(found); err == nil && sameFile(abs, exe) {
			path = abs
		}
	}
	// In a versioned directory with a latest link beside it, as with mise:
	// the binary's parent, or its grandparent (version/bin/swarmia-cli).
	dir, rest := filepath.Dir(path), filepath.Base(path)
	for range 2 {
		latest := filepath.Join(filepath.Dir(dir), "latest")
		if fi, err := os.Lstat(latest); err == nil && fi.Mode()&os.ModeSymlink != 0 &&
			latest != dir && sameFile(latest, dir) {
			return filepath.Join(latest, rest)
		}
		dir, rest = filepath.Dir(dir), filepath.Join(filepath.Base(dir), rest)
	}
	return path
}

// isUnder reports whether path, a real path, is inside dir.
func isUnder(path, dir string) bool {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return strings.HasPrefix(path, dir+string(filepath.Separator))
}

// sameFile reports whether a and b resolve to the same real path.
func sameFile(a, b string) bool {
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false
	}
	rb, err := filepath.EvalSymlinks(b)
	return err == nil && ra == rb
}

// shellQuote single-quotes s for sh if it needs quoting.
func shellQuote(s string) string {
	if strings.ContainsAny(s, " '\"\\$`") {
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	return s
}

// displayPath shows path relative to repoDir when inside it, else with the home
// directory abbreviated to ~.
func displayPath(repoDir, path string) string {
	if rel, err := filepath.Rel(repoDir, path); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	if home, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(home, path); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.Join("~", rel)
		}
	}
	return path
}

// --- Claude Code -----------------------------------------------------------

var claudeCodeAgent = agentConfig{
	Agent: agent.ClaudeCode,
	detected: func(repoDir string, scope agent.Scope) (bool, string) {
		if scope == agent.ScopeUser {
			return true, "" // its user settings are created as needed
		}
		return dirExists(filepath.Join(repoDir, agent.ClaudeCode.ConfigDir)), "not detected"
	},
	inRepo: func(rel, args string) string {
		return `[ ! -x "${CLAUDE_PROJECT_DIR}/` + rel + `" ] || exec "${CLAUDE_PROJECT_DIR}/` + rel + `" ` + args
	},
	legacyInRepo: func(rel, args string) string { return "${CLAUDE_PROJECT_DIR}/" + rel + " " + args },
	activate: func(out io.Writer, path string, opts installOpts) error {
		if !opts.dryRun {
			fmt.Fprintln(out, "  Reload hooks with /hooks in Claude Code (or start a fresh session) to activate.")
		}
		return nil
	},
	hooks: claudeHookSpecs,
}

// hookSpec is one hook to install: log-hook on an event, under a matcher,
// with a timeout in seconds (0: the agent's default).
type hookSpec struct {
	event, matcher string
	timeout        int
}

// claudeHookSpecs is log-hook on prompts, all tool use, and session lifecycle.
var claudeHookSpecs = []hookSpec{
	{"UserPromptSubmit", "", 0},
	{"PreToolUse", "*", 0},
	{"PostToolUse", "*", 0},
	{"PostToolUseFailure", "*", 0},
	{"SessionStart", "", 0},
	{"SessionEnd", "", 0},
	{"Stop", "", 0},
}

// installHooks adds log-hook, run by command, to an agent's settings file for
// each spec, rewrites hooks as rewrites maps them, and removes
// obsolete swarmia-cli hooks. The file is only written when something changed,
// and never in a dry run.
func installHooks(path, command string, rewrites map[string]string, specs []hookSpec, dryRun bool) (hookChanges, error) {
	doc, layout, err := readJSONDocument(path)
	if err != nil {
		return hookChanges{}, err
	}
	res := hookChanges{removed: removeObsoleteHooks(doc)}
	for from, to := range rewrites {
		if n := replaceHookCommand(doc, from, to); to == command {
			res.updated += n
		} else {
			res.guarded += n
		}
	}
	for _, s := range specs {
		if ensureHook(doc, s, command) {
			res.added++
		}
	}
	res.named = nameHooks(doc)
	for _, cmd := range allLogHookCommandsIn(doc) {
		if runsFromPath(cmd) {
			res.pathHooks = true
		} else {
			res.mixedHooks = true
		}
	}
	res.mixedHooks = res.mixedHooks && res.pathHooks
	if res.changed() && !dryRun {
		if err := writeJSONObject(path, doc, layout, newKeyOrder(specs)); err != nil {
			return hookChanges{}, err
		}
	}
	return res, nil
}

// ensureHook makes sure the spec's event has a command hook running our
// log-hook, under a group with the spec's matcher. It is a no-op (returns false)
// when such a hook already exists, matching any swarmia-cli command regardless of
// how the binary is referenced so re-running with a different --binary won't
// duplicate. Existing unrelated groups and hooks are preserved.
func ensureHook(doc map[string]any, spec hookSpec, command string) bool {
	event, matcher := spec.event, spec.matcher
	hooks := childMap(doc, "hooks")
	arr, _ := hooks[event].([]any)

	for _, g := range arr {
		gm, ok := g.(map[string]any)
		if !ok || !matcherEquals(gm["matcher"], matcher) {
			continue
		}
		if groupHasSwarmia(gm, "log-hook") {
			return false // already installed
		}
	}

	newHook := map[string]any{"type": "command", "command": command, "statusMessage": hookStatusMessage}
	if spec.timeout > 0 {
		newHook["timeout"] = spec.timeout
	}

	// Prefer appending to an existing group with the same matcher.
	for _, g := range arr {
		gm, ok := g.(map[string]any)
		if !ok || !matcherEquals(gm["matcher"], matcher) {
			continue
		}
		gm["hooks"] = append(asSlice(gm, "hooks"), newHook)
		hooks[event] = arr
		return true
	}

	// Otherwise start a new group for this matcher.
	group := map[string]any{"hooks": []any{newHook}}
	if matcher != "" {
		group["matcher"] = matcher
	}
	hooks[event] = append(arr, group)
	return true
}

// replaceHookCommand rewrites every hook running exactly from to run to
// instead, returning how many it rewrote.
func replaceHookCommand(doc map[string]any, from, to string) int {
	hooks, _ := doc["hooks"].(map[string]any)
	n := 0
	for _, v := range hooks {
		groups, _ := v.([]any)
		for _, g := range groups {
			gm, _ := g.(map[string]any)
			for _, h := range asSlice(gm, "hooks") {
				if hm, ok := h.(map[string]any); ok && hookCommand(hm) == from {
					hm["command"] = to
					n++
				}
			}
		}
	}
	return n
}

// nameHooks gives swarmia-cli's log-hook hooks that have no statusMessage
// ours, returning how many it named. Hooks installed by earlier versions had
// none; a message someone set themselves is left alone.
func nameHooks(doc map[string]any) int {
	hooks, _ := doc["hooks"].(map[string]any)
	n := 0
	for _, v := range hooks {
		groups, _ := v.([]any)
		for _, g := range groups {
			gm, _ := g.(map[string]any)
			for _, h := range asSlice(gm, "hooks") {
				hm, ok := h.(map[string]any)
				if !ok || !runsSwarmia(hookCommand(hm), "log-hook") {
					continue
				}
				if _, has := hm["statusMessage"]; !has {
					hm["statusMessage"] = hookStatusMessage
					n++
				}
			}
		}
	}
	return n
}

// obsoleteSubcommands are swarmia-cli subcommands that earlier versions wired
// into hooks but that no longer exist; install strips them so agents don't keep
// invoking an unknown command.
var obsoleteSubcommands = []string{"process-logs"}

// removeObsoleteHooks deletes swarmia-cli hooks for obsoleteSubcommands from
// every event, dropping groups and events left empty. Returns how many hooks it
// removed.
func removeObsoleteHooks(doc map[string]any) int {
	hooks, ok := doc["hooks"].(map[string]any)
	if !ok {
		return 0
	}
	removed := 0
	for event, v := range hooks {
		arr, ok := v.([]any)
		if !ok {
			continue
		}
		before := removed
		var keptGroups []any
		for _, g := range arr {
			gm, ok := g.(map[string]any)
			if !ok {
				keptGroups = append(keptGroups, g)
				continue
			}
			var kept []any
			for _, h := range asSlice(gm, "hooks") {
				if isObsoleteHook(h) {
					removed++
					continue
				}
				kept = append(kept, h)
			}
			if len(kept) == 0 && len(asSlice(gm, "hooks")) > 0 {
				continue // the group held only obsolete hooks
			}
			if kept != nil {
				gm["hooks"] = kept
			}
			keptGroups = append(keptGroups, gm)
		}
		if removed == before {
			continue // nothing obsolete here; leave the event exactly as it was
		}
		if len(keptGroups) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = keptGroups
		}
	}
	return removed
}

func isObsoleteHook(h any) bool {
	for _, sub := range obsoleteSubcommands {
		if runsSwarmia(hookCommand(h), sub) {
			return true
		}
	}
	return false
}

func groupHasSwarmia(group map[string]any, subcmd string) bool {
	for _, h := range asSlice(group, "hooks") {
		if runsSwarmia(hookCommand(h), subcmd) {
			return true
		}
	}
	return false
}

// runsSwarmia reports whether a hook command runs swarmia-cli's subcmd, however
// the binary is referenced.
func runsSwarmia(command, subcmd string) bool {
	return strings.Contains(command, binaryName) && strings.Contains(command, subcmd)
}

// hookCommand is a hook entry's command, or "" if it has none.
func hookCommand(h any) string {
	hm, _ := h.(map[string]any)
	cmd, _ := hm["command"].(string)
	return cmd
}

// matcherEquals treats a missing matcher key and an empty string as the same slot.
func matcherEquals(v any, matcher string) bool {
	s, _ := v.(string)
	return s == matcher
}

// --- small JSON / fs helpers ----------------------------------------------

func readJSONObject(path string) (map[string]any, error) {
	doc, _, err := readJSONDocument(path)
	return doc, err
}

// readJSONDocument reads a JSON object for editing, and its layout so that
// writeJSONObject can keep its formatting. A missing or empty file is an
// empty object, with no layout.
func readJSONDocument(path string) (map[string]any, *jsonedit.Layout, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil, nil
		}
		return nil, nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]any{}, nil, nil
	}
	v, layout, err := jsonedit.Parse(data)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if v == nil {
		return map[string]any{}, nil, nil
	}
	doc, ok := v.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("parsing %s: not a JSON object", path)
	}
	return doc, layout, nil
}

// writeJSONObject writes doc to path, formatted like the file it was read
// from (layout, nil for a new file) wherever it didn't change, so the diff
// shows only the edit. New keys are written in keyOrder where it has them.
func writeJSONObject(path string, doc map[string]any, layout *jsonedit.Layout, keyOrder []string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := jsonedit.Marshal(doc, layout, keyOrder)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// newKeyOrder is how keys install adds are ordered: a hook group's matcher
// before its hooks, a hook's type, command, timeout and statusMessage in that
// order, and new events in the order of specs.
func newKeyOrder(specs []hookSpec) []string {
	order := []string{"matcher", "hooks", "type", "command", "timeout", "statusMessage"}
	for _, s := range specs {
		order = append(order, s.event)
	}
	return order
}

func childMap(parent map[string]any, key string) map[string]any {
	if m, ok := parent[key].(map[string]any); ok {
		return m
	}
	m := map[string]any{}
	parent[key] = m
	return m
}

func asSlice(m map[string]any, key string) []any {
	s, _ := m[key].([]any)
	return s
}

func isExecutable(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return false
	}
	return fi.Mode()&0o111 != 0
}

func dirExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}
