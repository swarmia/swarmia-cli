package attribution

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
)

// CursorTool is what a Grok Build (formerly Cursor) tool does to files.
type CursorTool int

const (
	CursorUnknown CursorTool = iota // may change a file
	CursorOther                     // doesn't edit files, or is a shell
	CursorRewrite                   // writes a whole file, new or not
	CursorReplace                   // replaces text in a file
	CursorEdit                      // edits files in a way its payload may not tell
)

// CursorToolKind classifies a tool by the name hooks report. Which names a session has
// depends on its agent type and settings (see docs/cursor.md).
func CursorToolKind(name string) CursorTool {
	switch name {
	case "Write", "write":
		return CursorRewrite
	case "search_replace":
		return CursorReplace
	case "StrReplace", "EditNotebook", "hashline_edit", "Edit", "MultiEdit", "NotebookEdit",
		"edit", "multiedit", "apply_patch", "ApplyPatch":
		return CursorEdit
	case "Shell", "run_terminal_command", "Delete",
		"Read", "ReadFile", "read_file", "hashline_read", "Grep", "grep", "hashline_grep", "Glob", "list_dir", "ReadLints":
		return CursorOther
	}
	if strings.Contains(name, "__") || strings.HasPrefix(name, "MCP:") {
		return CursorOther // an MCP server's
	}
	return CursorUnknown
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

// HasText reports whether the result has the text it replaced or wrote, in fields we know.
func (a CursorApplied) HasText() bool {
	return slices.ContainsFunc(a.replacements(), func(r cursorReplacement) bool { return r.OldString != "" || r.NewString != "" })
}

// WholeLines reports whether the edit replaced text up to the end of a line with text that
// ends one. If not, the rest of the line is in no payload.
func (a CursorApplied) WholeLines() bool {
	return !slices.ContainsFunc(a.replacements(), func(r cursorReplacement) bool {
		return r.OldString != "" && !strings.HasSuffix(r.OldString, "\n") || r.NewString != "" && !strings.HasSuffix(r.NewString, "\n")
	})
}

func (a CursorApplied) replacements() []cursorReplacement {
	if len(a.Edits.Details) > 0 {
		return a.Edits.Details
	}
	return []cursorReplacement{a.cursorReplacement}
}

// CursorCellSucceeded reports whether a tool_response is that of a file edit which an
// Execute cell made: JSON in a string.
func CursorCellSucceeded(response json.RawMessage) bool {
	var text string
	var cell struct {
		Success bool `json:"success"`
	}
	return json.Unmarshal(response, &text) == nil && json.Unmarshal([]byte(text), &cell) == nil && cell.Success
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
			FilePath  string  `json:"file_path"`
			Content   *string `json:"content"`
			OldString string  `json:"old_string"`
			NewString string  `json:"new_string"`
		} `json:"tool_input"`
		ToolResponse    json.RawMessage `json:"tool_response"`
		InputTruncated  bool            `json:"toolInputTruncated"`
		ResultTruncated bool            `json:"toolResultTruncated"`
	}
	if json.Unmarshal(payload, &ev) != nil || ev.HookEventName != "PostToolUse" {
		return nil
	}
	kind := CursorToolKind(ev.ToolName)
	if kind == CursorOther || kind == CursorUnknown {
		return nil
	}
	path := ev.ToolInput.FilePath
	if path != "" && !filepath.IsAbs(path) {
		path = filepath.Join(ev.Cwd, path)
	}
	applied, ok := ParseCursorApplied(ev.ToolResponse)
	switch {
	case ok && applied.AbsolutePath != "":
		path = applied.AbsolutePath
	case !ok && kind == CursorReplace && !ev.InputTruncated && (ev.ResultTruncated || CursorCellSucceeded(ev.ToolResponse)):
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
	e := Edit{Root: root, Path: rel}
	for _, r := range applied.replacements() {
		e.Hunks = append(e.Hunks, diffHunks(r.in(r.OldString), r.in(r.NewString))...)
	}
	if len(e.Hunks) == 0 {
		return nil
	}
	if kind == CursorRewrite && ev.ToolInput.Content != nil && !ev.InputTruncated {
		e.After, e.AfterKnown = *ev.ToolInput.Content, true
	}
	return []Edit{e}
}
