package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/swarmia/swarmia-cli/internal/agent"
)

// TestMain stops log-hook from launching background `process` runs during
// tests (it would re-run the test binary), and points every per-user location
// (home, agent config, swarmia-cli state) into a temporary directory, so no
// test can ever touch the developer's own Claude Code or Codex setup. Tests
// that need one of these set their own with t.Setenv.
func TestMain(m *testing.M) {
	startBackgroundProcess = func(string, bool) {}
	home, err := os.MkdirTemp("", "swarmia-cli-test-home-")
	if err != nil {
		panic(err)
	}
	for k, v := range map[string]string{
		"HOME":              home,
		"CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"),
		"CODEX_HOME":        filepath.Join(home, ".codex"),
		"COPILOT_HOME":      filepath.Join(home, ".copilot"),
		"XDG_CONFIG_HOME":   filepath.Join(home, ".config"),
		"SWARMIA_STATE_DIR": filepath.Join(home, "state"),
	} {
		os.Setenv(k, v)
	}
	// Ignore the agent that runs the tests.
	os.Unsetenv("CLAUDE_PROJECT_DIR")
	for _, k := range agent.WrapperEnv() {
		os.Unsetenv(k)
	}
	os.Unsetenv("COPILOT_PROJECT_DIR")
	os.Unsetenv("GROK_HOOK_EVENT")
	// And the developer's own settings.
	for _, k := range []string{"SWARMIA_TOKEN", "SWARMIA_ENDPOINT", "SWARMIA_PROMPTS"} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
