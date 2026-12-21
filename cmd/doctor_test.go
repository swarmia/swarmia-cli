package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/fslock"
)

const doctorToken = "swm_cli_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// writeExecutable writes a shell script to path.
func writeExecutable(t *testing.T, path, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeCLI writes a swarmia-cli at path that says it is ver.
func fakeCLI(t *testing.T, path, ver string) {
	t.Helper()
	writeExecutable(t, path, `[ "$1" = version ] && echo "swarmia-cli `+ver+`"`+"\n")
}

// installHooksFor installs Claude Code's hooks running command into the
// settings file of scope, for the project in dir.
func installHooksFor(t *testing.T, dir string, scope agent.Scope, command string) {
	t.Helper()
	path, err := agent.ClaudeCode.HooksFile(dir, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := installHooks(path, command, nil, claudeHookSpecs, false); err != nil {
		t.Fatal(err)
	}
}

func withVersion(t *testing.T, v string) {
	old := version
	version = v
	t.Cleanup(func() { version = old })
}

func findCheck(checks []check, name, status, text string) bool {
	for _, c := range checks {
		if c.Name == name && c.Status == status && strings.Contains(c.Message+" "+c.Hint, text) {
			return true
		}
	}
	return false
}

func TestDoctorReportsStateAndMasksTheToken(t *testing.T) {
	repo := initRepo(t)
	projectIn(t, repo)
	t.Setenv("SWARMIA_TOKEN", doctorToken)
	logPath, err := eventsPath("")
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Dir(logPath)
	now := time.Now().UTC().Truncate(time.Second)
	// The last complete record has a newer format than this swarmia-cli's.
	writeFile(t, logPath, `{"logged_at":"`+now.Add(-2*time.Minute).Format(time.RFC3339)+`","event":{"session_id":"older"}}`+"\n"+
		`{"format":99,"logged_at":"`+now.Add(-time.Minute).Format(time.RFC3339)+`","agent":"codex","event":{"session_id":"sess-1234567890","hook_event_name":"PostToolUse"}}`+"\n"+
		`{"logged_at":"torn`)
	sessions := filepath.Join(stateDir, "sessions")
	writeFile(t, filepath.Join(sessions, "a.json"), `{"id":"a","delivery":{"hash":"h","sent_at":"`+now.Add(-time.Hour).Format(time.RFC3339)+`"}}`)
	writeFile(t, filepath.Join(sessions, "b.json"), `{"id":"b","delivery":{"hash":"h","sent_at":"`+now.Format(time.RFC3339)+`","rejected":"payload too large"}}`)
	writeFile(t, filepath.Join(sessions, "c.json"), `{"id":"c"}`)
	writeFile(t, filepath.Join(sessions, "d.json.corrupt"), `{`)
	writeFile(t, filepath.Join(stateDir, "delivery.json"), `{"failures":3,"next_attempt":"`+now.Add(time.Hour).Format(time.RFC3339)+`","last_error":"Post \"https://hook.swarmia.com/cli/sessions\": tls: failed to verify certificate"}`)
	errlog.Setup(stateDir, "process", "v0.1.0")
	t.Cleanup(func() { errlog.Setup("", "", "") })
	errlog.Error("process_failed", "", errors.New("git: exit status 128\nmore detail"))
	touchStamp(stateDir, runFinishedStamp, now.Add(-2*time.Hour))
	touchStamp(stateDir, runFailedStamp, now.Add(-time.Hour))

	d := diagnose(repo, logPath, true, time.Now())
	if d.Config.Token != "swm_…cdef" {
		t.Errorf("token = %q", d.Config.Token)
	}
	if e := d.EventLog.LastEvent; e == nil || e.Agent != "codex" || e.Session != "sess-1234567890" || e.Hook != "PostToolUse" || e.Source != "log" {
		t.Errorf("last event = %+v", e)
	}
	want := doctorSessions{Stored: 3, Sent: 1, Rejected: 1, NotSent: 1, SetAside: 1, Rejections: []string{"payload too large"}}
	got := d.Sessions
	if got.LastSent == nil || !got.LastSent.Equal(now.Add(-time.Hour)) {
		t.Errorf("last sent = %v, want the accepted session's time", got.LastSent)
	}
	got.LastSent = nil
	if b, _ := json.Marshal(got); string(b) != mustJSON(want) {
		t.Errorf("sessions = %s, want %s", b, mustJSON(want))
	}
	if d.Delivery.Failures != 3 || d.Delivery.NextAttempt == nil {
		t.Errorf("delivery = %+v", d.Delivery)
	}
	if d.Runs.LastFailed == nil || d.Runs.LastFailure != "process_failed: git: exit status 128" || d.Runs.LastSucceeded == nil || d.Runs.LastStarted != nil {
		t.Errorf("runs = %+v", d.Runs)
	}
	if len(d.Errors) != 1 || d.Errors[0].Code != "process_failed" {
		t.Errorf("errors = %+v", d.Errors)
	}

	var text bytes.Buffer
	d.writeText(&text, styler{})
	data, _ := json.Marshal(d)
	for _, out := range []string{text.String(), string(data)} {
		if strings.Contains(out, doctorToken) || strings.Contains(out, doctorToken[8:]) {
			t.Errorf("output holds the token:\n%s", out)
		}
	}
	for _, line := range []string{"token:      swm_…cdef  (environment)", "backing off until", "after 3 failure(s)",
		"codex, session sess-123, PostToolUse", "3 stored: 1 sent, 1 rejected, 1 never sent", "rejected: payload too large",
		"1 unreadable session file(s) set aside", "process_failed: git: exit status 128", "last failed 20",
		"\nFAIL swarmia-cli doesn't work in this repository: "} {
		if !strings.Contains(text.String(), line) {
			t.Errorf("text lacks %q:\n%s", line, text.String())
		}
	}
	if strings.Contains(text.String(), "more detail") {
		t.Errorf("text shows more than an error's first line:\n%s", text.String())
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// With the log folded, the last event comes from the stored sessions.
func TestDoctorLastEventFromSessions(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	writeFile(t, filepath.Join(dir, "sessions", "a.json"), `{"id":"a","agent":"claude-code","ended_at":"2026-01-01T00:00:00Z"}`)
	writeFile(t, filepath.Join(dir, "sessions", "b.json"), `{"id":"b","agent":"claude-code","ended_at":"`+at.Format(time.RFC3339)+`"}`)
	d := diagnose("", filepath.Join(dir, "events.jsonl"), true, at)
	if e := d.EventLog.LastEvent; e == nil || e.Session != "b" || !e.At.Equal(at) || e.Source != "sessions" {
		t.Errorf("last event = %+v", e)
	}
}

func TestDoctorChecksHookBinaries(t *testing.T) {
	withVersion(t, "0.2.0")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	repo := initRepo(t)
	projectIn(t, repo)
	env := envInput{projectDir: repo, repoRoot: repo, stateDir: t.TempDir()}

	installHooksFor(t, repo, agent.ScopeProject, claudeCodeAgent.inRepo("node_modules/@swarmia/cli/bin/swarmia-cli", "log-hook"))
	checks, _ := hookChecks(env)
	if !findCheck(checks, "hooks", checkFail, "pnpm install") {
		t.Errorf("missing npm dependency: %+v", checks)
	}

	writeExecutable(t, filepath.Join(repo, ".swarmia", "swarmia-cli"), "version=0.1.0\n")
	writeSettings(t, repo, map[string]any{})
	installHooksFor(t, repo, agent.ScopeProject, claudeCodeAgent.inRepo(".swarmia/swarmia-cli", "log-hook"))
	checks, versions := hookChecks(env)
	if !findCheck(checks, "hooks", checkWarn, "0.1.0 (the launcher downloads it on first use), older than this swarmia-cli 0.2.0") ||
		!findCheck(checks, "hooks", checkWarn, "install --launcher") {
		t.Errorf("launcher: %+v", checks)
	}
	if len(versions) != 1 || versions[0] != "0.1.0" {
		t.Errorf("versions = %v", versions)
	}

	pkg := filepath.Join(repo, "node_modules", "@swarmia", "cli")
	writeExecutable(t, filepath.Join(pkg, "bin", binaryName), "touch "+filepath.Join(repo, "ran")+"\n")
	writeFile(t, filepath.Join(pkg, "package.json"), `{"name":"@swarmia/cli","version":"0.1.5"}`)
	writeSettings(t, repo, map[string]any{})
	installHooksFor(t, repo, agent.ScopeProject, claudeCodeAgent.inRepo("node_modules/@swarmia/cli/bin/swarmia-cli", "log-hook"))
	if checks, _ := hookChecks(env); !findCheck(checks, "hooks", checkWarn, "0.1.5, older than this swarmia-cli 0.2.0") {
		t.Errorf("npm package: %+v", checks)
	}

	bin := filepath.Join(tempDir(t), "swarmia-cli")
	writeExecutable(t, bin, "touch "+filepath.Join(repo, "ran")+"\n")
	writeSettings(t, repo, map[string]any{})
	installHooksFor(t, repo, agent.ScopeLocal, shellQuote(bin)+" log-hook")
	if checks, _ := hookChecks(env); !findCheck(checks, "hooks", checkOK, "run "+bin) {
		t.Errorf("absolute path: %+v", checks)
	}
	if _, err := os.Stat(filepath.Join(repo, "ran")); err == nil {
		t.Error("doctor ran a hook's binary")
	}
}

func TestDoctorWithoutHooks(t *testing.T) {
	repo := initRepo(t)
	checks, _ := hookChecks(envInput{projectDir: repo, repoRoot: repo})
	if !findCheck(checks, "hooks", checkFail, "no swarmia-cli hooks run") {
		t.Errorf("%+v", checks)
	}
}

func TestDoctorWarnsAboutHooksLoggingTwice(t *testing.T) {
	repo := initRepo(t)
	bin := filepath.Join(tempDir(t), "swarmia-cli")
	fakeCLI(t, bin, "dev")
	installHooksFor(t, repo, agent.ScopeProject, bin+" log-hook")
	installHooksFor(t, repo, agent.ScopeLocal, bin+" log-hook")
	checks, _ := hookChecks(envInput{projectDir: repo, repoRoot: repo})
	if findCheck(checks, "hooks", checkWarn, "logged twice") {
		t.Errorf("identical commands, which Claude Code runs once: %+v", checks)
	}
	if err := os.Remove(filepath.Join(repo, ".claude", "settings.local.json")); err != nil {
		t.Fatal(err)
	}
	installHooksFor(t, repo, agent.ScopeLocal, "'"+bin+"' log-hook")
	checks, _ = hookChecks(envInput{projectDir: repo, repoRoot: repo})
	if !findCheck(checks, "hooks", checkWarn, "logged twice") {
		t.Errorf("different commands: %+v", checks)
	}
}

// User hooks log alongside project hooks unless they stand down, and one file can hold two
// different log-hook commands.
func TestDoctorWarnsAboutUserAndProjectHooksLoggingTwice(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := initRepo(t)
	bin := filepath.Join(tempDir(t), "swarmia-cli")
	fakeCLI(t, bin, "dev")
	env := envInput{projectDir: repo, repoRoot: repo}
	installHooksFor(t, repo, agent.ScopeProject, bin+" log-hook")
	installHooksFor(t, repo, agent.ScopeUser, bin+" log-hook "+skipIfProjectHooksFlag)
	if checks, _ := hookChecks(env); findCheck(checks, "hooks", checkWarn, "logged") {
		t.Errorf("user hooks that stand down: %+v", checks)
	}

	userFile, err := agent.ClaudeCode.HooksFile(repo, agent.ScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(userFile); err != nil {
		t.Fatal(err)
	}
	installHooksFor(t, repo, agent.ScopeUser, "'"+bin+"' log-hook")
	if checks, _ := hookChecks(env); !findCheck(checks, "hooks", checkWarn, "logged twice") {
		t.Errorf("user hooks that don't stand down: %+v", checks)
	}

	if err := os.Remove(userFile); err != nil {
		t.Fatal(err)
	}
	settings := fmt.Sprintf(`{"hooks": {
		"PreToolUse": [{"hooks": [{"type": "command", "command": %q}]}],
		"PostToolUse": [{"hooks": [{"type": "command", "command": %q}]}]}}`, bin+" log-hook", "'"+bin+"' log-hook")
	if err := os.WriteFile(filepath.Join(repo, ".claude", "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	checks, _ := hookChecks(env)
	if !findCheck(checks, "hooks", checkWarn, "2 hooks run swarmia-cli log-hook (.claude/settings.json)") {
		t.Errorf("two commands in one file: %+v", checks)
	}
}

// A user-scope hook stands down for a project hook that runs swarmia-cli from
// $PATH only when $PATH has it.
func TestDoctorUserHooksAndProjectHooksOnPath(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := initRepo(t)
	bin := filepath.Join(tempDir(t), "swarmia-cli")
	fakeCLI(t, bin, "dev")
	installHooksFor(t, repo, agent.ScopeProject, onPathCommand(binaryName, "log-hook"))
	installHooksFor(t, repo, agent.ScopeUser, bin+" log-hook "+skipIfProjectHooksFlag)
	env := envInput{projectDir: repo, repoRoot: repo}

	t.Setenv("PATH", t.TempDir())
	checks, _ := hookChecks(env)
	if !findCheck(checks, "hooks", checkFail, "from $PATH, which doesn't have it") ||
		!findCheck(checks, "hooks", checkOK, "Claude Code user hooks") || findCheck(checks, "hooks", checkOK, "stand down") {
		t.Errorf("not on $PATH: %+v", checks)
	}

	t.Setenv("PATH", filepath.Dir(bin))
	checks, _ = hookChecks(env)
	if findCheck(checks, "hooks", checkFail, "") || !findCheck(checks, "hooks", checkOK, "stand down") {
		t.Errorf("on $PATH: %+v", checks)
	}
}

// Claude Code started below the root doesn't run the root's project hooks.
func TestDoctorSessionStartedInASubproject(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := initRepo(t)
	bin := filepath.Join(tempDir(t), "swarmia-cli")
	fakeCLI(t, bin, "dev")
	installHooksFor(t, repo, agent.ScopeProject, bin+" log-hook")
	web := filepath.Join(repo, "apps", "web")
	writeFile(t, filepath.Join(web, "package.json"), "{}")
	writeFile(t, filepath.Join(repo, "node_modules", "x", "package.json"), "{}")

	checks := environmentChecks(envInput{projectDir: web, repoRoot: repo, fromAgent: true, stateDir: t.TempDir(), offline: true})
	if !findCheck(checks, "hooks", checkFail, "don't run for a session started here") {
		t.Errorf("started in apps/web: %+v", checks)
	}

	root := envInput{projectDir: repo, repoRoot: repo, stateDir: t.TempDir(), offline: true}
	checks = environmentChecks(root)
	if !findCheck(checks, "monorepo", checkWarn, "subprojects (apps/web)") {
		t.Errorf("started at the root: %+v", checks)
	}

	installHooksFor(t, repo, agent.ScopeUser, bin+" log-hook "+skipIfProjectHooksFlag)
	if checks := monorepoChecks(root); len(checks) != 0 {
		t.Errorf("with user hooks: %+v", checks)
	}
	checks = environmentChecks(envInput{projectDir: web, repoRoot: repo, fromAgent: true, stateDir: t.TempDir(), offline: true})
	if findCheck(checks, "hooks", checkFail, "") || !findCheck(checks, "hooks", checkOK, "Claude Code user hooks") {
		t.Errorf("started in apps/web with user hooks: %+v", checks)
	}
}

func TestSubprojectsSkipsDependencies(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"package.json", "apps/web/package.json", "services/api/go.mod", "node_modules/x/package.json",
		".git/x/package.json", "a/b/c/d/package.json", "tools/.claude/settings.json"} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(f)), "{}")
	}
	got := strings.Join(subprojects(root), " ")
	if want := "apps/web services/api tools"; got != want {
		t.Errorf("subprojects = %q, want %q", got, want)
	}
}

func TestStateDirChecks(t *testing.T) {
	dir := t.TempDir()
	checks := stateDirChecks(filepath.Join(dir, "repos", "abc"))
	if !findCheck(checks, "state-dir", checkOK, "not created yet") || len(checks) != 1 {
		t.Errorf("missing: %+v", checks)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if checks := stateDirChecks(dir); !findCheck(checks, "state-dir-permissions", checkWarn, "every user can write") {
		t.Errorf("world-writable: %+v", checks)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("left files behind: %v", entries)
	}
	if os.Getuid() == 0 {
		t.Skip("root can write anywhere")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if checks := stateDirChecks(dir); !findCheck(checks, "state-dir", checkFail, "can't write") {
		t.Errorf("read-only: %+v", checks)
	}
}

func TestProbeEndpoint(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.Header.Get("Authorization") != "" {
			t.Errorf("%s with Authorization %q", r.Method, r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer plain.Close()
	if c := probeEndpoint(plain.URL+"/cli", time.Second); c.Status != checkOK || !strings.HasPrefix(c.Message, "connected to 127.0.0.1:") {
		t.Errorf("reachable: %+v", c)
	}
	for code, want := range map[int]string{http.StatusForbidden: "answered HTTP 403", http.StatusBadGateway: "answered HTTP 502", http.StatusFound: "redirects to https://portal.example"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "https://portal.example")
			w.WriteHeader(code)
		}))
		if c := probeEndpoint(srv.URL, time.Second); c.Status != checkWarn || !strings.Contains(c.Message, want) {
			t.Errorf("HTTP %d: %+v", code, c)
		}
		srv.Close()
	}

	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer untrusted.Close()
	if c := probeEndpoint(untrusted.URL+"/cli", time.Second); c.Status != checkFail ||
		!strings.Contains(c.Message, "TLS certificate isn't trusted") || !strings.Contains(c.Hint, "trust store") {
		t.Errorf("untrusted certificate: %+v", c)
	}

	proxyAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxyAuth.Close()
	if c := probeEndpoint(proxyAuth.URL, time.Second); c.Status != checkFail || !strings.Contains(c.Message, "407") {
		t.Errorf("proxy authentication: %+v", c)
	}

	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closed.Close()
	if c := probeEndpoint(closed.URL, time.Second); c.Status != checkFail || !strings.Contains(c.Hint, "firewall") {
		t.Errorf("refused: %+v", c)
	}
}

func TestEndpointCheckNeedsATokenAndNetwork(t *testing.T) {
	if c := endpointCheck(envInput{}); c.Name != "token" || c.Status != checkFail || !strings.Contains(c.Hint, ".swarmia.json") {
		t.Errorf("without a token: %+v", c)
	}
	env := envInput{offline: true}
	env.cfg.Token = doctorToken
	if c := endpointCheck(env); c.Status != checkSkip || !strings.Contains(c.Message, "--offline") {
		t.Errorf("offline: %+v", c)
	}
}

func TestResolveHookCommand(t *testing.T) {
	repo := tempDir(t)
	sub := filepath.Join(repo, "apps", "web")
	fakeCLI(t, filepath.Join(repo, "node_modules", "@swarmia", "cli", "bin", "swarmia-cli"), "dev")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	rel := "node_modules/@swarmia/cli/bin/swarmia-cli"
	if got := resolveHookCommand(codexRootedCommand(rel, "log-hook --agent codex"), sub); got.path != filepath.Join(repo, filepath.FromSlash(rel)) || !got.inRepo {
		t.Errorf("codex: %+v", got)
	}
	if got := resolveHookCommand(claudeCodeAgent.inRepo(rel, "log-hook"), repo); got.path != filepath.Join(repo, filepath.FromSlash(rel)) || got.shown != rel {
		t.Errorf("claude: %+v", got)
	}
	if got := resolveHookCommand(claudeCodeAgent.legacyInRepo(rel, "log-hook"), repo); got.shown != rel {
		t.Errorf("legacy claude: %+v", got)
	}
	if got := resolveHookCommand(`"$CLAUDE_PROJECT_DIR"/`+rel+` log-hook`, repo); got.path != filepath.Join(repo, filepath.FromSlash(rel)) {
		t.Errorf("quoted claude: %+v", got)
	}
	if got := resolveHookCommand("'/opt/my tools/swarmia-cli' log-hook", repo); got.path != "/opt/my tools/swarmia-cli" {
		t.Errorf("quoted: %+v", got)
	}
	t.Setenv("PATH", t.TempDir())
	if got := resolveHookCommand("swarmia-cli log-hook", repo); got.path != "" || !got.onPath {
		t.Errorf("not on $PATH: %+v", got)
	}
	bin := t.TempDir()
	fakeCLI(t, filepath.Join(bin, binaryName), "dev")
	t.Setenv("PATH", bin)
	if got := resolveHookCommand(onPathCommand(binaryName, "log-hook"), repo); got.path != filepath.Join(bin, binaryName) || !got.onPath {
		t.Errorf("guarded: %+v", got)
	}
}

func TestCompareVersions(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
		ok   bool
	}{
		{"0.3.1", "v0.3.1", 0, true},
		{"0.3.1", "0.10.0", -1, true},
		{"1.0.0", "0.9.9", 1, true},
		{"0.3.1-4-gabcdef", "0.3.1", 0, true},
		{"dev", "0.3.1", 0, false},
		{"", "0.3.1", 0, false},
	} {
		if got, ok := compareVersions(tc.a, tc.b); got != tc.want || ok != tc.ok {
			t.Errorf("compareVersions(%q, %q) = %d, %v", tc.a, tc.b, got, ok)
		}
	}
}

func TestAgentPrompt(t *testing.T) {
	p := agentPrompt("/repo/node_modules/@swarmia/cli/bin/swarmia-cli", "0.4.0")
	for _, want := range []string{"swarmia-cli 0.4.0 is run here as:", "`/repo/node_modules/@swarmia/cli/bin/swarmia-cli doctor`",
		"Don't change any files", "swarmia-cli send", "first and last four characters", "session", "sandbox"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
}

// onlyNoToken reports whether install's output names the missing token as its only problem.
func onlyNoToken(out string) bool {
	return strings.Count(out, "FAIL")+strings.Count(out, "WARN") == 1 && strings.Contains(out, "FAIL  no token is configured")
}

// install prints what the checks find, without failing.
func TestInstallPrintsProblems(t *testing.T) {
	repo := initRepo(t)
	projectIn(t, repo)
	installHooksFor(t, repo, agent.ScopeProject, claudeCodeAgent.inRepo("node_modules/@swarmia/cli/bin/swarmia-cli", "log-hook"))
	var out bytes.Buffer
	writeInstallChecks(&out, repo, agent.ScopeProject)
	if !strings.Contains(out.String(), "Problems found") || !strings.Contains(out.String(), "pnpm install") {
		t.Errorf("output:\n%s", out.String())
	}

	bin := filepath.Join(tempDir(t), "swarmia-cli")
	fakeCLI(t, bin, "dev")
	writeSettings(t, repo, map[string]any{})
	installHooksFor(t, repo, agent.ScopeProject, bin+" log-hook")
	out.Reset()
	writeInstallChecks(&out, repo, agent.ScopeProject)
	if !onlyNoToken(out.String()) {
		t.Errorf("no problems but the missing token, but:\n%s", out.String())
	}
}

// Run from a terminal below the root, doctor checks the root's hooks: the
// agent isn't necessarily started where doctor runs.
func TestDoctorFromATerminalInASubdirectory(t *testing.T) {
	repo := initRepo(t)
	bin := filepath.Join(tempDir(t), "swarmia-cli")
	fakeCLI(t, bin, "dev")
	installHooksFor(t, repo, agent.ScopeProject, bin+" log-hook")
	src := filepath.Join(repo, "src")
	writeFile(t, filepath.Join(src, "main.go"), "package main\n")
	checks := environmentChecks(envInput{projectDir: src, repoRoot: repo, stateDir: t.TempDir(), offline: true})
	if findCheck(checks, "hooks", checkWarn, "") || findCheck(checks, "hooks", checkFail, "") || !findCheck(checks, "hooks", checkOK, "run "+bin) {
		t.Errorf("%+v", checks)
	}
}

func TestDoctorSkipsHookCommandsItDoesntKnow(t *testing.T) {
	repo := initRepo(t)
	installHooksFor(t, repo, agent.ScopeProject, "cd tools && swarmia-cli log-hook")
	checks, _ := hookChecks(envInput{projectDir: repo, repoRoot: repo})
	if !findCheck(checks, "hooks", checkSkip, "can't tell which swarmia-cli") {
		t.Errorf("%+v", checks)
	}
}

// doctor doesn't create the state directory.
func TestDoctorLeavesAMissingStateDirAlone(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := filepath.Join(t.TempDir(), "repos", "abc")
	diagnose("", filepath.Join(dir, "events.jsonl"), true, time.Now())
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state dir: %v", err)
	}
}

// A launcher whose download failed doesn't record anything, so doctor fails it.
func TestDoctorReportsAFailedLauncherDownload(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	repo := initRepo(t)
	writeExecutable(t, filepath.Join(repo, ".swarmia", "swarmia-cli"), "version=0.1.0\n")
	installHooksFor(t, repo, agent.ScopeProject, claudeCodeAgent.inRepo(".swarmia/swarmia-cli", "log-hook"))
	writeFile(t, filepath.Join(cache, "swarmia", "cli", "0.1.0.log"), "curl: (6) Could not resolve host: github.com\nswarmia-cli: can't download https://example.invalid/x.tar.gz\n")
	checks, _ := hookChecks(envInput{projectDir: repo, repoRoot: repo})
	if !findCheck(checks, "hooks", checkFail, "download of swarmia-cli 0.1.0 failed: curl: (6) Could not resolve host") {
		t.Errorf("%+v", checks)
	}

	// A download stopped part way leaves a log without the launcher's message.
	log := filepath.Join(cache, "swarmia", "cli", "0.1.0.log")
	writeFile(t, log, "")
	checks, _ = hookChecks(envInput{projectDir: repo, repoRoot: repo})
	if !findCheck(checks, "hooks", checkOK, "the launcher is downloading it") {
		t.Errorf("fresh log: %+v", checks)
	}
	old := time.Now().Add(-launcherLockExpiry - time.Minute)
	os.Chtimes(log, old, old)
	checks, _ = hookChecks(envInput{projectDir: repo, repoRoot: repo})
	if !findCheck(checks, "hooks", checkFail, "failed: it stopped without saying why") {
		t.Errorf("stale log: %+v", checks)
	}
}

func TestDoctorReportsAnUnreadableSettingsFile(t *testing.T) {
	repo := initRepo(t)
	writeFile(t, filepath.Join(repo, ".claude", "settings.json"), "{not json")
	checks, _ := hookChecks(envInput{projectDir: repo, repoRoot: repo})
	if !findCheck(checks, "hooks", checkFail, "can't read") {
		t.Errorf("%+v", checks)
	}
}

// install in a subproject checks the hooks it wrote there, without running
// the swarmia-cli they name.
func TestInstallChecksInASubproject(t *testing.T) {
	repo := initRepo(t)
	projectIn(t, repo)
	web := filepath.Join(repo, "apps", "web")
	bin := filepath.Join(tempDir(t), "swarmia-cli")
	ran := filepath.Join(t.TempDir(), "ran")
	writeExecutable(t, bin, "touch "+shellQuote(ran)+"\n")
	installHooksFor(t, web, agent.ScopeProject, bin+" log-hook")
	var out bytes.Buffer
	writeInstallChecks(&out, web, agent.ScopeProject)
	if !onlyNoToken(out.String()) {
		t.Errorf("problems:\n%s", out.String())
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("install ran the hooks' swarmia-cli")
	}
}

func TestCleanMessage(t *testing.T) {
	home, _ := os.UserHomeDir()
	msg := "open " + home + "/src/app/x: denied\nsecond line"
	if got := cleanMessage(msg, home+"/src/app"); got != "open <repo>/x: denied" {
		t.Errorf("cleanMessage = %q", got)
	}
	if got := cleanMessage(msg, ""); got != "open ~/src/app/x: denied" {
		t.Errorf("cleanMessage without a repository = %q", got)
	}
}

// process records whether its last run succeeded, for doctor.
func TestProcessStampsItsOutcome(t *testing.T) {
	repo := initRepo(t)
	projectIn(t, repo)
	t.Cleanup(func() { errlog.Setup("", "", "") })
	stateDir, err := ensureRepoStateDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := processCmd.RunE(processCmd, nil); err != nil {
		t.Fatal(err)
	}
	if stampTime(stateDir, runFinishedStamp) == nil || stampTime(stateDir, runFailedStamp) != nil {
		t.Errorf("after a successful run: finished %v, failed %v", stampTime(stateDir, runFinishedStamp), stampTime(stateDir, runFailedStamp))
	}
	os.RemoveAll(filepath.Join(stateDir, "sessions"))
	writeFile(t, filepath.Join(stateDir, "sessions"), "not a directory")
	if err := processCmd.RunE(processCmd, nil); err == nil {
		t.Fatal("process succeeded with sessions as a file")
	}
	if stampTime(stateDir, runFailedStamp) == nil {
		t.Error("a failed run left no run-failed stamp")
	}
}

// Codex's project hooks run the repository's swarmia-cli from below the
// root, and doctor warns until Codex trusts them.
func TestDoctorChecksCodexHooks(t *testing.T) {
	repo := codexRepo(t)
	fakeCLI(t, filepath.Join(repo, "node_modules", "@swarmia", "cli", "bin", binaryName), "dev")
	if err := runInstall(&bytes.Buffer{}, repo, installOpts{}); err != nil {
		t.Fatal(err)
	}
	env := envInput{projectDir: filepath.Join(repo, "src", "deep"), repoRoot: repo, fromAgent: true}
	if checks, _ := hookChecks(env); !findCheck(checks, "hooks", checkOK, "Codex project hooks (.codex/hooks.json): run node_modules/@swarmia/cli/bin/swarmia-cli") {
		t.Errorf("hooks: %+v", checks)
	}
	if checks := codexTrustChecks(env); !findCheck(checks, "codex-trust", checkWarn, "Codex skips 6 swarmia-cli hook(s)") {
		t.Errorf("trust: %+v", checks)
	}
}

// doctor reads the last event from the end of a large log, and says so when
// the last record is too large to find.
func TestDoctorLastEventInALargeLog(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.jsonl")
	at := time.Now().UTC().Truncate(time.Second)
	rec := func(session string, pad int) string {
		return `{"logged_at":"` + at.Format(time.RFC3339) + `","event":{"session_id":"` + session + `","x":"` + strings.Repeat("a", pad) + `"}}` + "\n"
	}
	var b strings.Builder
	for b.Len() < doctorLogTail+1000 {
		b.WriteString(rec("old", 1000))
	}
	b.WriteString(rec("last", 10))
	writeFile(t, logPath, b.String())
	writeFile(t, filepath.Join(dir, "sessions", "s.json"), `{"id":"stored","agent":"claude-code","ended_at":"2026-01-01T00:00:00Z"}`)
	if e := diagnose("", logPath, true, at).EventLog.LastEvent; e == nil || e.Session != "last" {
		t.Errorf("last event = %+v", e)
	}

	writeFile(t, logPath, rec("old", 10)+rec("huge", doctorLogTail+10))
	d := diagnose("", logPath, true, at)
	if d.EventLog.LastEvent != nil || !strings.Contains(d.EventLog.Unreadable, "no complete record") {
		t.Errorf("huge last record: %+v", d.EventLog)
	}
	var text bytes.Buffer
	d.writeText(&text, styler{})
	if !strings.Contains(text.String(), "last event: can't be read from the event log") {
		t.Errorf("text:\n%s", text.String())
	}
}

func TestVersionUpgradeChecks(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Now().UTC().Format(time.RFC3339)
	writeFile(t, filepath.Join(stateDir, "delivery.json"), `{"upgrades":{"0.1.0":{"message":"please upgrade","at":"`+now+`"},`+
		`"0.0.9":{"required":true,"message":"too old","at":"`+now+`"}}}`)
	checks := versionUpgradeChecks(stateDir, []string{"0.1.0", "0.0.9", "0.2.0"})
	if len(checks) != 2 || !findCheck(checks, "upgrade", checkWarn, "asks swarmia-cli 0.1.0 to be upgraded: please upgrade") ||
		!findCheck(checks, "upgrade", checkFail, "no longer accepts sessions from swarmia-cli 0.0.9") {
		t.Errorf("%+v", checks)
	}
}

// Hooks that run a swarmia-cli by a path that may break.
func TestDoctorHookPaths(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	check := func(command string) []check {
		t.Helper()
		repo := initRepo(t)
		installHooksFor(t, repo, agent.ScopeProject, command)
		checks, _ := hookChecks(envInput{projectDir: repo, repoRoot: repo})
		return checks
	}
	if checks := check(filepath.Join(t.TempDir(), "gone", binaryName) + " log-hook"); !findCheck(checks, "hooks", checkFail, "doesn't exist or isn't executable") {
		t.Errorf("missing binary: %+v", checks)
	}
	pinned := filepath.Join(tempDir(t), "mise", "installs", "swarmia-cli", "0.3.1", "bin", binaryName)
	fakeCLI(t, pinned, "0.3.1")
	if checks := check(pinned + " log-hook"); !findCheck(checks, "hooks", checkWarn, "names one installed version") {
		t.Errorf("version-pinned path: %+v", checks)
	}
	shims := filepath.Join(tempDir(t), "mise", "shims")
	fakeCLI(t, filepath.Join(shims, binaryName), "0.3.1")
	t.Setenv("PATH", shims+string(os.PathListSeparator)+os.Getenv("PATH"))
	if checks := check(binaryName + " log-hook"); !findCheck(checks, "hooks", checkWarn, "found by name on $PATH") {
		t.Errorf("shell-activated $PATH: %+v", checks)
	}
}

func TestDoctorSaysWhenARunsOutcomeIsntRecorded(t *testing.T) {
	now := time.Now()
	earlier, later := now.Add(-time.Hour), now.Add(-time.Minute)
	for _, tc := range []struct {
		runs doctorRuns
		want bool
	}{
		{doctorRuns{LastStarted: &later, LastSucceeded: &earlier}, true},
		{doctorRuns{LastStarted: &later}, true},
		{doctorRuns{LastStarted: &earlier, LastSucceeded: &later}, false},
		{doctorRuns{LastStarted: &earlier, LastFailed: &later}, false},
		{doctorRuns{}, false},
	} {
		var text bytes.Buffer
		doctorReport{Runs: tc.runs}.writeText(&text, styler{})
		if got := strings.Contains(text.String(), "the last run's outcome isn't recorded"); got != tc.want {
			t.Errorf("%+v: says the outcome isn't recorded: %v", tc.runs, got)
		}
	}
}

// A run that doesn't get the lock records no outcome.
func TestProcessThatIsBusyStampsNothing(t *testing.T) {
	repo := initRepo(t)
	projectIn(t, repo)
	stateDir, err := ensureRepoStateDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "process.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	unlock, ok, err := fslock.TryLock(f)
	if err != nil || !ok {
		t.Fatalf("lock: %v %v", ok, err)
	}
	defer unlock()
	processBackground = true
	t.Cleanup(func() { processBackground = false; errlog.Setup("", "", "") })
	if err := processCmd.RunE(processCmd, nil); err != nil {
		t.Fatal(err)
	}
	if stampTime(stateDir, runFinishedStamp) != nil || stampTime(stateDir, runFailedStamp) != nil {
		t.Error("a run that didn't get the lock stamped an outcome")
	}
}

// The command itself, as a developer runs it in a repository nothing has used yet.
func TestDoctorCommand(t *testing.T) {
	repo := initRepo(t)
	projectIn(t, repo)
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		rootCmd.SetOut(&out)
		rootCmd.SetArgs(append([]string{"doctor"}, args...))
		t.Cleanup(func() {
			rootCmd.SetOut(nil)
			rootCmd.SetArgs(nil)
			doctorJSON, doctorOffline, doctorAgentPrompt = false, false, false
		})
		if err := rootCmd.Execute(); err != nil {
			t.Fatal(err)
		}
		doctorJSON, doctorOffline, doctorAgentPrompt = false, false, false
		return out.String()
	}
	var d doctorReport
	if err := json.Unmarshal([]byte(run("--offline", "--json")), &d); err != nil || d.Repository == "" || len(d.Checks) == 0 {
		t.Errorf("--json: %+v, %v", d, err)
	}
	if stateDir, err := repoStateDir(repo); err != nil {
		t.Fatal(err)
	} else if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("doctor created the state dir: %v", err)
	}
	if out := run("--offline"); !strings.Contains(out, "\nChecks\n") {
		t.Errorf("text:\n%s", out)
	}
	if out := run("--agent-prompt"); !strings.Contains(out, "doctor") {
		t.Errorf("--agent-prompt:\n%s", out)
	}
}

// Hooks fail when a file in the state directory isn't writable, for example
// one a command run as root left behind.
func TestStateDirChecksFindsUnwritableFiles(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("permissions don't stop this user from writing")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "events.jsonl"), "")
	if err := os.Chmod(filepath.Join(dir, "events.jsonl"), 0o400); err != nil {
		t.Fatal(err)
	}
	if checks := stateDirChecks(dir); !findCheck(checks, "state-dir", checkFail, "events.jsonl") {
		t.Errorf("read-only log: %+v", checks)
	}
	os.Chmod(filepath.Join(dir, "events.jsonl"), 0o600)
	sessions := filepath.Join(dir, "sessions")
	if err := os.Mkdir(sessions, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(sessions, 0o700) })
	if checks := stateDirChecks(dir); !findCheck(checks, "state-dir", checkFail, "sessions") {
		t.Errorf("read-only sessions: %+v", checks)
	}
}

func TestDoctorSummary(t *testing.T) {
	now := time.Now()
	earlier := now.Add(-time.Hour)
	event := &lastEvent{At: now}
	working := doctorReport{Config: doctorConfig{Token: "swm_…cdef"}, EventLog: doctorLog{LastEvent: event},
		Checks: []check{{Status: checkOK}, {Status: checkSkip}}}
	for _, tc := range []struct {
		name   string
		edit   func(d *doctorReport)
		status string
		want   string
	}{
		{"working", func(d *doctorReport) {}, checkOK, "set up and working"},
		{"no token", func(d *doctorReport) {
			d.Checks = append(d.Checks, check{Name: "token", Status: checkFail})
		}, checkFail, "doesn't work in this repository: no token is configured."},
		{"nothing recorded", func(d *doctorReport) { d.EventLog.LastEvent = nil }, checkOK, "hasn't recorded anything yet"},
		{"warning", func(d *doctorReport) { d.Checks = append(d.Checks, check{Status: checkWarn}) }, checkWarn, "works here, but 1 check warns"},
		{"failed run", func(d *doctorReport) { d.Runs = doctorRuns{LastSucceeded: &earlier, LastFailed: &now} }, checkWarn,
			"the last process run failed"},
		{"delivery", func(d *doctorReport) { d.Delivery.Failures = 2 }, checkWarn, "sending sessions fails"},
		{"failed checks", func(d *doctorReport) {
			d.Checks = append(d.Checks, check{Status: checkFail}, check{Status: checkFail}, check{Status: checkWarn})
		}, checkFail, "doesn't work in this repository: 2 checks failed, 1 check warns."},
	} {
		d := working
		d.Checks = slices.Clone(working.Checks)
		tc.edit(&d)
		if status, summary := d.summary(); status != tc.status || !strings.Contains(summary, tc.want) {
			t.Errorf("%s: %s %q, want %s %q", tc.name, status, summary, tc.status, tc.want)
		}
	}
}
