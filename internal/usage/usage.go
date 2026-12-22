// Package usage totals the tokens a coding agent's model calls consumed in a
// session, read from the agent's own transcript files, as most agents' hooks don't
// carry token counts. The Grok Build desktop app's do (see Tracker.Report).
//
// Only usage fields are parsed and nothing but the totals is kept, with one
// exception: the names of the skills the developer invoked by typing their
// command (see Skill), for which the messages that name a skill are read. Reading is incremental: each
// file keeps a byte offset, so a long session's transcript is read once
// overall, not once per run.
//
// Claude Code writes a transcript per session, plus one per subagent under
// <transcript>/subagents/. Each API response is written once per content
// block, so the same (message id, request id) appears on several consecutive
// lines with identical usage; only the first counts (the same rule as
// ccusage).
//
// A Claude Code session forked or resumed under a new id starts with a copy of
// its parent's transcript, timestamps included, so lines from before the session
// started aren't counted.
//
// Codex writes a "rollout" per session, with a token_count event after each
// model response holding the session's cumulative usage so far; the model is
// in the turn_context lines before it. A response's usage is the difference
// between consecutive totals. Codex counts cached input within input tokens,
// and reasoning within output tokens; Totals follows Claude's convention, input
// tokens excluding cache reads.
//
// GitHub Copilot writes a session's events to
// ~/.copilot/session-state/<session>/events.jsonl, with a session.usage_record
// event per model request, its subagents' too (marked with their agentId).
// Copilot counts cache reads and writes within input tokens, and reasoning
// within output tokens.
//
// The grok CLI keeps a session's usage per turn in a usage.json of its own, and
// counts cached input within input tokens. The Grok Build desktop app has no such
// file: its hooks report each turn's usage (see Tracker.Report).
//
// Cost isn't computed here: prices change and depend on contracts, so the
// server derives cost from these counts.
package usage

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Totals is one bucket of usage: a model at a speed, in the main session or in
// its subagents.
type Totals struct {
	Model    string `json:"model"`
	Speed    string `json:"speed,omitempty"` // "standard" or "fast" (priced differently)
	Subagent bool   `json:"subagent,omitempty"`

	Requests                   int64 `json:"requests"`
	InputTokens                int64 `json:"input_tokens"`
	OutputTokens               int64 `json:"output_tokens"`
	CacheReadInputTokens       int64 `json:"cache_read_input_tokens"`
	CacheCreation5mInputTokens int64 `json:"cache_creation_5m_input_tokens"`
	CacheCreation1hInputTokens int64 `json:"cache_creation_1h_input_tokens"`
	ReasoningOutputTokens      int64 `json:"reasoning_output_tokens,omitempty"` // part of OutputTokens (Codex, Copilot, grok)
	WebSearchRequests          int64 `json:"web_search_requests,omitempty"`
	WebFetchRequests           int64 `json:"web_fetch_requests,omitempty"`
}

func (t *Totals) add(o Totals) {
	t.Requests += o.Requests
	t.InputTokens += o.InputTokens
	t.OutputTokens += o.OutputTokens
	t.CacheReadInputTokens += o.CacheReadInputTokens
	t.CacheCreation5mInputTokens += o.CacheCreation5mInputTokens
	t.CacheCreation1hInputTokens += o.CacheCreation1hInputTokens
	t.ReasoningOutputTokens += o.ReasoningOutputTokens
	t.WebSearchRequests += o.WebSearchRequests
	t.WebFetchRequests += o.WebFetchRequests
}

// Format is a transcript format: which agent wrote it.
type Format int

const (
	ClaudeTranscript Format = iota // Claude Code's session transcript
	CodexRollout                   // Codex's session rollout
	CopilotEvents                  // GitHub Copilot's session events
	GrokUsage                      // the grok CLI's usage file, found from its transcript
)

// Tracker accumulates usage across a session's transcript files.
type Tracker struct {
	Files map[string]*fileState `json:"files"`
	// Since is the session start the counts skip lines before. When it changes,
	// or wasn't recorded by an older version, counting starts over.
	Since time.Time `json:"since"`
	// Reported is usage that hooks reported, for agents without a file to read.
	Reported map[string]*Totals `json:"reported,omitempty"`
}

type fileState struct {
	Offset int64              `json:"offset"`
	Totals map[string]*Totals `json:"totals,omitempty"`
	Skills []Skill            `json:"skills,omitempty"`
	// Recount marks counts kept from before Since changed, while the file
	// couldn't be read. They are redone once it can be.
	Recount bool `json:"recount,omitempty"`
	claudeState
	codexState
	copilotState
	grokState
}

// claudeState is the last response counted, whose further content blocks
// repeat its usage.
type claudeState struct {
	LastKey string `json:"last_key,omitempty"`
	// Command is the last slash command the transcript recorded, until a
	// skill's content confirms it was a skill (see claudeSkill).
	Command string `json:"command,omitempty"`
}

// Skill is a skill the developer invoked by typing its command (/name in
// Claude Code, $name in Codex), as opposed to one the model loaded itself:
// Claude Code's Skill tool, which hooks report, or Codex reading SKILL.md.
type Skill struct {
	At   time.Time `json:"at"`
	Name string    `json:"name"`
}

// codexState is the model of the current turn, and the last cumulative total
// (to tell a new response from a repeated count).
type codexState struct {
	Model     string      `json:"model,omitempty"`
	LastTotal *codexUsage `json:"last_total,omitempty"`
}

// Update reads whatever was appended to the session's transcript (and, for
// Claude Code, its subagents' transcripts) since the last call. Claude Code's
// lines from before since are skipped. A file that shrank was rewritten, so it is re-read from
// the start.
func (t *Tracker) Update(format Format, transcriptPath string, since time.Time) error {
	if format == GrokUsage {
		return t.updateGrok(transcriptPath, since)
	}
	if !filepath.IsAbs(transcriptPath) || !strings.HasSuffix(transcriptPath, ".jsonl") {
		return nil // not a transcript path we recognise
	}
	if t.Files == nil || !t.Since.Equal(since) {
		if _, err := os.Stat(transcriptPath); err != nil {
			// Keep the counts there are until they can be redone.
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		files := map[string]*fileState{}
		for path, st := range t.Files {
			if _, err := os.Stat(path); err != nil && st != nil {
				st.Recount = true
				files[path] = st
			}
		}
		t.Files, t.Since = files, since
	}
	files := []string{transcriptPath}
	if format == ClaudeTranscript {
		sub, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(transcriptPath, ".jsonl"), "subagents", "*.jsonl"))
		files = append(files, sub...)
	}
	var firstErr error
	for i, path := range files {
		st := t.Files[path]
		if st != nil && st.Recount {
			if _, err := os.Stat(path); err != nil {
				continue
			}
			st = nil
		}
		if st == nil {
			st = &fileState{}
			t.Files[path] = st
		}
		if err := st.read(path, format, i > 0, since); err != nil && firstErr == nil && !os.IsNotExist(err) {
			firstErr = err
		}
	}
	return firstErr
}

// Totals returns the usage summed over all files, one entry per (model,
// speed, subagent), sorted.
func (t *Tracker) Totals() []Totals {
	merged := map[string]*Totals{}
	for _, st := range t.Files {
		if st == nil {
			continue // a null entry in a corrupted session file
		}
		for _, v := range st.Totals {
			addTo(merged, *v)
		}
	}
	for _, v := range t.Reported {
		addTo(merged, *v)
	}
	out := make([]Totals, 0, len(merged))
	for _, v := range merged {
		out = append(out, *v)
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Subagent != out[b].Subagent {
			return !out[a].Subagent
		}
		if out[a].Model != out[b].Model {
			return out[a].Model < out[b].Model
		}
		return out[a].Speed < out[b].Speed
	})
	return out
}

// TakeReply returns the reply of the Copilot turn that ended at key (see
// ReplyKey), "" if it ended without one, and forgets it. ok is false if the
// turn's end isn't in its events yet.
func (t *Tracker) TakeReply(key string) (reply string, ok bool) {
	for _, st := range t.Files {
		if st == nil {
			continue
		}
		if reply, ok = st.Replies[key]; ok {
			delete(st.Replies, key)
			return reply, true
		}
	}
	return "", false
}

// DropReplies forgets the replies of turns that ended before the given time
// and that no turn took: ones whose Stop wasn't logged.
func (t *Tracker) DropReplies(before time.Time) {
	for _, st := range t.Files {
		if st == nil {
			continue
		}
		for key := range st.Replies {
			if ReplyKeyTime(key).Before(before) {
				delete(st.Replies, key)
			}
		}
	}
}

// Skills returns the skills the developer invoked, in order.
func (t *Tracker) Skills() []Skill {
	var out []Skill
	for _, st := range t.Files {
		if st == nil {
			continue
		}
		out = append(out, st.Skills...)
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].At.Before(out[b].At) })
	return out
}

// entry is the part of a transcript line usage needs.
type entry struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	RequestID string    `json:"requestId"`
	Message   struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *struct {
			InputTokens              int64  `json:"input_tokens"`
			OutputTokens             int64  `json:"output_tokens"`
			CacheReadInputTokens     int64  `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64  `json:"cache_creation_input_tokens"`
			Speed                    string `json:"speed"`
			CacheCreation            *struct {
				Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
				Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
			} `json:"cache_creation"`
			ServerToolUse *struct {
				WebSearchRequests int64 `json:"web_search_requests"`
				WebFetchRequests  int64 `json:"web_fetch_requests"`
			} `json:"server_tool_use"`
		} `json:"usage"`
	} `json:"message"`
}

// The markers prefilter lines before JSON parsing: most transcript lines are
// tool results and attachments without usage.
var (
	usageMarker       = []byte(`"usage"`)
	tokenCountMarker  = []byte(`"token_count"`)
	turnContextMarker = []byte(`"turn_context"`)
)

// codexUsage is Codex's token usage record.
type codexUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

// codexLine is the part of a Codex rollout line usage needs.
type codexLine struct {
	Type    string `json:"type"`
	Payload struct {
		Type  string `json:"type"`
		Model string `json:"model"`
		Info  *struct {
			TotalTokenUsage *codexUsage `json:"total_token_usage"`
			LastTokenUsage  *codexUsage `json:"last_token_usage"`
		} `json:"info"`
	} `json:"payload"`
}

// codexLine folds in one rollout line if it's a turn context (the model) or a
// token count. A token count whose cumulative total changed is a new
// response, and its own usage (last_token_usage) is what's counted. The
// total can't be differenced instead: a rollout can start from a total it
// inherited (a subagent's starts from its parent's), and the counter can
// restart, and either would book everything before as one response.
func (st *fileState) codexLine(line []byte) {
	st.codexSkill(line)
	if !bytes.Contains(line, tokenCountMarker) && !bytes.Contains(line, turnContextMarker) {
		return
	}
	var l codexLine
	if json.Unmarshal(line, &l) != nil {
		return
	}
	if l.Type == "turn_context" && l.Payload.Model != "" {
		st.Model = l.Payload.Model
	}
	info := l.Payload.Info
	if l.Type != "event_msg" || l.Payload.Type != "token_count" || info == nil || info.TotalTokenUsage == nil {
		return // e.g. a rate-limit update without usage
	}
	cur := *info.TotalTokenUsage
	if st.LastTotal != nil && cur == *st.LastTotal {
		return // repeated, no new response
	}
	resp := codexUsage{}
	switch {
	case info.LastTokenUsage != nil && info.LastTokenUsage.TotalTokens > 0:
		resp = *info.LastTokenUsage
	case st.LastTotal != nil && cur.TotalTokens >= st.LastTotal.TotalTokens:
		// Older Codex without the response's own usage: the difference.
		last := *st.LastTotal
		resp = codexUsage{InputTokens: cur.InputTokens - last.InputTokens,
			CachedInputTokens:     cur.CachedInputTokens - last.CachedInputTokens,
			OutputTokens:          cur.OutputTokens - last.OutputTokens,
			ReasoningOutputTokens: cur.ReasoningOutputTokens - last.ReasoningOutputTokens,
			TotalTokens:           cur.TotalTokens - last.TotalTokens}
	default:
		resp = cur // the first count, or a restarted counter
	}
	st.LastTotal = &cur
	model := st.Model
	if model == "" {
		model = "unknown"
	}
	t := Totals{Model: model, Speed: "standard", Requests: 1,
		InputTokens:           resp.InputTokens - resp.CachedInputTokens,
		CacheReadInputTokens:  resp.CachedInputTokens,
		OutputTokens:          resp.OutputTokens,
		ReasoningOutputTokens: resp.ReasoningOutputTokens}
	st.addTotals(t)
}

// copied tells if a line is from before the session started, i.e. copied from
// the session it was forked or resumed from. Lines without a time count.
func copied(at, since time.Time) bool {
	return !at.IsZero() && at.Before(since)
}

func (st *fileState) addTotals(t Totals) { addTo(st.Totals, t) }

func addTo(totals map[string]*Totals, t Totals) {
	bucket := t.Model + "\x00" + t.Speed
	if t.Subagent {
		bucket += "\x00sub"
	}
	if b, ok := totals[bucket]; ok {
		b.add(t)
	} else {
		totals[bucket] = &t
	}
}

func (st *fileState) read(path string, format Format, subagent bool, since time.Time) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() < st.Offset {
		*st = fileState{} // rewritten: start over
	}
	if fi.Size() == st.Offset {
		return nil
	}
	if _, err := f.Seek(st.Offset, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	// Only complete lines; a partial last line is read next time.
	end := bytes.LastIndexByte(data, '\n')
	if end < 0 {
		return nil
	}
	if st.Totals == nil {
		st.Totals = map[string]*Totals{}
	}
	for _, line := range bytes.Split(data[:end], []byte("\n")) {
		switch format {
		case CodexRollout:
			st.codexLine(line)
		case CopilotEvents:
			st.copilotLine(line)
			st.copilotTurnLine(line)
		default:
			st.claudeLine(line, subagent, since)
		}
	}
	st.Offset += int64(end + 1)
	return nil
}

// A typed command is recorded as a user message holding
// <command-name>/name</command-name>. Built-in commands are recorded the same
// way, so only the skill's content that follows confirms a skill: a meta
// message starting with skillMarker. When the model loads a skill with its
// Skill tool, that message names the tool call (sourceToolUseID) instead.
var (
	commandMarker = []byte("<command-name>")
	skillMarker   = []byte("Base directory for this skill:")
	commandName   = regexp.MustCompile(`<command-name>/?([^<\s]+)</command-name>`)
)

// skillEntry is the part of a transcript line claudeSkill needs.
type skillEntry struct {
	Type            string          `json:"type"`
	Timestamp       time.Time       `json:"timestamp"`
	IsMeta          bool            `json:"isMeta"`
	SourceToolUseID string          `json:"sourceToolUseID"`
	Message         json.RawMessage `json:"message"`
}

// claudeSkill notes a typed command, and records it as a skill when the
// skill's content follows.
func (st *fileState) claudeSkill(line []byte, since time.Time) {
	command, skill := bytes.Contains(line, commandMarker), bytes.Contains(line, skillMarker)
	if !command && !skill {
		return
	}
	var e skillEntry
	if json.Unmarshal(line, &e) != nil || e.Type != "user" || copied(e.Timestamp, since) {
		return
	}
	text := messageText(e.Message)
	switch {
	case e.IsMeta && strings.HasPrefix(text, string(skillMarker)):
		if e.SourceToolUseID == "" && st.Command != "" {
			st.Skills = append(st.Skills, Skill{At: e.Timestamp.UTC(), Name: st.Command})
		}
		st.Command = ""
	case !e.IsMeta && strings.HasPrefix(text, "<command-"):
		// Only the command's own message: a prompt can quote the tags.
		if m := commandName.FindStringSubmatch(text); m != nil {
			st.Command = m[1]
		}
	}
}

// messageText is a user message's text: its content string, or its text
// blocks joined.
func messageText(msg json.RawMessage) string {
	var m struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(msg, &m) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	json.Unmarshal(m.Content, &blocks)
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "text" {
			b.WriteString(bl.Text)
		}
	}
	return b.String()
}

// Codex adds a typed skill to the conversation as a user message of its own:
// <skill>\n<name>name</name>\n<path>…/SKILL.md</path>, then the skill. The
// model loading a skill itself just reads the file.
var (
	codexSkillMarker = []byte(`<skill>\n<name>`) // as JSON-encoded
	codexSkillName   = regexp.MustCompile(`^<skill>\n<name>([^<\s]+)</name>`)
)

// codexSkillLine is the part of a rollout line codexSkill needs.
type codexSkillLine struct {
	Timestamp time.Time `json:"timestamp"`
	Type      string    `json:"type"`
	Payload   struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"payload"`
}

// codexSkill records a skill the developer typed.
func (st *fileState) codexSkill(line []byte) {
	if !bytes.Contains(line, codexSkillMarker) {
		return
	}
	var l codexSkillLine
	if json.Unmarshal(line, &l) != nil || l.Type != "response_item" ||
		l.Payload.Type != "message" || l.Payload.Role != "user" || len(l.Payload.Content) == 0 {
		return
	}
	for _, c := range l.Payload.Content {
		if m := codexSkillName.FindStringSubmatch(c.Text); m != nil {
			st.Skills = append(st.Skills, Skill{At: l.Timestamp.UTC(), Name: m[1]})
			return
		}
	}
}

// claudeLine folds in one transcript line if it's an API response's usage,
// and in the main transcript notes typed skills.
func (st *fileState) claudeLine(line []byte, subagent bool, since time.Time) {
	if !subagent {
		st.claudeSkill(line, since)
	}
	if !bytes.Contains(line, usageMarker) {
		return
	}
	var e entry
	if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.Message.Usage == nil {
		return
	}
	key := e.Message.ID + ":" + e.RequestID
	if key == st.LastKey {
		return // another content block of the same response
	}
	st.LastKey = key
	if copied(e.Timestamp, since) {
		return
	}
	if e.Message.Model == "" || strings.HasPrefix(e.Message.Model, "<") {
		return // e.g. <synthetic> placeholders for errors
	}
	u := e.Message.Usage
	speed := u.Speed
	if speed == "" {
		speed = "standard" // older transcripts omit it; fast mode always sets it
	}
	t := Totals{Model: e.Message.Model, Speed: speed, Subagent: subagent, Requests: 1,
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CacheReadInputTokens: u.CacheReadInputTokens}
	if c := u.CacheCreation; c != nil {
		t.CacheCreation5mInputTokens, t.CacheCreation1hInputTokens = c.Ephemeral5m, c.Ephemeral1h
	} else {
		t.CacheCreation5mInputTokens = u.CacheCreationInputTokens // the default cache duration
	}
	if s := u.ServerToolUse; s != nil {
		t.WebSearchRequests, t.WebFetchRequests = s.WebSearchRequests, s.WebFetchRequests
	}
	st.addTotals(t)
}
