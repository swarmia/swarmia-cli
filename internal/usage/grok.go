package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// grokState is the modification time of the usage file last read.
type grokState struct {
	ModTime int64 `json:"grok_mod_time,omitempty"`
}

// grokUsageFile is the part of a grok session's usage.json that is counted. Its
// session totals aren't: a fork's include the session it was forked from.
type grokUsageFile struct {
	Turns []json.RawMessage `json:"turns"` // of grokTurn, so one we can't read leaves the others
}

type grokTurn struct {
	TurnID     string    `json:"turnId"`
	EndedAt    time.Time `json:"endedAt"`
	ModelUsage map[string]struct {
		InputTokens         int64 `json:"inputTokens"`
		OutputTokens        int64 `json:"outputTokens"`
		CachedReadTokens    int64 `json:"cachedReadTokens"`
		CacheCreationTokens int64 `json:"cacheCreationTokens"`
		ReasoningTokens     int64 `json:"reasoningTokens"`
		ModelCalls          int64 `json:"modelCalls"`
	} `json:"modelUsage"`
}

// subagent reports whether a turn in a session's file is a subagent's. Its id names the
// subagent's session ("usage:<session>:…"); the id of the session's own is its prompt's.
func (t grokTurn) subagent(session string) bool {
	rest, ok := strings.CutPrefix(t.TurnID, "usage:")
	id, _, _ := strings.Cut(rest, ":")
	return ok && id != "" && id != session
}

// grokUsagePath is a session's usage file, from its transcript's path:
// <home>/projects/<project>/agent-transcripts/<id>/<id>.jsonl.
func grokUsagePath(transcript string) (string, bool) {
	session := filepath.Dir(transcript)
	transcripts := filepath.Dir(session)
	projects := filepath.Dir(filepath.Dir(transcripts))
	if !filepath.IsAbs(transcript) || filepath.Base(transcripts) != "agent-transcripts" || filepath.Base(projects) != "projects" {
		return "", false
	}
	return filepath.Join(filepath.Dir(projects), "sessions", filepath.Base(session), "usage.json"), true
}

// updateGrok counts the turns that ended since the session started. grok rewrites
// the file each turn, so it is read whole when it changed.
func (t *Tracker) updateGrok(transcript string, since time.Time) error {
	path, ok := grokUsagePath(transcript)
	if !ok || len(t.Reported) > 0 {
		return nil
	}
	fi, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil // no turn has ended yet, or grok deleted the session
	}
	if err != nil {
		return err
	}
	st := &fileState{Offset: fi.Size(), Totals: map[string]*Totals{}, grokState: grokState{fi.ModTime().UnixNano()}}
	if old := t.Files[path]; old != nil && t.Since.Equal(since) && old.Offset == st.Offset && old.ModTime == st.ModTime {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var file grokUsageFile
	if err := json.Unmarshal(data, &file); err != nil {
		return err
	}
	var unread error
	for _, raw := range file.Turns {
		var turn grokTurn
		if err := json.Unmarshal(raw, &turn); err != nil {
			unread = err
			continue
		}
		if copied(turn.EndedAt, since) {
			continue
		}
		subagent := turn.subagent(filepath.Base(filepath.Dir(path)))
		for model, u := range turn.ModelUsage {
			st.addTotals(Totals{Model: model, Speed: "standard", Subagent: subagent, Requests: u.ModelCalls,
				InputTokens:                max(u.InputTokens-u.CachedReadTokens-u.CacheCreationTokens, 0),
				CacheReadInputTokens:       u.CachedReadTokens,
				CacheCreation5mInputTokens: u.CacheCreationTokens,
				OutputTokens:               u.OutputTokens,
				ReasoningOutputTokens:      u.ReasoningTokens})
		}
	}
	t.Files, t.Since = map[string]*fileState{path: st}, since
	return unread
}

// Report adds usage that a hook reported.
func (t *Tracker) Report(u Totals) {
	if t.Reported == nil {
		t.Reported = map[string]*Totals{}
	}
	addTo(t.Reported, u)
}
