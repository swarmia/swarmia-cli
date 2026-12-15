package cmd

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const reportToken = "swm_cli_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// report says why each session isn't sent.
func TestReportSaysWhySessionsArentSent(t *testing.T) {
	repo := newRepoAt(t, filepath.Join(tempDir(t), "app"))
	projectIn(t, repo)
	agentWritesAndCommits(t, repo, filepath.Join(repo, "a.go"), "var a = \"from the agent\"\n")
	if out := runReportFor(t, false); !strings.Contains(out, "No token is configured") {
		t.Errorf("without a token:\n%s", out)
	}

	t.Setenv("SWARMIA_TOKEN", reportToken)
	if out := runReportFor(t, false); !strings.Contains(out, "not sent yet") {
		t.Errorf("due:\n%s", out)
	}
	stateDir, err := repoStateDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(stateDir, "delivery.json"),
		`{"failures":1,"next_attempt":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`","last_error":"HTTP 503"}`)
	if out := runReportFor(t, false); !strings.Contains(out, "not sent: delivery is backing off after a failure until") {
		t.Errorf("backing off:\n%s", out)
	}
}
