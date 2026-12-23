package report

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/swarmia/swarmia-cli/internal/events"
)

// grokRec is a record of a Grok Build event, logged sec seconds into the session.
func grokRec(sec int, payload string) events.Record {
	return events.Record{LoggedAt: t0.Add(time.Duration(sec) * time.Second).Format(time.RFC3339), Agent: "cursor", Format: 3, Event: json.RawMessage(payload)}
}

const (
	grokPrompt = `{"hookEventName":"x","session_id":"s","hook_event_name":"UserPromptSubmit","prompt":"hi"}`
	grokWrite  = `{"hookEventName":"x","session_id":"s","hook_event_name":"PostToolUse","tool_name":"write","tool_use_id":"u","tool_input":{"file_path":"/none/a","content":"x\n"},"tool_response":{"EditsApplied":{"absolute_path":"/none/a","new_string":"x\n"}}}`
	grokStop   = `{"session_id":"s","hook_event_name":"stop","cursor_version":"3","model":"m","status":"completed","input_tokens":10,"output_tokens":2}`
)

func checkGrok(t *testing.T, s *Session, turns, tools int, requests int64) {
	t.Helper()
	if s == nil {
		t.Fatal("no session")
	}
	var got int64
	if s.Usage != nil {
		for _, u := range s.Usage.Totals() {
			got += u.Requests
		}
	}
	if s.Agent != "cursor" || len(s.Turns) != turns || len(s.Tools) != tools || got != requests {
		t.Errorf("agent %s, %d turns, %d tools, %d requests; want cursor, %d, %d, %d", s.Agent, len(s.Turns), len(s.Tools), got, turns, tools, requests)
	}
}

// A fork's usage file starts with its parent's turns, and the last may have ended in the
// second the fork started. The fork's own first turn may end in that second too.
func TestUsageOfGrokFork(t *testing.T) {
	session := filepath.Join(t.TempDir(), "sessions", "%2Frepo", "s")
	if err := os.MkdirAll(session, 0o700); err != nil {
		t.Fatal(err)
	}
	at := func(ms int) string { return t0.Add(time.Duration(ms) * time.Millisecond).Format(time.RFC3339Nano) }
	turn := func(ms, calls int) string {
		return fmt.Sprintf(`{"endedAt":%q,"modelUsage":{"g":{"inputTokens":5,"outputTokens":1,"modelCalls":%d}}}`, at(ms), calls)
	}
	if err := os.WriteFile(filepath.Join(session, "usage.json"), []byte(`{"turns":[`+turn(25, 100)+`,`+turn(900, 3)+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	transcript, _ := json.Marshal(filepath.Join(session, "updates.jsonl"))
	event := func(name string, ms int) string {
		return fmt.Sprintf(`{"hookEventName":"x","session_id":"s","hook_event_name":%q,"prompt":"hi","timestamp":%q,"transcript_path":%s}`, name, at(ms), transcript)
	}
	// Hooks that run at the same time can log their events in another order.
	sessions := map[string]*Session{}
	Fold(sessions, []events.Record{grokRec(0, event("UserPromptSubmit", 500)), grokRec(0, event("SessionStart", 400))}, "")
	UpdateUsage([]*Session{sessions["s"]}, t0)
	checkGrok(t, sessions["s"], 1, 0, 3)
}

// A run killed after it saved sessions leaves the log to be folded again.
func TestGrokReplayAfterKill(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	unrecorded := grokRec(5, grokWrite)
	unrecorded.Snapshot = events.SnapshotNoOriginal
	writeLog(t, path, []events.Record{grokRec(0, grokPrompt), unrecorded, grokRec(9, grokStop)})
	log, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	opts := ProcessOptions{LogPath: path, StateDir: dir, Wait: true, Now: t0.Add(time.Hour)}
	for range 2 {
		res, err := Process(opts)
		if err != nil || len(res.Sessions) != 1 {
			t.Fatalf("%d sessions, %v", len(res.Sessions), err)
		}
		checkGrok(t, res.Sessions[0], 1, 1, 1)
		if n := res.Sessions[0].EditsUnrecorded; n != 1 {
			t.Errorf("unrecorded = %d, want 1", n)
		}
		if err := os.WriteFile(path, log, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A subagent's prompts and stops are part of its parent's turn.
func TestFoldGrokSubagent(t *testing.T) {
	sub := func(event string) string {
		return `{"hookEventName":"x","session_id":"child","agent_type":"g","transcript_path":"/h/projects/p/agent-transcripts/s/subagents/child/child.jsonl","hook_event_name":"` + event + `","reason":"end_turn","last_assistant_message":"sub","prompt":"do it"}`
	}
	sessions := map[string]*Session{}
	Fold(sessions, []events.Record{grokRec(0, grokPrompt), grokRec(1, sub("UserPromptSubmit")), grokRec(2, sub("Stop")), grokRec(3, sub("SessionEnd"))}, "")
	s := sessions["s"]
	if len(sessions) != 1 || s == nil || len(s.Turns) != 1 || s.Turns[0].EndedAt != nil || s.Turns[0].Response != "" || s.Ended {
		t.Errorf("sessions = %+v", s)
	}
}

// When a background task ends, grok goes on without a prompt event. Its Stop has the id
// of a turn of its own; one with the prompt's id again is the same turn, kept going by a hook.
func TestFoldGrokAutomaticTurn(t *testing.T) {
	event := func(sec int, name, id, rest string) events.Record {
		return grokRec(sec, fmt.Sprintf(`{"hookEventName":"x","session_id":"s","hook_event_name":%q,"promptId":%q%s}`, name, id, rest))
	}
	stop := func(sec int, id, reply string) events.Record {
		return event(sec, "Stop", id, `,"reason":"end_turn","last_assistant_message":"`+reply+`"`)
	}
	sessions := map[string]*Session{}
	for _, recs := range [][]events.Record{
		{event(0, "UserPromptSubmit", "p1", `,"prompt":"one"`), stop(10, "p1", "checking"), stop(20, "p1", "waiting")},
		{grokRec(60, strings.Replace(grokWrite, `"u"`, `"v"`, 1)), stop(70, "wake1", "seen"), stop(90, "wake2", "seen too")},
		{event(100, "UserPromptSubmit", "p2", `,"prompt":"two"`), stop(110, "wake3", "late"), stop(120, "p2", "done")},
	} {
		if failed := Fold(sessions, recs, ""); len(failed) != 0 {
			t.Fatal(failed)
		}
	}
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	end := func(sec int) *time.Time { e := at(sec); return &e }
	want := []Turn{
		{At: at(0), Text: "one", ID: "p1", EndedAt: end(20), Response: "waiting"},
		{At: at(60), Automatic: true, ID: "wake1", EndedAt: end(70), Response: "seen"},
		{At: at(90), Automatic: true, ID: "wake2", EndedAt: end(90), Response: "seen too"},
		{At: at(100), Text: "two", ID: "p2", EndedAt: end(120), Response: "done"},
		{At: at(110), Automatic: true, ID: "wake3", EndedAt: end(110), Response: "late"},
	}
	if s := sessions["s"]; !reflect.DeepEqual(s.Turns, want) {
		t.Errorf("turns = %+v", s.Turns)
	}
}

// The desktop app sends a stop hook's follow-up like a developer's prompt, and none when it
// goes on after a background task. A background subagent's work comes before such a turn.
func TestFoldCursorDesktopAutomaticTurns(t *testing.T) {
	event := func(sec int, name, turn, rest string) events.Record {
		return grokRec(sec, fmt.Sprintf(`{"session_id":"s","hook_event_name":%q,"generation_id":%q,"cursor_version":"headless"%s}`, name, turn, rest))
	}
	stop := func(sec int, turn string, loop int) events.Record {
		return event(sec, "stop", turn, fmt.Sprintf(`,"status":"completed","loop_count":%d`, loop))
	}
	read := func(sec int, session, parent string) events.Record {
		return grokRec(sec, fmt.Sprintf(`{"session_id":%q,"hook_event_name":"postToolUse","generation_id":"s","cursor_version":"headless","tool_name":"Read","tool_use_id":"u%d","tool_input":{"file_path":"/none/a"}%s}`, session, sec, parent))
	}
	sessions := map[string]*Session{}
	for _, recs := range [][]events.Record{
		{event(0, "beforeSubmitPrompt", "g1", `,"prompt":"one"`), stop(10, "g1", 0), event(10, "beforeSubmitPrompt", "g2", `,"prompt":"go on"`)},
		{stop(20, "g2", 1), read(30, "child", `,"parent_agent_id":"s"`), read(40, "s", ""), stop(50, "g3", 0)},
		{event(60, "beforeSubmitPrompt", "g4", `,"prompt":"two"`), event(70, "stop", "g4", `,"status":"aborted","loop_count":0`)},
		{event(80, "beforeSubmitPrompt", "g5", `,"prompt":"for a subagent","parent_agent_id":"s"`)},
	} {
		if failed := Fold(sessions, recs, ""); len(failed) != 0 {
			t.Fatal(failed)
		}
	}
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	end := func(sec int) *time.Time { e := at(sec); return &e }
	want := []Turn{
		{At: at(0), Text: "one", ID: "g1", EndedAt: end(10)},
		{At: at(10), Automatic: true, ID: "g2", EndedAt: end(20)},
		{At: at(40), Automatic: true, ID: "g3", EndedAt: end(50)},
		{At: at(60), Text: "two", ID: "g4"},
	}
	s := sessions["s"]
	if len(sessions) != 1 || s == nil || !reflect.DeepEqual(s.Turns, want) {
		t.Errorf("%d sessions, s = %+v", len(sessions), s)
	}
}

// A desktop subagent's own subagent names only the subagent, whose events can be from an earlier run.
func TestFoldCursorDesktopNestedSubagent(t *testing.T) {
	read := func(sec int, session, parent string) events.Record {
		return grokRec(sec, fmt.Sprintf(`{"session_id":%q,"parent_agent_id":%q,"hook_event_name":"postToolUse","cursor_version":"headless","tool_name":"Read","tool_use_id":"u%d","tool_input":{"file_path":"/none/a"}}`, session, parent, sec))
	}
	for name, runs := range map[string][][]events.Record{
		"one run":    {{read(0, "child", "s"), read(1, "nested", "child"), read(2, "deeper", "nested")}},
		"three runs": {{read(0, "child", "s")}, {read(1, "nested", "child")}, {read(2, "deeper", "nested")}},
	} {
		sessions := map[string]*Session{}
		for _, recs := range runs {
			if failed := Fold(sessions, recs, ""); len(failed) != 0 {
				t.Fatal(failed)
			}
		}
		if s := sessions["s"]; len(sessions) != 1 || s == nil || len(s.Tools) != 3 {
			t.Errorf("%s: %d sessions, s = %+v", name, len(sessions), s)
		}
	}
}

// If no receipt could be written, each hook logs the event. Its usage counts once.
func TestFoldGrokEventLoggedTwice(t *testing.T) {
	sessions := map[string]*Session{}
	Fold(sessions, []events.Record{grokRec(0, grokPrompt), grokRec(5, grokStop), grokRec(6, grokStop)}, "")
	checkGrok(t, sessions["s"], 1, 0, 1)
}

// Which session a subagent's events are in doesn't change: not during a run, not between
// runs, and not when a killed run's records are folded again.
func TestGrokSubagentKeepsItsSession(t *testing.T) {
	for _, tc := range []struct {
		name           string
		before, after  bool // whether grok names the parent before the first run, and after it
		again          bool // the first run's records are folded again
		inTop, inChild int
	}{
		{"named late", false, true, false, 0, 2},
		{"parent deleted", true, false, false, 2, 0},
		{"killed, parent deleted", true, false, true, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			grok, log, st := filepath.Join(dir, "sessions", "repo"), filepath.Join(dir, "events.jsonl"), Store{Dir: filepath.Join(dir, "store")}
			name := func(named bool) {
				os.RemoveAll(filepath.Join(grok, "top"))
				if named {
					if err := os.MkdirAll(filepath.Join(grok, "top", "subagents", "child"), 0o700); err != nil {
						t.Fatal(err)
					}
				}
			}
			line := func(sec int, id, agentType, event, rest string) string {
				rec := grokRec(sec, fmt.Sprintf(`{"hookEventName":"x","session_id":%q,"agent_type":%q,"hook_event_name":%q,"transcript_path":%q%s}`,
					id, agentType, event, filepath.Join(grok, id, "updates.jsonl"), rest))
				data, err := json.Marshal(rec)
				if err != nil {
					t.Fatal(err)
				}
				return string(data) + "\n"
			}
			tool := func(sec int) string {
				return line(sec, "child", "g", "PostToolUse", fmt.Sprintf(`,"tool_name":"read_file","tool_use_id":"u%d"`, sec))
			}
			run := func(records string) map[string]*Session {
				if err := os.WriteFile(log, []byte(records), 0o600); err != nil {
					t.Fatal(err)
				}
				stored, _, err := st.List()
				if err != nil {
					t.Fatal(err)
				}
				byID := map[string]*Session{}
				for _, s := range stored {
					byID[s.ID] = s
				}
				if _, err := foldLog(log, &st, byID, nil, "", t0); err != nil {
					t.Fatal(err)
				}
				return byID
			}
			name(tc.before)
			first := line(0, "top", "", "UserPromptSubmit", `,"prompt":"hi"`) + tool(1)
			run(first)
			name(tc.after)
			second := tool(2)
			if tc.again {
				second = first + second
			}
			got := run(second)
			tools := func(id string) int {
				if s := got[id]; s != nil {
					return len(s.Tools)
				}
				return 0
			}
			if tools("top") != tc.inTop || tools("child") != tc.inChild || len(got["top"].Turns) != 1 {
				t.Errorf("%d and %d tool calls, %d turns; want %d, %d and 1", tools("top"), tools("child"), len(got["top"].Turns), tc.inTop, tc.inChild)
			}
		})
	}
}
