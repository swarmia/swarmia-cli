package attribution

import (
	"encoding/json"
	"path/filepath"
	"strings"
)

// CursorTool is what a Grok Build (formerly Cursor) tool does to files.
type CursorTool int

const (
	CursorOther   CursorTool = iota
	CursorRewrite            // writes a whole file, new or not
	CursorReplace            // replaces text in a file
)

// CursorToolKind classifies a tool by the name hooks report: the desktop app's
// Write, and the grok CLI's write and search_replace.
func CursorToolKind(name string) CursorTool {
	switch name {
	case "Write", "write":
		return CursorRewrite
	case "search_replace":
		return CursorReplace
	}
	return CursorOther
}

// cursorReplacement is one replaced span, with the lines around it. LinePrefix is
// the unchanged start of its first line.
type cursorReplacement struct {
	OldString     string `json:"old_string"`
	NewString     string `json:"new_string"`
	ContextBefore string `json:"context_before"`
	ContextAfter  string `json:"context_after"`
	LinePrefix    string `json:"line_prefix"`
}

// in returns the replacement's surroundings with text in its place.
func (r cursorReplacement) in(text string) string {
	s := r.ContextBefore + r.LinePrefix + text
	if s != "" && r.ContextAfter != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s + r.ContextAfter
}

// CursorApplied is the edit a grok CLI edit tool reports in its result.
type CursorApplied struct {
	cursorReplacement
	AbsolutePath string `json:"absolute_path"`
	Edits        struct {
		Details []cursorReplacement `json:"details"`
	} `json:"edits"`
}

// ParseCursorApplied reads a tool_response. ok is false if it reports no edit: the
// edit failed, or the result was too large for a hook payload.
func ParseCursorApplied(response json.RawMessage) (applied CursorApplied, ok bool) {
	var r struct {
		EditsApplied *CursorApplied `json:"EditsApplied"`
	}
	if json.Unmarshal(response, &r) != nil || r.EditsApplied == nil {
		return CursorApplied{}, false
	}
	return *r.EditsApplied, true
}

// CursorEdits extracts the edit in a Grok Build PostToolUse payload, if it says
// what was replaced. The desktop app's don't: log-hook finds their changes.
func CursorEdits(payload []byte, locate Locator) []Edit {
	var ev struct {
		HookEventName string `json:"hook_event_name"`
		ToolName      string `json:"tool_name"`
		Cwd           string `json:"cwd"`
		ToolInput     struct {
			FilePath  string `json:"file_path"`
			Content   string `json:"content"`
			OldString string `json:"old_string"`
			NewString string `json:"new_string"`
		} `json:"tool_input"`
		ToolResponse    json.RawMessage `json:"tool_response"`
		InputTruncated  bool            `json:"toolInputTruncated"`
		ResultTruncated bool            `json:"toolResultTruncated"`
	}
	if json.Unmarshal(payload, &ev) != nil || ev.HookEventName != "PostToolUse" {
		return nil
	}
	kind := CursorToolKind(ev.ToolName)
	if kind == CursorOther {
		return nil
	}
	path := ev.ToolInput.FilePath
	if !filepath.IsAbs(path) {
		path = filepath.Join(ev.Cwd, path)
	}
	applied, ok := ParseCursorApplied(ev.ToolResponse)
	switch {
	case ok && applied.AbsolutePath != "":
		path = applied.AbsolutePath
	case !ok && kind == CursorReplace && ev.ResultTruncated && !ev.InputTruncated:
		applied.OldString, applied.NewString = ev.ToolInput.OldString, ev.ToolInput.NewString
	case !ok:
		return nil
	}
	if !filepath.IsAbs(path) {
		return nil
	}
	root, rel, found := locate(filepath.Clean(path))
	if !found {
		return nil
	}
	replaced := applied.Edits.Details
	if len(replaced) == 0 {
		replaced = []cursorReplacement{applied.cursorReplacement}
	}
	e := Edit{Root: root, Path: rel}
	for _, r := range replaced {
		e.Hunks = append(e.Hunks, diffHunks(r.in(r.OldString), r.in(r.NewString))...)
	}
	if len(e.Hunks) == 0 {
		return nil
	}
	if kind == CursorRewrite && !ev.InputTruncated {
		e.After, e.AfterKnown = ev.ToolInput.Content, true
	}
	return []Edit{e}
}
