package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/swarmia/swarmia-cli/internal/agent"
)

// TestMain stops log-hook from launching background `process` runs during
// tests (it would re-run the test binary), and points every per-user location
// (home, agent config, swarmia-cli state) into a temporary directory, and
// clears swarmia-cli's own settings from the environment, so no test can ever
// touch the developer's own setup. Tests that need one of these set their own
// with t.Setenv.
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
		"XDG_CONFIG_HOME":   filepath.Join(home, ".config"),
		"XDG_CACHE_HOME":    filepath.Join(home, ".cache"),
		"SWARMIA_STATE_DIR": filepath.Join(home, "state"),
	} {
		os.Setenv(k, v)
	}
	// Ignore the agent that runs the tests, and the developer's own swarmia-cli settings.
	for _, k := range []string{"CLAUDE_PROJECT_DIR", "SWARMIA_TOKEN", "SWARMIA_ENDPOINT", "SWARMIA_PROMPTS", "SWARMIA_LOG_FILE"} {
		os.Unsetenv(k)
	}
	for _, k := range agent.WrapperEnv() {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
