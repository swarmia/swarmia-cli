//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// grokBuild is the grok CLI of Grok Build (formerly Cursor), run with `grok -p`. It
// runs Claude Code's hooks. The suite can't drive the desktop app.
type grokBuild struct{}

func (grokBuild) name() string           { return "cursor" }
func (grokBuild) projectDir() string     { return ".claude" }
func (grokBuild) versionVar() string     { return "E2E_GROK_VERSION" }
func (grokBuild) model() string          { return envOr("E2E_GROK_MODEL", "gpt-6.2-sol") }
func (grokBuild) installFlags() []string { return nil }

// install installs the grok CLI at the requested version or dist-tag (latest is the
// stable channel, alpha the development one).
func (grokBuild) install(e *env, version string) {
	e.t.Helper()
	prefix := filepath.Join(e.root, "grok")
	e.run(e.root, nil, "npm", "install", "--prefix", prefix, "--no-audit", "--no-fund", "--loglevel=error",
		"@xai-official/grok@"+version)
	e.agentBin = filepath.Join(prefix, "node_modules", ".bin", "grok")
	e.version = strings.TrimSpace(e.run(e.root, grokEnv, e.agentBin, "--version"))
	e.t.Logf("%s (requested %q)", e.version, version)
}

var grokEnv = []string{"GROK_DISABLE_AUTOUPDATER=1"}

// grokConfig has grok run an OpenAI model with the caller's key. With Chat Completions,
// grok's default, OpenAI's reasoning models can't call tools.
const grokConfig = `[models]
default = %[1]q
session_summary = %[1]q

[model.%[1]q]
model = %[1]q
base_url = "https://api.openai.com/v1"
api_backend = "responses"
env_key = "OPENAI_API_KEY"
`

// prepare configures grok's model and checks, without calling it, that grok loads every
// hook: it leaves out those it can't. Folder trust is off for this, as nothing has trusted
// the folder yet.
func (g grokBuild) prepare(e *env) {
	e.t.Helper()
	config := filepath.Join(e.home, ".grok", "config.toml")
	must(e.t, os.MkdirAll(filepath.Dir(config), 0o755))
	must(e.t, os.WriteFile(config, []byte(fmt.Sprintf(grokConfig, g.model())), 0o644))
	out := e.run(e.workspace, append([]string{"GROK_FOLDER_TRUST=0"}, grokEnv...), e.agentBin, "inspect")
	e.keepBytes("grok-inspect.txt", []byte(out))
	data, err := os.ReadFile(filepath.Join(e.workspace, ".claude", "settings.json"))
	must(e.t, err)
	var settings struct {
		Hooks map[string]any `json:"hooks"`
	}
	must(e.t, json.Unmarshal(data, &settings))
	if n := strings.Count(out, "project [claude]"); n == 0 || n != len(settings.Hooks) {
		e.t.Fatalf("grok loads %d of the %d hooks:\n%s", n, len(settings.Hooks), truncate(out, 4000))
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, ".claude/settings.json: ") {
			e.t.Errorf("grok reports a problem with a hook: %s", strings.TrimSpace(line))
		}
	}
}

// detectAuth: an OpenAI API key. The suite has no xAI account.
func (grokBuild) detectAuth() auth {
	if k := os.Getenv("OPENAI_API_KEY"); k != "" {
		return auth{kind: authAPIKey, vars: []string{"OPENAI_API_KEY=" + k}}
	}
	return auth{}
}

func (g grokBuild) run(e *env, step, sessionID, prompt string) agentRun {
	e.t.Helper()
	if sessionID != "" {
		return g.exec(e, step, prompt, "--resume", sessionID)
	}
	return g.exec(e, step, prompt, "--session-id", newSessionID())
}

// fork continues parentID as a new session. grok picks its id.
func (g grokBuild) fork(e *env, step, parentID, prompt string) agentRun {
	e.t.Helper()
	return g.exec(e, step, prompt, "--resume", parentID, "--fork-session")
}

// exec runs `grok -p`. --trust trusts the fixture's folder, so grok runs its hooks.
func (g grokBuild) exec(e *env, step, prompt string, sessionArgs ...string) agentRun {
	e.t.Helper()
	args := append([]string{"-p", prompt, "--output-format", "streaming-messages-json",
		"--permission-mode", "bypassPermissions", "--trust", "--no-auto-update",
		"--model", g.model(), "--max-turns", envOr("E2E_MAX_TURNS", "40")}, sessionArgs...)
	cmd := exec.Command(e.agentBin, args...)
	cmd.Dir = e.workspace
	cmd.Env = append(append(append([]string{}, e.base...), grokEnv...), e.agentEnv()...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	err := cmd.Run()
	e.t.Logf("agent step %q took %s", step, time.Since(start).Round(time.Second))
	e.keepBytes(step+".stream.jsonl", stdout.Bytes())
	e.keepBytes(step+".stderr.txt", stderr.Bytes())

	r := parseGrokStream(stdout.Bytes())
	if !r.ReachedModel && r.Message == "" {
		r.Message = truncate(strings.TrimSpace(stderr.String()+" "+errString(err)), 4000)
	}
	// The stream has each run's tool calls and usage, and swarmia-cli reads neither from it.
	r.Transcript = filepath.Join(e.root, step+".stream.jsonl")
	must(e.t, os.WriteFile(r.Transcript, stdout.Bytes(), 0o600))
	return r
}

// parseGrokStream reads streaming-messages-json, which has the shape of Claude Code's
// stream-json. It doesn't say how hooks ran.
func parseGrokStream(stdout []byte) agentRun {
	r := parseStream(stdout)
	eachGrokMessage(stdout, func(m grokMessage) {
		if m.SessionID != "" {
			r.SessionID = m.SessionID
		}
		r.ReachedModel = r.ReachedModel || m.Type == "assistant"
	})
	return r
}

type grokMessage struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Usage     struct {
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
}

func eachGrokMessage(stream []byte, visit func(grokMessage)) {
	sc := bufio.NewScanner(bytes.NewReader(stream))
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		var m grokMessage
		if json.Unmarshal(sc.Bytes(), &m) == nil {
			visit(m)
		}
	}
}

// outputTokens sums what each run's final message says it used.
func (grokBuild) outputTokens(t *testing.T, transcripts []string) int64 {
	t.Helper()
	var sum int64
	for _, path := range transcripts {
		data, err := os.ReadFile(path)
		must(t, err)
		eachGrokMessage(data, func(m grokMessage) {
			if m.Type == "result" {
				sum += m.Usage.OutputTokens
			}
		})
	}
	return sum
}

// forkOutputTokens is the fork's own usage: its stream leaves out its parent's responses,
// though the usage file swarmia-cli reads may have them.
func (g grokBuild) forkOutputTokens(t *testing.T, fork string, parents []string) (own int64, copied int) {
	t.Helper()
	return g.outputTokens(t, []string{fork}), 0
}

func (grokBuild) writes(t *testing.T, transcript string) []string {
	t.Helper()
	return claudeCode{}.writes(t, transcript)
}
