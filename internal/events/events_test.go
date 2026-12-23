package events

import (
	"strings"
	"testing"

	"github.com/swarmia/swarmia-cli/internal/attribution"
)

// Older binaries drop the records of an agent they don't know, unless their format is
// newer.
func TestFormatOf(t *testing.T) {
	elsewhere := []FileChange{{Root: "/other", Path: "a"}}
	replaced := []string{strings.Repeat("x", 1<<17)}
	dense := []FileChange{{Path: "a", Hunks: attribution.EncodeHunks([]attribution.Hunk{{Replaced: replaced}, {Replaced: replaced}})}}
	for _, tc := range []struct {
		rec  Record
		want int
	}{
		{Record{}, 1},
		{Record{Agent: "claude-code"}, 1},
		{Record{Agent: "codex", Changes: elsewhere}, 2},
		{Record{Agent: "claude-code", Changes: dense}, 3},
		{Record{Agent: "copilot"}, 3},
		{Record{Agent: "cursor", Changes: elsewhere}, 3},
	} {
		if got := FormatOf(tc.rec); got != tc.want {
			t.Errorf("FormatOf(%+v) = %d, want %d", tc.rec, got, tc.want)
		}
	}
}
