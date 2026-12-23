package attribution

import (
	"slices"
	"strings"
)

// DiffHunks returns the lines added going from before to after, as hunks with
// surrounding context (see diffHunks).
func DiffHunks(before, after string) []Hunk {
	return diffHunks(before, after)
}

// AuthoredOnly narrows hunks from a change the agent caused indirectly — a shell
// command — to the lines it actually wrote. A command's diff also contains
// lines it merely reformatted (prettier --write) or restored (git stash, git
// checkout, git pull). So an added line only counts while its normalized text
// occurs more often in after than in any reference version of the file (the
// file before the command, and HEAD before and after it); the rest become
// context. Hunks left without added lines are dropped.
func AuthoredOnly(hunks []Hunk, after string, refs ...string) []Hunk {
	// surplus = occurrences in after beyond the most any reference has.
	most := map[string]int{}
	for _, ref := range refs {
		for norm, n := range countNormalized(ref) {
			most[norm] = max(most[norm], n)
		}
	}
	surplus := countNormalized(after)
	for norm, n := range surplus {
		surplus[norm] = max(n-most[norm], 0)
	}
	var out []Hunk
	for _, h := range hunks {
		kept := Hunk{Lines: make([]HunkLine, len(h.Lines)), Replaced: h.Replaced}
		anyAdded := false
		for i, l := range h.Lines {
			kept.Lines[i] = HunkLine{Text: l.Text}
			if !l.Added {
				continue
			}
			if norm := normalize(l.Text); surplus[norm] > 0 {
				surplus[norm]--
				kept.Lines[i].Added = true
				anyAdded = anyAdded || strings.TrimSpace(l.Text) != ""
			}
		}
		if anyAdded {
			out = append(out, kept)
		}
	}
	return out
}

// Left counts the copies, apart from indentation, that after still has of the lines the
// hunks of one diff replaced. Its keys are normalized.
func Left(hunks []Hunk, after string) map[string]int {
	if len(hunks) == 0 || len(hunks[0].Replaced) == 0 {
		return nil
	}
	replaced := map[string]bool{}
	for _, l := range hunks[0].Replaced {
		replaced[strings.TrimSpace(l)] = true
	}
	left := map[string]int{}
	for l := range strings.SplitSeq(after, "\n") {
		if replaced[strings.TrimSpace(l)] {
			left[normalize(l)]++
		}
	}
	return left
}

func countNormalized(text string) map[string]int {
	counts := map[string]int{}
	for _, l := range strings.Split(text, "\n") {
		counts[normalize(l)]++
	}
	return counts
}

// Encode renders a hunk as diff-style lines: "+" for added, " " for context,
// then "-" for the replaced lines.
func (h Hunk) Encode() []string {
	out := make([]string, 0, len(h.Lines)+len(h.Replaced))
	for _, l := range h.Lines {
		if l.Added {
			out = append(out, "+"+l.Text)
		} else {
			out = append(out, " "+l.Text)
		}
	}
	for _, r := range h.Replaced {
		out = append(out, "-"+r)
	}
	return out
}

// DecodeHunk parses lines produced by Encode.
func DecodeHunk(lines []string) Hunk {
	h := Hunk{Lines: make([]HunkLine, 0, len(lines))}
	for _, l := range lines {
		if l == "" {
			h.Lines = append(h.Lines, HunkLine{})
			continue
		}
		if l[0] == '-' {
			h.Replaced = append(h.Replaced, l[1:])
			continue
		}
		h.Lines = append(h.Lines, HunkLine{Text: l[1:], Added: l[0] == '+'})
	}
	return h
}

// maxRepeated is how many bytes of replaced lines EncodeHunks may repeat.
const maxRepeated = 64 << 10

// sameReplaced is a hunk's last encoded line if its replaced lines are those of the
// hunk before it (see EncodeHunks).
const sameReplaced = "="

// EncodeHunks renders the hunks of a change (see Encode). All hunks of one diff have the
// same replaced lines. They are spelled out in each, as every version can read that,
// unless it takes more than maxRepeated: then only in the first (see SharesReplaced).
func EncodeHunks(hunks []Hunk) [][]string {
	same := make([]bool, len(hunks))
	repeated := 0
	for i := 1; i < len(hunks); i++ {
		r, prev := hunks[i].Replaced, hunks[i-1].Replaced
		if len(r) == 0 || len(r) != len(prev) || &r[0] != &prev[0] && !slices.Equal(r, prev) {
			continue
		}
		same[i] = true
		for _, l := range r {
			if repeated += len(l) + 1; repeated > maxRepeated {
				break
			}
		}
	}
	out := make([][]string, len(hunks))
	for i, h := range hunks {
		if same[i] && repeated > maxRepeated {
			out[i] = append(Hunk{Lines: h.Lines}.Encode(), sameReplaced)
		} else {
			out[i] = h.Encode()
		}
	}
	return out
}

// SharesReplaced reports whether EncodeHunks left repeated lines out, which swarmia-cli
// 0.4.0 and older can't read.
func SharesReplaced(encoded [][]string) bool {
	return slices.ContainsFunc(encoded, IsSameReplaced)
}

// IsSameReplaced reports whether an encoded hunk's replaced lines are left out.
func IsSameReplaced(encoded []string) bool {
	return len(encoded) > 0 && encoded[len(encoded)-1] == sameReplaced
}

// DecodeHunks parses hunks produced by EncodeHunks.
func DecodeHunks(encoded [][]string) []Hunk {
	out := make([]Hunk, len(encoded))
	for i, lines := range encoded {
		if !IsSameReplaced(lines) {
			out[i] = DecodeHunk(lines)
			continue
		}
		out[i] = DecodeHunk(lines[:len(lines)-1])
		if i > 0 {
			out[i].Replaced = out[i-1].Replaced
		}
	}
	return out
}

// AddedFlags reports, for each line of after, whether it is new relative to
// before — the same diff DiffHunks uses.
func AddedFlags(before, after string) []bool {
	_, added := addedFlags(before, after)
	return added
}
