package usage

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// copilotLines are trimmed from Copilot CLI 1.0.112's events.jsonl: a main
// agent's request, a subagent's, another model's, and events without usage.
var copilotLines = []string{
	`{"type":"session.start","data":{"sessionId":"s1","producer":"copilot-agent","copilotVersion":"1.0.112"},"id":"e1","timestamp":"2026-11-15T19:24:13.369Z","parentId":null}`,
	`{"type":"session.model_change","data":{"source":"startup","newModel":"claude-sonnet-5.5"},"id":"e2","timestamp":"2026-11-15T19:24:13.400Z","parentId":"e1"}`,
	`{"type":"user.message","data":{"content":"Replace line2 in a.txt"},"id":"e3","timestamp":"2026-11-15T19:24:14.500Z","parentId":"e2"}`,
	`{"type":"session.usage_record","data":{"usage":{"model":"claude-sonnet-5.5","responseModel":"claude-sonnet-5-5","inputTokens":26316,"outputTokens":123,"cacheReadTokens":18762,"cacheWriteTokens":7550,"reasoningTokens":0,"initiator":"user"}},"id":"e4","timestamp":"2026-11-15T19:24:16.000Z","parentId":"e3"}`,
	`{"type":"assistant.message","data":{"model":"claude-sonnet-5.5","content":"","toolRequests":[{"toolCallId":"t1","name":"edit"}]},"id":"e5","timestamp":"2026-11-15T19:24:16.100Z","parentId":"e4"}`,
	`{"type":"session.usage_record","data":{"usage":{"model":"gpt-5.6-sol","inputTokens":13257,"outputTokens":42,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":11,"initiator":"sub-agent"}},"agentId":"a1","id":"e6","timestamp":"2026-11-15T19:24:17.000Z","parentId":"e5"}`,
	`{"type":"assistant.message","data":{"model":"gpt-5.6-sol","content":"Created e.txt.","toolRequests":[]},"agentId":"a1","id":"e7","timestamp":"2026-11-15T19:24:17.100Z","parentId":"e6"}`,
	`{"type":"session.usage_record","data":{"usage":{"model":"claude-sonnet-5.5","inputTokens":27806,"outputTokens":180,"cacheReadTokens":27706,"cacheWriteTokens":98,"reasoningTokens":0,"initiator":"agent"}},"id":"e8","timestamp":"2026-11-15T19:24:18.000Z","parentId":"e7"}`,
	`{"type":"assistant.message","data":{"model":"claude-sonnet-5.5","content":"All five steps ran.","toolRequests":[]},"id":"e9","timestamp":"2026-11-15T19:24:18.100Z","parentId":"e8"}`,
	`{"type":"assistant.message","data":{"model":"claude-sonnet-5.5","content":"","toolRequests":[]},"id":"e10","timestamp":"2026-11-15T19:24:18.200Z","parentId":"e9"}`,
	`{"type":"hook.start","data":{"hookInvocationId":"h1","hookType":"agentStop","input":{"sessionId":"a1","agentId":"a1","parentAgentId":"s1","timestamp":1794770658250}},"agentId":"a1","id":"e11","timestamp":"2026-11-15T19:24:18.250Z","parentId":"e10"}`,
	`{"type":"hook.start","data":{"hookInvocationId":"h2","hookType":"agentStop","input":{"sessionId":"s1","timestamp":1794770658300}},"id":"e12","timestamp":"2026-11-15T19:24:18.300Z","parentId":"e11"}`,
}

func TestCopilotEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session-state", "s1", "events.jsonl")
	write(t, path, copilotLines...)
	var tr Tracker
	if err := tr.Update(CopilotEvents, path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	want := []Totals{
		{Model: "claude-sonnet-5.5", Speed: "standard", Requests: 2,
			InputTokens: 4 + 2, CacheReadInputTokens: 18762 + 27706, CacheCreation5mInputTokens: 7550 + 98, OutputTokens: 123 + 180},
		{Model: "gpt-5.6-sol", Speed: "standard", Subagent: true, Requests: 1,
			InputTokens: 13257, OutputTokens: 42, ReasoningOutputTokens: 11},
	}
	if got := tr.Totals(); !reflect.DeepEqual(got, want) {
		t.Errorf("totals:\n got %+v\nwant %+v", got, want)
	}

	// Read incrementally: a further request counts once.
	appendTo(t, path, copilotLines[3]+"\n")
	if err := tr.Update(CopilotEvents, path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := tr.Totals()[0].Requests; got != 3 {
		t.Errorf("requests after an appended record = %d, want 3", got)
	}
}

// The reply of each of the main agent's turns is read with the usage, by the
// turn's end, for the session's turn to take.
func TestCopilotReplies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	write(t, path, copilotLines...)
	var tr Tracker
	update := func() {
		t.Helper()
		if err := tr.Update(CopilotEvents, path, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	update()
	end := ReplyKey(time.Date(2026, 11, 15, 19, 24, 18, 300e6, time.UTC))
	if reply, ok := tr.TakeReply(end); !ok || reply != "All five steps ran." {
		t.Errorf("reply = %q, %v", reply, ok)
	}
	if _, ok := tr.TakeReply(end); ok {
		t.Error("a reply taken twice")
	}
	if _, ok := tr.TakeReply(ReplyKey(time.Date(2026, 11, 15, 19, 24, 18, 250e6, time.UTC))); ok {
		t.Error("a subagent's turn end counted as the main agent's")
	}

	// A turn whose end isn't in the events yet has no reply yet, and its
	// earlier message isn't one; read on, it has.
	later := time.Date(2026, 11, 15, 19, 30, 0, 0, time.UTC)
	appendTo(t, path, `{"type":"user.message","data":{"content":"and now?"},"id":"e13"}`+"\n"+
		`{"type":"assistant.message","data":{"content":"Looking into it."},"id":"e14"}`+"\n")
	update()
	if _, ok := tr.TakeReply(ReplyKey(later)); ok {
		t.Error("a reply before the turn ended")
	}
	appendTo(t, path, `{"type":"assistant.message","data":{"content":"Now done."},"id":"e15"}`+"\n"+
		fmt.Sprintf(`{"type":"hook.start","data":{"hookType":"agentStop","input":{"sessionId":"s1","timestamp":%d}},"id":"e16"}`, later.UnixMilli())+"\n")
	update()
	if reply, ok := tr.TakeReply(ReplyKey(later)); !ok || reply != "Now done." {
		t.Errorf("reply read on = %q, %v", reply, ok)
	}

	// A turn that ended on a tool call has no reply, and says so.
	last := later.Add(time.Minute)
	appendTo(t, path, `{"type":"user.message","data":{"content":"once more"},"id":"e17"}`+"\n"+
		fmt.Sprintf(`{"type":"hook.start","data":{"hookType":"agentStop","input":{"sessionId":"s1","timestamp":%d}},"id":"e18"}`, last.UnixMilli())+"\n")
	update()
	if reply, ok := tr.TakeReply(ReplyKey(last)); !ok || reply != "" {
		t.Errorf("reply of a turn without one = %q, %v", reply, ok)
	}
}

// However many turns end between two reads, every reply is kept for its turn;
// only ones no turn took are dropped, once they're old.
func TestCopilotRepliesKeptUntilDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	start := time.Date(2026, 11, 15, 19, 0, 0, 0, time.UTC)
	var lines []string
	for i := range 100 {
		lines = append(lines, fmt.Sprintf(`{"type":"assistant.message","data":{"content":"reply %d"}}`, i),
			fmt.Sprintf(`{"type":"hook.start","data":{"hookType":"agentStop","input":{"timestamp":%d}}}`, start.Add(time.Duration(i)*time.Minute).UnixMilli()))
	}
	write(t, path, lines...)
	var tr Tracker
	if err := tr.Update(CopilotEvents, path, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if reply, ok := tr.TakeReply(ReplyKey(start)); !ok || reply != "reply 0" {
		t.Errorf("first of 100 turns = %q, %v", reply, ok)
	}
	tr.DropReplies(start.Add(50 * time.Minute))
	if _, ok := tr.TakeReply(ReplyKey(start.Add(49 * time.Minute))); ok {
		t.Error("kept an old reply no turn took")
	}
	if reply, ok := tr.TakeReply(ReplyKey(start.Add(50 * time.Minute))); !ok || reply != "reply 50" {
		t.Errorf("dropped a recent reply: %q, %v", reply, ok)
	}
}
