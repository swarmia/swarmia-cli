package usage

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// copilotUsageMarker prefilters Copilot event lines: most are messages, tool
// calls and hook runs.
var copilotUsageMarker = []byte(`"session.usage_record"`)

// copilotUsageLine is the part of a Copilot session.usage_record event usage
// needs.
type copilotUsageLine struct {
	Type    string `json:"type"`
	AgentID string `json:"agentId"` // set for a subagent's requests
	Data    struct {
		Usage struct {
			Model            string `json:"model"`
			InputTokens      int64  `json:"inputTokens"`
			OutputTokens     int64  `json:"outputTokens"`
			CacheReadTokens  int64  `json:"cacheReadTokens"`
			CacheWriteTokens int64  `json:"cacheWriteTokens"`
			ReasoningTokens  int64  `json:"reasoningTokens"`
		} `json:"usage"`
	} `json:"data"`
}

// copilotLine folds in one event line if it's a request's usage.
func (st *fileState) copilotLine(line []byte) {
	if !bytes.Contains(line, copilotUsageMarker) {
		return
	}
	var l copilotUsageLine
	if json.Unmarshal(line, &l) != nil || l.Type != "session.usage_record" {
		return
	}
	u := l.Data.Usage
	model := u.Model
	if model == "" {
		model = "unknown"
	}
	st.addTotals(Totals{Model: model, Speed: "standard", Subagent: l.AgentID != "", Requests: 1,
		InputTokens:                max(u.InputTokens-u.CacheReadTokens-u.CacheWriteTokens, 0),
		CacheReadInputTokens:       u.CacheReadTokens,
		CacheCreation5mInputTokens: u.CacheWriteTokens,
		OutputTokens:               u.OutputTokens,
		ReasoningOutputTokens:      u.ReasoningTokens})
}

// Turn ends and replies in Copilot's events: Copilot's Stop payload doesn't
// carry the turn's reply, and when its Stop hook runs, the reply isn't in the
// events yet. So the reply is read here, as the events are read for usage,
// and kept by the turn end's ReplyKey until the session's turn takes it (see
// TakeReply).
var (
	copilotMessageMarker  = []byte(`"assistant.message"`)
	copilotPromptMarker   = []byte(`"user.message"`)
	copilotTurnStopMarker = []byte(`"agentStop"`)
)

// maxCopilotReplies bounds the replies kept for turns that haven't taken them,
// such as ones whose Stop wasn't logged.
const maxCopilotReplies = 32

// copilotState is the main agent's reply so far in the current turn, and the
// replies of ended turns that their session's turns haven't taken yet, by
// ReplyKey; "" for a turn that ended without one.
type copilotState struct {
	Reply   string            `json:"copilot_reply,omitempty"`
	Replies map[string]string `json:"copilot_replies,omitempty"`
}

// copilotTurnLine is the part of a message or hook event the replies need.
type copilotTurnLine struct {
	Type    string `json:"type"`
	AgentID string `json:"agentId"` // set for a subagent's events
	Data    struct {
		Content  string `json:"content"`
		HookType string `json:"hookType"`
		Input    struct {
			AgentID   string `json:"agentId"`
			Timestamp int64  `json:"timestamp"` // Unix milliseconds, as in the hook's payload
		} `json:"input"`
	} `json:"data"`
}

// copilotTurnLine follows the main agent's turns: its last message with text
// before the turn's end, which the agentStop hook's start marks, is the reply.
func (st *fileState) copilotTurnLine(line []byte) {
	if !bytes.Contains(line, copilotMessageMarker) && !bytes.Contains(line, copilotPromptMarker) &&
		!bytes.Contains(line, copilotTurnStopMarker) {
		return
	}
	var l copilotTurnLine
	if json.Unmarshal(line, &l) != nil || l.AgentID != "" || l.Data.Input.AgentID != "" {
		return // a torn line, or a subagent's
	}
	switch {
	case l.Type == "user.message":
		st.Reply = ""
	case l.Type == "assistant.message" && strings.TrimSpace(l.Data.Content) != "":
		st.Reply = l.Data.Content
	case l.Type == "hook.start" && l.Data.HookType == "agentStop" && l.Data.Input.Timestamp != 0:
		if st.Replies == nil {
			st.Replies = map[string]string{}
		}
		st.Replies[replyKey(l.Data.Input.Timestamp)] = st.Reply
		st.Reply = "" // a stop hook can make the agent go on, into a new reply
		for len(st.Replies) > maxCopilotReplies {
			delete(st.Replies, slices.MinFunc(slices.Collect(maps.Keys(st.Replies)), compareReplyKeys))
		}
	}
}

// ReplyKey identifies a Copilot turn's end in its events: the Stop payload's
// timestamp, which the agentStop hook's start records too.
func ReplyKey(stopped time.Time) string { return replyKey(stopped.UnixMilli()) }

func replyKey(ms int64) string { return strconv.FormatInt(ms, 10) }

func compareReplyKeys(a, b string) int {
	x, _ := strconv.ParseInt(a, 10, 64)
	y, _ := strconv.ParseInt(b, 10, 64)
	return cmp.Compare(x, y)
}
