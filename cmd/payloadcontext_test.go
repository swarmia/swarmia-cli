package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/swarmia/swarmia-cli/internal/config"
)

// A repository whose config can't be sent to still says whether its prompts
// are shared; only a broken one withholds them.
func TestRepoPromptsWithAnUnusableEndpoint(t *testing.T) {
	for file, want := range map[string]bool{
		`{"token":"t","endpoint":"https://staging.example/cli"}`:                 true,
		`{"token":"t","endpoint":"https://staging.example/cli","prompts":false}`: false,
		`{"token":`: false,
	} {
		repo := newRepoAt(t, filepath.Join(tempDir(t), "app"))
		if err := os.WriteFile(filepath.Join(repo, ".swarmia.json"), []byte(file), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := payloadContext(config.Config{Prompts: true}).Repo(repo).Prompts; got != want {
			t.Errorf("%s: prompts %v, want %v", file, got, want)
		}
	}
}
