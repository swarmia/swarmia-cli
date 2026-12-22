package attribution

import (
	"reflect"
	"testing"
)

func TestCursorEdits(t *testing.T) {
	post := func(rest string) string {
		return `{"hook_event_name":"PostToolUse","cwd":"/r",` + rest + `}`
	}
	for _, tc := range []struct {
		name, payload string
		want          [][]string
		after         string
	}{
		{"new file", post(`"tool_name":"write","tool_input":{"file_path":"/r/a","content":"one\ntwo\n"},"tool_response":{"EditsApplied":{"old_string":"","new_string":"one\ntwo\n","absolute_path":"/r/a","edits":{"details":[{"old_string":"","new_string":"one\ntwo\n","context_before":"","context_after":"","line_prefix":""}]}}}`),
			[][]string{{"+one", "+two"}}, "one\ntwo\n"},
		{"overwrite", post(`"tool_name":"write","tool_input":{"file_path":"/r/a","content":"zero\none\n"},"tool_response":{"EditsApplied":{"old_string":"one\n","new_string":"zero\none\n","absolute_path":"/r/a"}}`),
			[][]string{{"+zero", " one"}}, "zero\none\n"},
		{"part of a line", post(`"tool_name":"search_replace","tool_input":{"file_path":"/r/a","old_string":"two","new_string":"TWO"},"tool_response":{"EditsApplied":{"old_string":"two","new_string":"TWO","absolute_path":"/r/a","edits":{"details":[{"old_string":"two","new_string":"TWO","context_before":"alpha = one\nbeta = one\n","context_after":"delta = three\n","line_prefix":"gamma = "}]}}}`),
			[][]string{{" alpha = one", " beta = one", "+gamma = TWO", " delta = three", "-gamma = two"}}, ""},
		{"every match", post(`"tool_name":"search_replace","tool_input":{"file_path":"/r/a","old_string":"one","new_string":"ONE","replace_all":true},"tool_response":{"EditsApplied":{"old_string":"one","new_string":"ONE","absolute_path":"/r/a","edits":{"details":[{"old_string":"one","new_string":"ONE","context_before":"","context_after":"b = ONE\n","line_prefix":"a = "},{"old_string":"one","new_string":"ONE","context_before":"a = ONE\n","context_after":"","line_prefix":"b = "}]}}}`),
			[][]string{{"+a = ONE", " b = ONE", "-a = one"}, {" a = ONE", "+b = ONE", "-b = one"}}, ""},
		{"replacement whose result was cut", post(`"tool_name":"search_replace","tool_input":{"file_path":"/r/a","old_string":"x\n","new_string":"y\n"},"tool_response":"The file was updated","toolResultTruncated":true`),
			[][]string{{"+y", "-x"}}, ""},
		{"replacement cut on both sides", post(`"tool_name":"search_replace","tool_input":{"file_path":"/r/a","old_string":"x","new_string":"y [truncated]"},"tool_response":"The file was updated","toolInputTruncated":true,"toolResultTruncated":true`), nil, ""},
		{"write whose result was cut", post(`"tool_name":"write","tool_input":{"file_path":"/r/a","content":"y"},"tool_response":"Wrote","toolResultTruncated":true`), nil, ""},
		{"failed", post(`"tool_name":"search_replace","tool_input":{"file_path":"/r/a","old_string":"x","new_string":"y"},"tool_response":"The string to replace was not found"`), nil, ""},
		{"desktop write", `{"hook_event_name":"postToolUse","cursor_version":"headless","tool_name":"Write","tool_input":{"file_path":"/r/a","content":"y"}}`, nil, ""},
		{"outside the worktree", post(`"tool_name":"write","tool_input":{"file_path":"/x/a"},"tool_response":{"EditsApplied":{"old_string":"","new_string":"y","absolute_path":"/x/a"}}`), nil, ""},
	} {
		var got [][]string
		after := ""
		for _, e := range CursorEdits([]byte(tc.payload), Within("/r")) {
			if e.Root != "/r" || e.Path != "a" {
				t.Errorf("%s: placed in %s %s", tc.name, e.Root, e.Path)
			}
			for _, h := range e.Hunks {
				got = append(got, h.Encode())
			}
			after = e.After
		}
		if !reflect.DeepEqual(got, tc.want) || after != tc.after {
			t.Errorf("%s:\n got %q, after %q\nwant %q, after %q", tc.name, got, after, tc.want, tc.after)
		}
	}
}
