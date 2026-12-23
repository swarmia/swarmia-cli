package attribution

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func added(hunks []Hunk) []string {
	var out []string
	for _, h := range hunks {
		for _, l := range h.Lines {
			if l.Added && strings.TrimSpace(l.Text) != "" { // blank lines are never attributed
				out = append(out, l.Text)
			}
		}
	}
	return out
}

// Code a command generates counts; generic lines count when they're new too.
func TestAuthoredOnlyKeepsGeneratedCode(t *testing.T) {
	before := "package api\n\nfunc existing() {\n}\n"
	after := before + "\nfunc Generated() error {\n\treturn nil\n}\n"
	got := added(AuthoredOnly(DiffHunks(before, after), after, before, before))
	want := []string{"func Generated() error {", "\treturn nil", "}"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("added = %q, want %q", got, want)
	}
}

// A formatter run over human code changes lines without authoring them.
func TestAuthoredOnlyDropsReformattedLines(t *testing.T) {
	before := "const x = {a:1,b:2}\nfoo( x )\n"
	after := "const x = { a: 1, b: 2 };\nfoo(x);\n"
	if got := AuthoredOnly(DiffHunks(before, after), after, before, before); got != nil {
		t.Errorf("reformat produced authored lines: %q", added(got))
	}
}

// git stash / git checkout restore HEAD's content: nothing is authored.
func TestAuthoredOnlyDropsRestoredLines(t *testing.T) {
	head := "func a() {}\nfunc b() {}\n"
	before := "func a() {}\n" // the human had deleted b
	after := head             // the command restored it
	if got := AuthoredOnly(DiffHunks(before, after), after, before, head); got != nil {
		t.Errorf("restore produced authored lines: %q", added(got))
	}
}

// git pull brings in a teammate's code via the new HEAD: not authored either.
func TestAuthoredOnlyDropsPulledLines(t *testing.T) {
	oldHead := "func a() {}\n"
	newHead := "func a() {}\nfunc teammate() {}\n"
	if got := AuthoredOnly(DiffHunks(oldHead, newHead), newHead, oldHead, oldHead, newHead); got != nil {
		t.Errorf("pull produced authored lines: %q", added(got))
	}
}

// Mixed: a command both reformats a line and adds a new one.
func TestAuthoredOnlyMixed(t *testing.T) {
	before := "foo( x )\n"
	after := "foo(x);\nbar(y);\n"
	got := added(AuthoredOnly(DiffHunks(before, after), after, before))
	if !reflect.DeepEqual(got, []string{"bar(y);"}) {
		t.Errorf("added = %q, want [bar(y);]", got)
	}
}

func TestLeft(t *testing.T) {
	hunks := []Hunk{{Replaced: []string{"\treturn nil", "x = \"a\"", "gone()"}}, {Replaced: []string{"\treturn nil", "x = \"a\"", "gone()"}}}
	got := Left(hunks, "return nil\r\n\t\treturn nil\r\nx = \"a\"\r\nother()\r\n")
	if want := map[string]int{"returnnil": 2, "x='a'": 1}; !reflect.DeepEqual(got, want) {
		t.Errorf("left = %v, want %v", got, want)
	}
}

func TestHunkEncodeRoundTrip(t *testing.T) {
	h := Hunk{Lines: []HunkLine{{Text: "ctx"}, {Text: "new", Added: true}, {}, {Text: "+literal plus", Added: true}}}
	if got := DecodeHunk(h.Encode()); !reflect.DeepEqual(got, h) {
		t.Errorf("round trip = %+v, want %+v", got, h)
	}
}

// All hunks of a diff have the same replaced lines. Many of them are encoded once.
func TestEncodeHunks(t *testing.T) {
	var before, after []string
	for i := range 6000 {
		l := fmt.Sprintf("a line of the file, number %d", i)
		before = append(before, l)
		if i%10 == 0 {
			l += " changed"
		}
		after = append(after, l)
	}
	diff := func(n int) []Hunk {
		return DiffHunks(strings.Join(before[:n], "\n"), strings.Join(after[:n], "\n"))
	}
	other := Hunk{Lines: []HunkLine{{Text: "x", Added: true}}}
	for _, tc := range []struct {
		name   string
		hunks  []Hunk
		shared bool
	}{
		{"few", diff(60), false},
		{"many", append(diff(6000), other, Hunk{Lines: other.Lines, Replaced: []string{"y"}}), true},
	} {
		enc := EncodeHunks(tc.hunks)
		size := 0
		for _, h := range enc {
			for _, l := range h {
				size += len(l)
			}
		}
		if SharesReplaced(enc) != tc.shared || size > 1<<20 {
			t.Errorf("%s: shares replaced lines: %v; %d bytes", tc.name, !tc.shared, size)
		}
		if got := DecodeHunks(enc); !reflect.DeepEqual(got, tc.hunks) {
			t.Errorf("%s: the hunks changed", tc.name)
		}
	}
}
