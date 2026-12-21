package usage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// assistant renders a transcript line for one content block of a response.
func assistant(msgID, reqID, model string, in, out, cacheRead, cache1h int64) string {
	return fmt.Sprintf(`{"type":"assistant","requestId":%q,"message":{"id":%q,"model":%q,"content":[{"type":"text","text":"secret code here"}],"usage":{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":%d},"server_tool_use":{"web_search_requests":0,"web_fetch_requests":1},"speed":"standard"}}}`,
		reqID, msgID, model, in, out, cacheRead, cache1h, cache1h)
}

func write(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(text)
	f.Close()
}

func TestTotalsDeduplicatesAndSplitsSubagents(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "sess.jsonl")
	write(t, main,
		`{"type":"user","message":{"content":"hello"}}`,
		assistant("m1", "r1", "claude-opus-5-5", 2, 100, 1000, 50),
		assistant("m1", "r1", "claude-opus-5-5", 2, 100, 1000, 50), // same response, next block
		assistant("m1", "r1", "claude-opus-5-5", 2, 100, 1000, 50),
		`{"type":"attachment","attachment":{"usage":"not a usage object"}}`,
		assistant("m2", "r2", "claude-opus-5-5", 3, 200, 2000, 0),
		assistant("m3", "r3", "<synthetic>", 0, 0, 0, 0),
		assistant("m4", "r4", "claude-fable-5-1", 10, 20, 0, 0),
	)
	write(t, filepath.Join(dir, "sess", "subagents", "agent-a1.jsonl"),
		assistant("s1", "rs1", "claude-fable-5-1", 5, 7, 0, 0),
	)

	var tr Tracker
	if err := tr.Update(ClaudeTranscript, main, time.Time{}); err != nil {
		t.Fatal(err)
	}
	want := []Totals{
		{Model: "claude-fable-5-1", Speed: "standard", Requests: 1, InputTokens: 10, OutputTokens: 20, WebFetchRequests: 1},
		{Model: "claude-opus-5-5", Speed: "standard", Requests: 2, InputTokens: 5, OutputTokens: 300, CacheReadInputTokens: 3000, CacheCreation1hInputTokens: 50, WebFetchRequests: 2},
		{Model: "claude-fable-5-1", Speed: "standard", Subagent: true, Requests: 1, InputTokens: 5, OutputTokens: 7, WebFetchRequests: 1},
	}
	if got := tr.Totals(); !reflect.DeepEqual(got, want) {
		t.Errorf("Totals =\n%+v\nwant\n%+v", got, want)
	}
}

// Appended lines are read incrementally; a partial last line waits, and a
// response whose blocks straddle two reads still counts once.
func TestUpdateIsIncremental(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sess.jsonl")
	write(t, path, assistant("m1", "r1", "m", 1, 1, 0, 0))
	var tr Tracker
	tr.Update(ClaudeTranscript, path, time.Time{})

	partial := assistant("m2", "r2", "m", 1, 1, 0, 0)
	appendTo(t, path, assistant("m1", "r1", "m", 1, 1, 0, 0)+"\n"+partial[:20])
	tr.Update(ClaudeTranscript, path, time.Time{})
	if got := tr.Totals()[0].Requests; got != 1 {
		t.Fatalf("after partial append: %d requests, want 1", got)
	}
	appendTo(t, path, partial[20:]+"\n")
	tr.Update(ClaudeTranscript, path, time.Time{})
	if got := tr.Totals()[0].Requests; got != 2 {
		t.Errorf("after completing the line: %d requests, want 2", got)
	}
	tr.Update(ClaudeTranscript, path, time.Time{}) // nothing new
	if got := tr.Totals()[0].Requests; got != 2 {
		t.Errorf("re-read counted twice: %d", got)
	}
}

// A transcript that shrank was rewritten: its counts start over instead of
// adding to the old ones.
func TestRewrittenTranscriptStartsOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sess.jsonl")
	write(t, path, assistant("m1", "r1", "m", 1, 1, 0, 0), assistant("m2", "r2", "m", 1, 1, 0, 0))
	var tr Tracker
	tr.Update(ClaudeTranscript, path, time.Time{})
	write(t, path, assistant("m9", "r9", "m", 1, 1, 0, 0))
	tr.Update(ClaudeTranscript, path, time.Time{})
	if got := tr.Totals()[0].Requests; got != 1 {
		t.Errorf("requests = %d, want 1 after rewrite", got)
	}
}

// Without the 5m/1h breakdown, cache writes count as the default (5 minute)
// duration.
func TestCacheCreationWithoutBreakdown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sess.jsonl")
	write(t, path, `{"type":"assistant","requestId":"r","message":{"id":"m","model":"x","usage":{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":42}}}`)
	var tr Tracker
	tr.Update(ClaudeTranscript, path, time.Time{})
	if got := tr.Totals()[0]; got.CacheCreation5mInputTokens != 42 || got.CacheCreation1hInputTokens != 0 || got.Speed != "standard" {
		t.Errorf("totals = %+v", got)
	}
}

func TestIgnoresMissingAndUnexpectedPaths(t *testing.T) {
	var tr Tracker
	for _, p := range []string{"", "relative.jsonl", "/etc/passwd", filepath.Join(t.TempDir(), "missing.jsonl")} {
		if err := tr.Update(ClaudeTranscript, p, time.Time{}); err != nil {
			t.Errorf("Update(%q) = %v", p, err)
		}
	}
	if len(tr.Totals()) != 0 {
		t.Errorf("totals from nothing: %+v", tr.Totals())
	}
}

// tokenCount renders a Codex token_count event with a cumulative total.
func tokenCount(in, cached, out, reasoning int64) string {
	return fmt.Sprintf(`{"timestamp":"2026-10-07T12:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":%d,"total_tokens":%d},"last_token_usage":{}},"rate_limits":null}}`,
		in, cached, out, reasoning, in+out)
}

func turnContext(model string) string {
	return fmt.Sprintf(`{"timestamp":"2026-10-07T12:00:00Z","type":"turn_context","payload":{"cwd":"/r","model":%q}}`, model)
}

func TestCodexRollout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-2026-10-07T12-00-00-abc.jsonl")
	write(t, path,
		`{"timestamp":"2026-10-07T12:00:00Z","type":"session_meta","payload":{"id":"abc"}}`,
		turnContext("gpt-6"),
		`{"timestamp":"2026-10-07T12:00:00Z","type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{}}}`,
		tokenCount(1000, 0, 100, 40),
		tokenCount(1000, 0, 100, 40), // repeated: no new response
		tokenCount(2500, 900, 180, 60),
	)
	var tr Tracker
	if err := tr.Update(CodexRollout, path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	want := []Totals{{Model: "gpt-6", Speed: "standard", Requests: 2,
		InputTokens: 1600, CacheReadInputTokens: 900, OutputTokens: 180, ReasoningOutputTokens: 60}}
	if got := tr.Totals(); !reflect.DeepEqual(got, want) {
		t.Fatalf("totals = %+v\nwant %+v", got, want)
	}

	// Incremental: a new turn on another model counts only its own usage.
	appendTo(t, path, turnContext("gpt-6-mini")+"\n"+tokenCount(4000, 2000, 200, 60)+"\n")
	if err := tr.Update(CodexRollout, path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	got := tr.Totals()
	if len(got) != 2 || got[1].Model != "gpt-6-mini" || got[1].Requests != 1 ||
		got[1].InputTokens != 400 || got[1].CacheReadInputTokens != 1100 || got[1].OutputTokens != 20 {
		t.Errorf("after a second turn: %+v", got)
	}
}

// tokenCountWithLast renders a token_count event as current Codex writes it:
// the cumulative total and the response's own usage.
func tokenCountWithLast(total, last [4]int64) string {
	u := func(v [4]int64) string {
		return fmt.Sprintf(`{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":%d,"total_tokens":%d}`,
			v[0], v[1], v[2], v[3], v[0]+v[2])
	}
	return fmt.Sprintf(`{"timestamp":"2026-10-07T12:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s},"rate_limits":null}}`,
		u(total), u(last))
}

// A rollout that starts from a total it inherited (a subagent's starts from
// its parent's) counts only its own responses, and so does one whose counter
// restarted.
func TestCodexRolloutCountsEachResponseOwnUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-2026-10-07T12-00-00-abc.jsonl")
	write(t, path,
		turnContext("gpt-6"),
		tokenCountWithLast([4]int64{9_000_000, 8_000_000, 50_000, 10_000}, [4]int64{70_000, 60_000, 400, 100}),
		tokenCountWithLast([4]int64{9_000_000, 8_000_000, 50_000, 10_000}, [4]int64{70_000, 60_000, 400, 100}), // repeated
		tokenCountWithLast([4]int64{9_080_000, 8_070_000, 50_500, 10_100}, [4]int64{80_000, 70_000, 500, 100}),
		tokenCountWithLast([4]int64{90_000, 10_000, 300, 50}, [4]int64{90_000, 10_000, 300, 50}), // restarted
	)
	var tr Tracker
	if err := tr.Update(CodexRollout, path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	want := []Totals{{Model: "gpt-6", Speed: "standard", Requests: 3,
		InputTokens: 10_000 + 10_000 + 80_000, CacheReadInputTokens: 60_000 + 70_000 + 10_000,
		OutputTokens: 1200, ReasoningOutputTokens: 250}}
	if got := tr.Totals(); !reflect.DeepEqual(got, want) {
		t.Fatalf("totals = %+v\nwant %+v", got, want)
	}
}

// at adds a timestamp to a transcript line.
func at(ts, line string) string {
	return fmt.Sprintf(`{"timestamp":%q,`, ts) + line[1:]
}

// A session forked or resumed under a new id starts with a copy of its parent's
// transcript, which keeps the parent's timestamps. Only the session's own
// responses and skills count.
func TestSkipsHistoryCopiedFromAnotherSession(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "fork.jsonl")
	write(t, main,
		at("2026-11-12T09:00:00.000Z", assistant("m1", "r1", "claude-opus-5-5", 2, 100, 1000, 0)),
		command("2026-11-12T09:01:00.000Z", "greet", ""),
		skillContent("2026-11-12T09:01:00.100Z", ""),
		at("2026-11-12T10:00:00.400Z", assistant("m2", "r2", "claude-opus-5-5", 3, 200, 2000, 0)),
		command("2026-11-12T10:01:00.000Z", "review", ""),
		skillContent("2026-11-12T10:01:00.100Z", ""),
	)
	write(t, filepath.Join(dir, "fork", "subagents", "a.jsonl"),
		at("2026-11-12T09:30:00.000Z", assistant("s1", "rs1", "claude-fable-5-1", 5, 7, 0, 0)),
	)
	bornAt(t, time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC))
	var tr Tracker
	if err := tr.Update(ClaudeTranscript, main, time.Date(2026, 11, 12, 10, 0, 1, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	want := []Totals{{Model: "claude-opus-5-5", Speed: "standard", Requests: 1,
		InputTokens: 3, OutputTokens: 200, CacheReadInputTokens: 2000, WebFetchRequests: 1}}
	if got := tr.Totals(); !reflect.DeepEqual(got, want) {
		t.Errorf("Totals =\n%+v\nwant\n%+v", got, want)
	}
	if got := tr.Skills(); len(got) != 1 || got[0].Name != "review" {
		t.Errorf("Skills() = %+v, want only review", got)
	}

	// Counts that version 0.3.3 saved, without Since or Born, start over.
	var old Tracker
	old.Update(ClaudeTranscript, main, time.Time{})
	old.Born = time.Time{}
	old.Update(ClaudeTranscript, main, time.Date(2026, 11, 12, 10, 0, 1, 0, time.UTC))
	if got := old.Totals(); !reflect.DeepEqual(got, want) {
		t.Errorf("Totals after an older version's counts =\n%+v\nwant\n%+v", got, want)
	}
}

// requests is the number of responses counted.
func requests(tr *Tracker) int64 {
	var n int64
	for _, tot := range tr.Totals() {
		n += tot.Requests
	}
	return n
}

// bornAt makes Update see every transcript as created at the given time.
func bornAt(t *testing.T, at time.Time) {
	t.Helper()
	saved := fileBirth
	fileBirth = func(string) time.Time { return at }
	t.Cleanup(func() { fileBirth = saved })
}

// Hooks can start logging after the session started, e.g. once a dependency
// install adds the binary the hooks run. The session's own earlier responses,
// in the main transcript and in subagents', still count.
func TestCountsOwnLinesFromBeforeFirstHook(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "sess.jsonl")
	write(t, main,
		command("2026-11-12T09:00:00.500Z", "greet", ""),
		skillContent("2026-11-12T09:00:01.000Z", ""),
		at("2026-11-12T09:00:02.000Z", assistant("m1", "r1", "claude-opus-5-5", 2, 100, 0, 0)),
		at("2026-11-12T10:00:00.000Z", assistant("m2", "r2", "claude-opus-5-5", 3, 200, 0, 0)),
	)
	write(t, filepath.Join(dir, "sess", "subagents", "a.jsonl"),
		at("2026-11-12T09:30:00.000Z", assistant("s1", "rs1", "claude-fable-5-1", 5, 7, 0, 0)),
	)
	bornAt(t, time.Date(2026, 11, 12, 9, 0, 1, 0, time.UTC))
	firstHook := time.Date(2026, 11, 12, 9, 45, 0, 0, time.UTC)
	var tr Tracker
	if err := tr.Update(ClaudeTranscript, main, firstHook); err != nil {
		t.Fatal(err)
	}
	if requests(&tr) != 3 {
		t.Errorf("Totals = %+v, want all 3 requests", tr.Totals())
	}
	if got := tr.Skills(); len(got) != 1 || got[0].Name != "greet" {
		t.Errorf("Skills() = %+v, want greet", got)
	}
	// Versions 0.4.0 and older start over when Since isn't their session start.
	if !tr.Since.Equal(firstHook) {
		t.Errorf("Since = %v, want the first hook %v", tr.Since, firstHook)
	}
}

// Counts that version 0.4.0 or older made, skipping lines before the first
// hook, are redone. Counts that skip the same lines are kept, also when such a
// version dropped Born.
func TestRecountsWhenTranscriptBirthMovesStart(t *testing.T) {
	main := filepath.Join(t.TempDir(), "sess.jsonl")
	write(t, main,
		at("2026-11-12T09:00:02.000Z", assistant("m1", "r1", "m", 1, 1, 0, 0)),
		at("2026-11-12T10:00:00.000Z", assistant("m2", "r2", "m", 1, 1, 0, 0)),
	)
	firstHook := time.Date(2026, 11, 12, 9, 45, 0, 0, time.UTC)

	bornAt(t, time.Time{}) // no creation time: lines before the first hook are skipped, as before
	var tr Tracker
	tr.Update(ClaudeTranscript, main, firstHook)
	if got := requests(&tr); got != 1 {
		t.Fatalf("requests without a creation time = %d, want 1", got)
	}

	bornAt(t, time.Date(2026, 11, 12, 9, 0, 1, 0, time.UTC))
	tr.Update(ClaudeTranscript, main, firstHook)
	if got := requests(&tr); got != 2 {
		t.Errorf("requests once the creation time is known = %d, want 2", got)
	}

	// Version 0.4.0 or older saved the counts and dropped Born.
	data, _ := json.Marshal(tr)
	var older Tracker
	json.Unmarshal(data, &older)
	older.Born = time.Time{}
	older.Files[main].Totals = map[string]*Totals{} // emptied: only a recount brings the counts back
	older.Update(ClaudeTranscript, main, firstHook)
	if got := requests(&older); got != 2 {
		t.Errorf("requests after an older version saved the counts = %d, want 2", got)
	}

	// A transcript created after the first hook, as a fork's can be: the
	// counts skip the same lines, so they are kept.
	bornAt(t, firstHook.Add(5*time.Second))
	older.Born = time.Time{}
	older.Files[main].Totals = map[string]*Totals{} // emptied: a recount would show
	older.Update(ClaudeTranscript, main, firstHook)
	if got := requests(&older); got != 0 {
		t.Errorf("requests = %d, want the saved counts kept", got)
	}
}

// Born is saved with the counts, so a later run reads only what was appended. A file
// re-created later doesn't move the start, or the counted lines would be dropped.
func TestKeepsEarliestTranscriptBirthAcrossRuns(t *testing.T) {
	main := filepath.Join(t.TempDir(), "sess.jsonl")
	write(t, main, at("2026-11-12T09:00:02.000Z", assistant("m1", "r1", "m", 1, 1, 0, 0)))
	firstHook := time.Date(2026, 11, 12, 9, 45, 0, 0, time.UTC)
	bornAt(t, time.Date(2026, 11, 12, 9, 0, 1, 0, time.UTC))
	var tr Tracker
	tr.Update(ClaudeTranscript, main, firstHook)

	data, _ := json.Marshal(tr)
	var saved Tracker
	json.Unmarshal(data, &saved)
	saved.Files[main].Totals = map[string]*Totals{} // emptied: a recount would show
	appendTo(t, main, at("2026-11-12T10:00:00.000Z", assistant("m2", "r2", "m", 1, 1, 0, 0))+"\n")
	saved.Update(ClaudeTranscript, main, firstHook)
	if got := requests(&saved); got != 1 {
		t.Errorf("requests = %d, want only the appended one", got)
	}

	bornAt(t, time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC))
	tr.Update(ClaudeTranscript, main, firstHook)
	if got := requests(&tr); got != 2 {
		t.Errorf("requests after the file was re-created = %d, want 2", got)
	}
}

// The creation time counts only when it is before the first hook, and lines up to birthSlack
// before it count. Otherwise the first hook is the start, as Since is cut to whole seconds.
func TestTranscriptBirthSlack(t *testing.T) {
	main := filepath.Join(t.TempDir(), "sess.jsonl")
	write(t, main,
		at("2026-11-12T09:59:58.500Z", assistant("m1", "r1", "m", 1, 1, 0, 0)),
		at("2026-11-12T09:59:59.500Z", assistant("m2", "r2", "m", 1, 1, 0, 0)),
		at("2026-11-12T10:05:00.700Z", assistant("m3", "r3", "m", 1, 1, 0, 0)),
	)
	bornAt(t, time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC))
	var tr Tracker
	tr.Update(ClaudeTranscript, main, time.Date(2026, 11, 12, 10, 5, 0, 0, time.UTC))
	if got := requests(&tr); got != 2 {
		t.Errorf("requests = %d, want the 2 from less than %v before the creation", got, birthSlack)
	}

	// A fork created half a second after its first hook, with the parent's last
	// response copied from just before it.
	fork := filepath.Join(t.TempDir(), "fork.jsonl")
	write(t, fork, at("2026-11-12T10:04:59.950Z", assistant("m3", "r3", "m", 1, 1, 0, 0)))
	bornAt(t, time.Date(2026, 11, 12, 10, 5, 0, 500_000_000, time.UTC))
	var f Tracker
	f.Update(ClaudeTranscript, fork, time.Date(2026, 11, 12, 10, 5, 0, 0, time.UTC))
	if got := requests(&f); got != 0 {
		t.Errorf("requests = %d, want the copied response skipped", got)
	}
}

// When the main transcript is gone, its saved creation time still holds and the
// subagents' transcripts are still read.
func TestReadsSubagentsWhenMainTranscriptIsGone(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "sess.jsonl")
	sub := filepath.Join(dir, "sess", "subagents", "a.jsonl")
	write(t, main, at("2026-11-12T09:00:02.000Z", assistant("m1", "r1", "m", 1, 1, 0, 0)))
	write(t, sub, at("2026-11-12T09:30:00.000Z", assistant("s1", "rs1", "m", 1, 1, 0, 0)))
	saved := fileBirth
	t.Cleanup(func() { fileBirth = saved })
	fileBirth = func(path string) time.Time {
		if _, err := os.Stat(path); err != nil {
			return time.Time{}
		}
		return time.Date(2026, 11, 12, 9, 0, 1, 0, time.UTC)
	}
	firstHook := time.Date(2026, 11, 12, 9, 45, 0, 0, time.UTC)
	var tr Tracker
	tr.Update(ClaudeTranscript, main, firstHook)
	os.Remove(main)
	appendTo(t, sub, at("2026-11-12T09:50:00.000Z", assistant("s2", "rs2", "m", 1, 1, 0, 0))+"\n")
	tr.Update(ClaudeTranscript, main, firstHook)
	if got := requests(&tr); got != 3 {
		t.Errorf("requests = %d, want 3", got)
	}
}

// Codex doesn't copy a parent's lines into a fork, so a rollout's lines from before the session
// start are its own.
func TestCodexCountsLinesFromBeforeSessionStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-2026-10-07T12-00-00-abc.jsonl")
	write(t, path,
		turnContext("gpt-6"),
		tokenCount(1000, 0, 100, 40), // at 12:00
		strings.Replace(tokenCount(2500, 900, 180, 60), "12:00:00", "13:00:00", 1),
	)
	saved := fileBirth
	t.Cleanup(func() { fileBirth = saved })
	fileBirth = func(string) time.Time {
		t.Error("creation time looked up for a Codex rollout")
		return time.Time{}
	}
	var tr Tracker
	if err := tr.Update(CodexRollout, path, time.Date(2026, 10, 7, 12, 30, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	want := []Totals{{Model: "gpt-6", Speed: "standard", Requests: 2,
		InputTokens: 1600, CacheReadInputTokens: 900, OutputTokens: 180, ReasoningOutputTokens: 60}}
	if got := tr.Totals(); !reflect.DeepEqual(got, want) {
		t.Fatalf("totals = %+v\nwant %+v", got, want)
	}
}

// Transcript lines as Claude Code writes them around slash commands.
func command(at, name, args string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"role":"user","content":"<command-message>%s</command-message>\n<command-name>/%s</command-name>\n<command-args>%s</command-args>"}}`, at, name, name, args)
}

func localCaveat(at string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"isMeta":true,"message":{"role":"user","content":"<local-command-caveat>The command below was run directly in Claude Code.</local-command-caveat>"}}`, at)
}

func skillContent(at, toolUseID string) string {
	source := ""
	if toolUseID != "" {
		source = fmt.Sprintf(`"sourceToolUseID":%q,`, toolUseID)
	}
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"isMeta":true,%s"message":{"role":"user","content":[{"type":"text","text":"Base directory for this skill: /r/.claude/skills/x\n\nDo the thing."}]}}`, at, source)
}

func prompt(at, text string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"role":"user","content":%q}}`, at, text)
}

func TestSkillsTypedByTheDeveloper(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "s.jsonl")
	write(t, main,
		prompt("2026-11-12T10:00:00.000Z", "/tmp is full, why?"), // not a command
		prompt("2026-11-12T10:01:00.000Z", "/nonexistent hi"),    // no such command
		localCaveat("2026-11-12T10:02:00.000Z"),                  // a built-in...
		command("2026-11-12T10:02:00.000Z", "context", ""),       // ...has no skill content
		command("2026-11-12T10:03:00.000Z", "greet", "world"),    // a typed skill
		skillContent("2026-11-12T10:03:00.100Z", ""),
		prompt("2026-11-12T10:04:00.000Z", "greet Bob with the skill"), // the model loads it:
		skillContent("2026-11-12T10:04:05.000Z", "toolu_1"),            // hooks report that one
		// A prompt quoting a command's tags isn't the command.
		prompt("2026-11-12T10:04:30.000Z", "why is <command-name>/deploy</command-name> logged?"),
		skillContent("2026-11-12T10:04:31.000Z", ""),
	)
	// A subagent's transcript holds no typed commands of the developer's.
	write(t, filepath.Join(dir, "s", "subagents", "a.jsonl"),
		command("2026-11-12T10:05:00.000Z", "greet", ""), skillContent("2026-11-12T10:05:00.100Z", ""))
	var tr Tracker
	if err := tr.Update(ClaudeTranscript, main, time.Time{}); err != nil {
		t.Fatal(err)
	}
	want := []Skill{{At: time.Date(2026, 11, 12, 10, 3, 0, 1e8, time.UTC), Name: "greet"}}
	if got := tr.Skills(); !reflect.DeepEqual(got, want) {
		t.Errorf("Skills() = %+v, want %+v", got, want)
	}

	// The command and its content can land in separate reads.
	appendTo(t, main, command("2026-11-12T10:06:00.000Z", "plugin:review", "")+"\n")
	tr.Update(ClaudeTranscript, main, time.Time{})
	appendTo(t, main, skillContent("2026-11-12T10:06:00.100Z", "")+"\n")
	tr.Update(ClaudeTranscript, main, time.Time{})
	if got := tr.Skills(); len(got) != 2 || got[1].Name != "plugin:review" {
		t.Errorf("Skills() across reads = %+v", got)
	}
}

// Codex adds a skill the developer typed ($greet) as a message of its own;
// the model loading one itself just reads its SKILL.md.
func TestCodexSkillsTypedByTheDeveloper(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-2026-11-12T13-56-58-abc.jsonl")
	userMessage := func(at, text string) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}}`, at, text)
	}
	write(t, path,
		userMessage("2026-11-12T18:57:00.300Z", "$greet world"),
		userMessage("2026-11-12T18:57:00.308Z", "<skill>\n<name>greet</name>\n<path>/r/.agents/skills/greet/SKILL.md</path>\n---\nname: greet\n---\nSay hello.\n</skill>"),
		userMessage("2026-11-12T18:58:00.000Z", "what does <skill>\n<name>x</name> mean?"), // the developer's own text
		`{"timestamp":"2026-11-12T18:59:00.000Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"tools.exec_command({cmd:\"cat .agents/skills/greet/SKILL.md\"})"}}`,
	)
	var tr Tracker
	if err := tr.Update(CodexRollout, path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	want := []Skill{{At: time.Date(2026, 11, 12, 18, 57, 0, 308e6, time.UTC), Name: "greet"}}
	if got := tr.Skills(); !reflect.DeepEqual(got, want) {
		t.Errorf("Skills() = %+v, want %+v", got, want)
	}
}

// A null entry in a saved tracker counts as a file not read yet.
func TestNullFileEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sess.jsonl")
	write(t, path, assistant("m1", "r1", "m", 1, 1, 0, 0))
	var tr Tracker
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"files":{%q:null}}`, path)), &tr); err != nil {
		t.Fatal(err)
	}
	if got := tr.Totals(); len(got) != 0 {
		t.Errorf("Totals = %+v, want none", got)
	}
	if got := tr.Skills(); len(got) != 0 {
		t.Errorf("Skills = %+v, want none", got)
	}
	if err := tr.Update(ClaudeTranscript, path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := tr.Totals(); len(got) != 1 || got[0].Requests != 1 {
		t.Errorf("Totals after Update = %+v, want 1 request", got)
	}
}

// Counts saved before the session start changed (or by an older version,
// without one) are kept while the transcript to recount is gone.
func TestKeepsCountsWhenTranscriptIsGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sess.jsonl")
	write(t, path, assistant("m1", "r1", "m", 1, 1, 0, 0))
	var tr Tracker
	if err := tr.Update(ClaudeTranscript, path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := tr.Update(ClaudeTranscript, path, time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if got := tr.Totals(); len(got) != 1 || got[0].Requests != 1 {
		t.Errorf("Totals = %+v, want the 1 request counted before", got)
	}
}

func TestKeepsCountsOfGoneSubagentTranscript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sess.jsonl")
	sub := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-1.jsonl")
	write(t, path, assistant("m1", "r1", "m", 1, 1, 0, 0))
	write(t, sub, assistant("m2", "r2", "m", 1, 1, 0, 0))
	var tr Tracker
	if err := tr.Update(ClaudeTranscript, path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	if err := tr.Update(ClaudeTranscript, path, time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	var requests int64
	for _, tot := range tr.Totals() {
		requests += tot.Requests
	}
	if requests != 2 {
		t.Errorf("Totals = %+v, want both requests counted before", tr.Totals())
	}

	// Once the file is back, it is counted again with the new start.
	write(t, sub, at("2026-11-12T09:00:00Z", assistant("m2", "r2", "m", 1, 1, 0, 0)),
		at("2026-11-12T11:00:00Z", assistant("m3", "r3", "m", 1, 1, 0, 0)))
	if err := tr.Update(ClaudeTranscript, path, time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	requests = 0
	for _, tot := range tr.Totals() {
		requests += tot.Requests
	}
	if requests != 2 {
		t.Errorf("Totals = %+v, want the main request and the subagent's own one", tr.Totals())
	}
}

func TestBirthTimeOfNewFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sess.jsonl")
	before := time.Now()
	write(t, path, "{}")
	born := birthTime(path)
	if born.IsZero() {
		t.Skip("the file system doesn't record creation times")
	}
	if d := born.Sub(before); d < -time.Second || d > time.Minute {
		t.Errorf("birthTime = %v, want about %v", born, before)
	}
	time.Sleep(20 * time.Millisecond)
	appendTo(t, path, "{}\n")
	if got := birthTime(path); !got.Equal(born) {
		t.Errorf("birthTime after an append = %v, want %v", got, born)
	}
}

func TestUnrecordedBirthTimeIsUnknown(t *testing.T) {
	if got := known(time.Unix(0, 0)); !got.IsZero() {
		t.Errorf("known(1970) = %v, want zero", got)
	}
}
