package report

import (
	"os"
	"strings"
	"testing"

	"github.com/swarmia/swarmia-cli/internal/errlog"
)

func TestTryLogsThePanic(t *testing.T) {
	dir := t.TempDir()
	errlog.Setup(dir, "process", "v1")
	t.Cleanup(func() { errlog.Setup("", "", "") })

	s := &Session{ID: "s1"}
	if s.Try(FailedUsage, func() { panicInStage() }) {
		t.Fatal("Try = true, want false")
	}
	data, err := os.ReadFile(errlog.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	header, rest, _ := strings.Cut(string(data), "\n")
	if !strings.HasSuffix(header, " process v1 panic_usage session=s1: boom") {
		t.Errorf("header = %q", header)
	}
	if !strings.Contains(rest, "\tgithub.com/swarmia/swarmia-cli/internal/report.panicInStage(") {
		t.Errorf("stack doesn't name the function that panicked:\n%s", rest)
	}
}

func panicInStage() { panic("boom") }

func TestTryDoesntLogACommitListingPanicAgain(t *testing.T) {
	dir := t.TempDir()
	errlog.Setup(dir, "process", "v1")
	t.Cleanup(func() { errlog.Setup("", "", "") })

	s := &Session{ID: "s1"}
	if s.Try(FailedAttribution, func() { panic(errCommitsPanicked) }) {
		t.Fatal("Try = true, want false")
	}
	if strings.Join(s.Failed, ",") != FailedAttribution {
		t.Errorf("Failed = %v, want %s", s.Failed, FailedAttribution)
	}
	if data, _ := os.ReadFile(errlog.Path(dir)); len(data) != 0 {
		t.Errorf("error log =\n%s\nwant nothing logged", data)
	}
}
