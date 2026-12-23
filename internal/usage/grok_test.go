package usage

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestGrokUsage(t *testing.T) {
	home := t.TempDir()
	transcript := filepath.Join(home, "projects", "p", "agent-transcripts", "s1", "s1.jsonl")
	path := filepath.Join(home, "sessions", "s1", "usage.json")
	since := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	const (
		inherited = `{"endedAt":"2026-12-21T10:00:00Z","modelUsage":{"grok-4.7":{"inputTokens":9,"outputTokens":9,"modelCalls":9}}}`
		first     = `{"endedAt":"2026-12-22T15:31:05.303576+00:00","modelUsage":{"grok-4.7":{"inputTokens":58675,"outputTokens":313,"cachedReadTokens":35968,"cacheCreationTokens":0,"reasoningTokens":182,"modelCalls":2}}}`
		second    = `{"endedAt":"2026-12-22T15:40:00Z","modelUsage":{"grok-4.7":{"inputTokens":100,"outputTokens":10,"cachedReadTokens":60,"cacheCreationTokens":30,"reasoningTokens":1,"modelCalls":1}}}`
	)
	var tr Tracker
	update := func() []Totals {
		t.Helper()
		if err := tr.Update(GrokUsage, transcript, since); err != nil {
			t.Fatal(err)
		}
		return tr.Totals()
	}
	if got := update(); len(got) != 0 {
		t.Errorf("without a usage file: %+v", got)
	}

	write(t, path, `{"session":{"inputTokens":1},"turns":[`+inherited+`,`+first+`]}`)
	want := Totals{Model: "grok-4.7", Speed: "standard", Requests: 2, InputTokens: 58675 - 35968,
		CacheReadInputTokens: 35968, OutputTokens: 313, ReasoningOutputTokens: 182}
	if got := update(); !reflect.DeepEqual(got, []Totals{want}) {
		t.Errorf("one turn: %+v", got)
	}
	if got := update(); !reflect.DeepEqual(got, []Totals{want}) {
		t.Errorf("read again: %+v", got)
	}

	// grok rewrites the whole file each turn; earlier turns count once.
	write(t, path, `{"turns":[`+inherited+`,`+first+`,`+second+`]}`)
	want.add(Totals{Requests: 1, InputTokens: 10, CacheReadInputTokens: 60, CacheCreation5mInputTokens: 30, OutputTokens: 10, ReasoningOutputTokens: 1})
	if got := update(); !reflect.DeepEqual(got, []Totals{want}) {
		t.Errorf("two turns: %+v", got)
	}

	// A turn that doesn't parse leaves the others.
	write(t, path, `{"turns":[`+first+`,{"endedAt":7},`+second+`]}`)
	if err := tr.Update(GrokUsage, transcript, since); err == nil {
		t.Error("no error for a malformed turn")
	}
	if got := tr.Totals(); !reflect.DeepEqual(got, []Totals{want}) {
		t.Errorf("with a malformed turn: %+v", got)
	}

	// So does a file with less than was counted before, such as one with renamed fields.
	for _, turns := range []string{first, `{"endedAt":"2026-12-22T15:31:05Z","modelUsage":{"grok-4.7":{"tokensIn":5}}}`} {
		write(t, path, `{"turns":[`+turns+`]}`)
		if err := tr.Update(GrokUsage, transcript, since); err == nil {
			t.Error("no error for a file with less usage")
		}
		if got := tr.Totals(); !reflect.DeepEqual(got, []Totals{want}) {
			t.Errorf("with less usage: %+v", got)
		}
	}

	// The counts outlive the file, and one that doesn't parse.
	write(t, path, `{"turns":[`)
	if err := tr.Update(GrokUsage, transcript, since); err == nil {
		t.Error("no error for a torn file")
	}
	os.Remove(path)
	if got := update(); !reflect.DeepEqual(got, []Totals{want}) {
		t.Errorf("after the file is gone: %+v", got)
	}
}

// A session's file has its subagents' turns too, each with the subagent's session in its id.
func TestGrokSubagentUsage(t *testing.T) {
	home := t.TempDir()
	write(t, filepath.Join(home, "sessions", "s1", "usage.json"), `{"turns":[
		{"turnNumber":1,"turnId":"usage:sub1:47:0:1797964675245","endedAt":"2026-12-22T18:37:55Z","modelUsage":{"grok-4.7":{"inputTokens":40,"outputTokens":4,"modelCalls":2}}},
		{"turnNumber":1,"turnId":"usage:sub2:48:0:1797964680280","endedAt":"2026-12-22T18:38:00Z","modelUsage":{"grok-4.7":{"inputTokens":50,"outputTokens":5,"modelCalls":2}}},
		{"turnNumber":1,"turnId":"a5b58371-c2fd","endedAt":"2026-12-22T18:38:01Z","modelUsage":{"grok-4.7":{"inputTokens":172,"outputTokens":17,"modelCalls":5}}},
		{"turnNumber":2,"turnId":"usage:s1:49:0:1797964681000","endedAt":"2026-12-22T18:38:17Z","modelUsage":{"grok-4.7":{"inputTokens":8,"outputTokens":3,"modelCalls":1}}}
	]}`)
	var tr Tracker
	err := tr.Update(GrokUsage, filepath.Join(home, "projects", "p", "agent-transcripts", "s1", "s1.jsonl"), time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	want := []Totals{
		{Model: "grok-4.7", Speed: "standard", Requests: 6, InputTokens: 180, OutputTokens: 20},
		{Model: "grok-4.7", Speed: "standard", Subagent: true, Requests: 4, InputTokens: 90, OutputTokens: 9},
	}
	if got := tr.Totals(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// Without its background service, grok keeps the file next to the transcript, and its turns
// have no ids. They include their subagents' usage.
func TestGrokStoredUsage(t *testing.T) {
	session := filepath.Join(t.TempDir(), "sessions", "%2Frepo", "s1")
	write(t, filepath.Join(session, "usage.json"), `{"sessionId":"s1","turns":[
		{"turnNumber":1,"endedAt":"2026-12-22T17:00:00Z","modelUsage":{"grok-4.6":{"inputTokens":9,"outputTokens":9,"modelCalls":9}}},
		{"turnNumber":2,"endedAt":"2026-12-22T18:38:01Z","modelUsage":{"grok-4.6":{"inputTokens":4014,"outputTokens":140,"cachedReadTokens":400,"modelCalls":4}}}
	]}`)
	var tr Tracker
	if err := tr.Update(GrokUsage, filepath.Join(session, "updates.jsonl"), time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	want := []Totals{{Model: "grok-4.6", Speed: "standard", Requests: 4, InputTokens: 3614, CacheReadInputTokens: 400, OutputTokens: 140}}
	if got := tr.Totals(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestReportedUsage(t *testing.T) {
	var tr Tracker
	tr.Report(Totals{Model: "m", Speed: "standard", Requests: 1, InputTokens: 5, OutputTokens: 1})
	tr.Report(Totals{Model: "m", Speed: "standard", Requests: 1, InputTokens: 7, OutputTokens: 2})
	want := []Totals{{Model: "m", Speed: "standard", Requests: 2, InputTokens: 12, OutputTokens: 3}}
	if got := tr.Totals(); !reflect.DeepEqual(got, want) {
		t.Errorf("totals = %+v, want %+v", got, want)
	}
}

// What was counted isn't lost when a session's file is found by another path, or has
// another form.
func TestGrokUsageKept(t *testing.T) {
	home := t.TempDir()
	since := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	turn := func(calls string) string {
		return `{"turns":[{"endedAt":"2026-12-22T16:00:00Z","modelUsage":{"m":{"inputTokens":10,"modelCalls":` + calls + `}}}]}`
	}
	standard := filepath.Join(home, "sessions", "%2Frepo", "s1", "updates.jsonl")
	unified := filepath.Join(home, "projects", "p", "agent-transcripts", "s1", "s1.jsonl")
	write(t, filepath.Join(filepath.Dir(standard), "usage.json"), turn("9"))
	write(t, filepath.Join(home, "sessions", "s1", "usage.json"), turn("1"))
	var tr Tracker
	if err := tr.Update(GrokUsage, standard, since); err != nil {
		t.Fatal(err)
	}
	if err := tr.Update(GrokUsage, unified, since); err == nil || tr.Totals()[0].Requests != 9 {
		t.Errorf("by another path: %v, %+v", err, tr.Totals())
	}
	write(t, filepath.Join(home, "sessions", "s1", "usage.json"), `{"rounds":[]}`)
	if err := tr.Update(GrokUsage, unified, since); err == nil || tr.Totals()[0].Requests != 9 {
		t.Errorf("in another form: %v, %+v", err, tr.Totals())
	}
}
