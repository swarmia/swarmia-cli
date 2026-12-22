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

func TestReportedUsage(t *testing.T) {
	var tr Tracker
	tr.Report(Totals{Model: "m", Speed: "standard", Requests: 1, InputTokens: 5, OutputTokens: 1})
	tr.Report(Totals{Model: "m", Speed: "standard", Requests: 1, InputTokens: 7, OutputTokens: 2})
	want := []Totals{{Model: "m", Speed: "standard", Requests: 2, InputTokens: 12, OutputTokens: 3}}
	if got := tr.Totals(); !reflect.DeepEqual(got, want) {
		t.Errorf("totals = %+v, want %+v", got, want)
	}
}
