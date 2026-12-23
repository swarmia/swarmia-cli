package attribution

import (
	"slices"
	"sort"
	"strings"
)

// Hunk is one contiguous piece of an agent's edit: the new side of the change,
// in order. Added lines are the ones the agent wrote; context lines are the
// unchanged lines around them, which help locate the hunk but are never
// attributed.
type Hunk struct {
	Lines []HunkLine
	// Replaced are the lines the edit removed. A committed line equal to one
	// of them is the version from before the edit, so it is never attributed
	// as the agent's line modified — e.g. in a commit rebased after the edit.
	Replaced []string
}

type HunkLine struct {
	Text  string
	Added bool
}

// Class says how a committed line relates to the agent's line it came from.
type Class string

const (
	Exact      Class = "exact"      // identical, apart from trailing whitespace
	Normalized Class = "normalized" // equal once formatting is ignored (see normalize)
	Modified   Class = "modified"   // the agent's line, edited by a human
)

// LineMatch attributes one line of the committed file (1-based) to the agent.
// From lists the hunk's added lines it came from, as indices into Hunk.Lines:
// usually one, several when a formatter joined them into this line.
type LineMatch struct {
	Line  int
	Class Class
	From  []int
}

// Match is the outcome of locating a hunk in a committed file.
type Match struct {
	Lines      []LineMatch // committed lines derived from the hunk's added lines, ascending
	AddedLines int         // non-blank lines the agent added in the hunk
	Survived   int         // added lines found exact or normalized
}

// Survival is the share of the agent's added lines that survived into the file
// unchanged or only reformatted.
func (m Match) Survival() float64 {
	if m.AddedLines == 0 {
		return 0
	}
	return float64(m.Survived) / float64(m.AddedLines)
}

// Scores for the local alignment. A substantive line matching is strong
// evidence; trivial lines (`}`) and lines a human edited only extend an
// alignment. Penalties are mild so a few human-inserted or rewritten lines
// don't break one, while a long unrelated stretch still does.
const (
	scoreExact      = 4
	scoreNormalized = 3
	scoreTrivial    = 1
	scoreModified   = 2
	scoreMismatch   = -1
	scoreGap        = -1
	// minEvidence is how many substantive lines (added or context) must match
	// exactly or normalized for an alignment to count.
	minEvidence = 2
	// maxMerge is how many lines one line may be wrapped into (or joined from)
	// by a formatter and still match as normalized.
	maxMerge = 4
	// maxIterations bounds how many separate pieces of one hunk are located, for
	// hunks a human split apart or partly moved.
	maxIterations = 8
	// maxCells caps the alignment matrix (~5 bytes per cell); larger inputs are
	// first narrowed to a window around the hunk's likely position.
	maxCells = 4_000_000
)

type line struct {
	raw     string // trailing whitespace trimmed
	norm    string
	loose   string // norm without any , or ; — for comparing wrapped/joined lines
	toks    tokenSet
	trivial bool
	added   bool // hunk side only
	num     int  // 1-based line number in the original text
}

// looseReplacer strips what makes a line loose (see line.loose). A Replacer is
// costly to build and safe for concurrent use, so there is one.
var looseReplacer = strings.NewReplacer(",", "", ";", "")

func newLine(text string, num int, added bool) line {
	raw := strings.TrimRight(text, " \t\r")
	norm := normalize(raw)
	loose := looseReplacer.Replace(norm)
	return line{raw: raw, norm: norm, loose: loose, toks: newTokenSet(raw), trivial: isTrivial(norm), added: added, num: num}
}

func hunkLines(h Hunk) []line {
	var out []line
	for i, hl := range h.Lines {
		if strings.TrimSpace(hl.Text) != "" {
			out = append(out, newLine(hl.Text, i+1, hl.Added))
		}
	}
	return out
}

func fileLines(content string) []line {
	var out []line
	for i, text := range strings.Split(content, "\n") {
		if strings.TrimSpace(text) != "" {
			out = append(out, newLine(text, i+1, false))
		}
	}
	return out
}

// File is a committed file's content prepared for matching. Preparing it is a
// large share of the cost of matching one hunk, so to match several hunks
// against the same content, parse it once with ParseFile and call Match for
// each. A File is never modified by matching.
type File struct {
	lines []line
	at    map[string][]int // by raw text, the indices in lines
}

func ParseFile(content string) *File {
	file := &File{lines: fileLines(content), at: map[string][]int{}}
	for i, l := range file.lines {
		file.at[l.raw] = append(file.at[l.raw], i)
	}
	return file
}

// verbatim finds the hunk's lines in the file if they are there unchanged, in one place:
// aligning them would be slow in a large file, for each of many hunks.
func (file *File) verbatim(H []line) (pairs []pair) {
	rarest := 0
	for i, l := range H {
		if len(file.at[l.raw]) < len(file.at[H[rarest].raw]) {
			rarest = i
		}
	}
	found := -1
	for _, j := range file.at[H[rarest].raw] {
		start := j - rarest
		if start < 0 || start+len(H) > len(file.lines) ||
			!slices.EqualFunc(H, file.lines[start:start+len(H)], func(h, f line) bool { return h.raw == f.raw }) {
			continue
		}
		if found >= 0 {
			return nil
		}
		found = start
	}
	if found < 0 {
		return nil
	}
	for i := range H {
		pairs = append(pairs, pair{h: []int{i}, f: []int{found + i}, class: Exact})
	}
	return pairs
}

// MatchHunk locates the hunk in the committed file content; see File.Match.
func MatchHunk(h Hunk, content string) Match {
	return ParseFile(content).Match(h)
}

// Match locates the hunk in the committed file and attributes the lines that
// came from the agent's added lines. Blank lines are ignored on both sides. It
// may find several pieces, if a human split the hunk up or moved part of it;
// see accept for what counts as a piece.
func (file *File) Match(h Hunk) Match {
	H := hunkLines(h)
	F := file.lines
	var m Match
	for _, l := range H {
		if l.added {
			m.AddedLines++
		}
	}
	if m.AddedLines == 0 || len(F) == 0 {
		return m
	}

	substantive := 0
	for _, l := range H {
		if !l.trivial {
			substantive++
		}
	}
	needEvidence := min(minEvidence, substantive)
	replaced := map[string]bool{}
	for _, r := range h.Replaced {
		if n := normalize(r); n != "" {
			replaced[n] = true
		}
	}
	if pairs := file.verbatim(H); accept(H, pairs, needEvidence) && !slices.ContainsFunc(H, func(l line) bool { return replaced[l.norm] }) {
		for _, p := range pairs {
			if l := H[p.h[0]]; l.added {
				m.Lines = append(m.Lines, LineMatch{Line: F[p.f[0]].num, Class: Exact, From: []int{l.num - 1}})
			}
		}
		m.Survived = m.AddedLines
		return m
	}

	F = narrow(H, F)
	usedH := make([]bool, len(H))
	usedF := make([]bool, len(F))
	classes := map[int]Class{}
	from := map[int][]int{}
	looseContext := map[int]bool{} // file lines only paired with context by similarity
	for range maxIterations {
		pairs := align(H, F, usedH, usedF)
		if len(replaced) > 0 {
			pairs = withoutPreEditLines(pairs, F, replaced)
		}
		if len(pairs) == 0 || !accept(H, pairs, needEvidence) {
			break
		}
		for _, p := range pairs {
			for _, i := range p.h {
				usedH[i] = true
			}
			for _, j := range p.f {
				usedF[j] = true
			}
			if !anyAdded(H, p.h) {
				for _, j := range p.f {
					looseContext[F[j].num] = p.class == Modified
				}
				continue // context: locates the hunk, but isn't the agent's
			}
			var added []int
			for _, i := range p.h {
				if H[i].added {
					added = append(added, H[i].num-1)
				}
			}
			for _, j := range p.f {
				classes[F[j].num] = p.class
				from[F[j].num] = added
			}
		}
	}
	repairReorders(H, F, usedF, looseContext, replaced, classes, from)
	survived := map[int]bool{}
	for num, c := range classes {
		m.Lines = append(m.Lines, LineMatch{Line: num, Class: c, From: from[num]})
		if c != Modified {
			for _, i := range from[num] {
				survived[i] = true
			}
		}
	}
	m.Survived = len(survived)
	sort.Slice(m.Lines, func(a, b int) bool { return m.Lines[a].Line < m.Lines[b].Line })
	return m
}

// repairReorders fixes what an order-preserving alignment gets wrong when lines
// were reordered, e.g. a formatter sorting imports: it pairs each line with a
// similar neighbour and calls both `modified`. Near the located hunk, a file
// line that is `modified`, unpaired, or paired with context only by similarity
// is credited to an added line it equals, if that line isn't credited yet; failing that, a `modified` line
// equal to a context or replaced line is dropped, since the agent didn't write
// it. Only exact text counts as evidence here, never similarity.
func repairReorders(H, F []line, usedF []bool, looseContext map[int]bool, replaced map[string]bool, classes map[int]Class, from map[int][]int) {
	if len(classes) == 0 {
		return
	}
	index := map[int]int{} // file line number -> index in F
	for j, l := range F {
		index[l.num] = j
	}
	lo, hi := len(F), -1
	credited := map[int]bool{}
	for num, c := range classes {
		lo, hi = min(lo, index[num]), max(hi, index[num])
		if c != Modified {
			for _, i := range from[num] {
				credited[i] = true
			}
		}
	}
	lo, hi = max(lo-len(H), 0), min(hi+len(H), len(F)-1) // a reordered line may land a little outside

	byIndex := map[int]line{}      // index in Hunk.Lines -> line
	open := map[string][]int{}     // norm -> uncredited added lines
	notAgents := map[string]bool{} // norm of context and replaced lines
	for n := range replaced {
		notAgents[n] = true
	}
	for _, l := range H {
		byIndex[l.num-1] = l
		switch {
		case !l.added:
			notAgents[l.norm] = true
		case !l.trivial && !credited[l.num-1]:
			open[l.norm] = append(open[l.norm], l.num-1)
		}
	}
	for j := lo; j <= hi; j++ {
		f := F[j]
		c, claimed := classes[f.num]
		if claimed && c != Modified || !claimed && usedF[j] && !looseContext[f.num] {
			continue // already credited, or matching context
		}
		if is := open[f.norm]; len(is) > 0 {
			open[f.norm] = is[1:]
			classes[f.num], from[f.num] = classify(byIndex[is[0]], f), []int{is[0]}
			continue
		}
		if claimed && notAgents[f.norm] {
			delete(classes, f.num)
			delete(from, f.num)
		}
	}
}

// withoutPreEditLines drops `modified` pairs whose file line is a line the
// edit replaced: the file holds the pre-edit version there, not an edit of
// the agent's line.
func withoutPreEditLines(pairs []pair, F []line, replaced map[string]bool) []pair {
	kept := pairs[:0:0]
	for _, p := range pairs {
		if p.class == Modified && len(p.f) == 1 && replaced[F[p.f[0]].norm] {
			continue
		}
		kept = append(kept, p)
	}
	return kept
}

// pair links hunk lines to file lines: usually one to one, or one to several
// when a formatter wrapped or joined lines.
type pair struct {
	h, f  []int
	class Class
}

func anyAdded(H []line, idx []int) bool {
	for _, i := range idx {
		if H[i].added {
			return true
		}
	}
	return false
}

// accept decides whether an alignment is evidence of the agent's work. It needs
// enough substantive matching lines to rule out coincidence, and among them an
// added line that survived — or, failing that, an added line a human modified,
// pinned in place by matching context (a one-line edit someone then tweaked).
// Without the added-line rule, an alignment held up only by context (the
// agent's lines were deleted) would attribute lines the agent didn't write.
func accept(H []line, pairs []pair, needEvidence int) bool {
	evidence, survivedAdded, modifiedAdded := 0, false, false
	for _, p := range pairs {
		if p.class == Modified {
			modifiedAdded = modifiedAdded || anyAdded(H, p.h)
			continue
		}
		if len(p.h) > 1 || len(p.f) > 1 {
			evidence += 2 // a wrapped/joined match is long, specific text
			survivedAdded = survivedAdded || anyAdded(H, p.h)
			continue
		}
		if l := H[p.h[0]]; !l.trivial {
			evidence++
			survivedAdded = survivedAdded || l.added
		}
	}
	if evidence < needEvidence {
		return false
	}
	return survivedAdded || modifiedAdded
}

// Traceback moves. Merges encode their width: moveMergeF+k means one hunk line
// matched k file lines; moveMergeH+k the reverse.
const (
	moveStop byte = iota
	moveDiag
	moveSkipH
	moveSkipF
	moveMergeF = 10
	moveMergeH = 20
)

// align runs one Smith-Waterman local alignment of the unused hunk lines
// against the unused file lines and returns the best-scoring alignment.
func align(H, F []line, usedH, usedF []bool) []pair {
	n, m := len(H), len(F)
	w := m + 1
	score := make([]int32, (n+1)*w)
	move := make([]byte, (n+1)*w)
	fLen := prefixLens(F)
	hLen := prefixLens(H)

	best, bi, bj := int32(0), 0, 0
	for i := 1; i <= n; i++ {
		for j := 1; j <= m; j++ {
			s, mv := int32(0), moveStop
			try := func(v int32, how byte) {
				if v > s {
					s, mv = v, how
				}
			}
			if !usedH[i-1] && !usedF[j-1] {
				if v, ok := pairScore(H[i-1], F[j-1]); ok {
					try(score[(i-1)*w+j-1]+v, moveDiag)
				} else {
					try(score[(i-1)*w+j-1]+scoreMismatch, moveDiag)
				}
			}
			try(score[(i-1)*w+j]+scoreGap, moveSkipH)
			try(score[i*w+j-1]+scoreGap, moveSkipF)
			for k := 2; k <= maxMerge; k++ {
				if j >= k && joins(H[i-1].loose, F, j-k, j, fLen) && free(usedF, j-k, j) && !usedH[i-1] {
					try(score[(i-1)*w+j-k]+int32(scoreNormalized*k), moveMergeF+byte(k))
				}
				if i >= k && joins(F[j-1].loose, H, i-k, i, hLen) && free(usedH, i-k, i) && !usedF[j-1] {
					try(score[(i-k)*w+j-1]+int32(scoreNormalized*k), moveMergeH+byte(k))
				}
			}
			score[i*w+j], move[i*w+j] = s, mv
			if s > best {
				best, bi, bj = s, i, j
			}
		}
	}

	var pairs []pair
	for i, j := bi, bj; i > 0 && j > 0 && score[i*w+j] > 0; {
		switch mv := move[i*w+j]; {
		case mv == moveDiag:
			if _, ok := pairScore(H[i-1], F[j-1]); ok {
				pairs = append(pairs, pair{h: []int{i - 1}, f: []int{j - 1}, class: classify(H[i-1], F[j-1])})
			}
			i, j = i-1, j-1
		case mv == moveSkipH:
			i--
		case mv == moveSkipF:
			j--
		case mv > moveMergeH:
			k := int(mv - moveMergeH)
			pairs = append(pairs, pair{h: span(i-k, i), f: []int{j - 1}, class: Normalized})
			i, j = i-k, j-1
		case mv > moveMergeF:
			k := int(mv - moveMergeF)
			pairs = append(pairs, pair{h: []int{i - 1}, f: span(j-k, j), class: Normalized})
			i, j = i-1, j-k
		default:
			i = 0 // moveStop
		}
	}
	return pairs
}

// pairScore scores aligning hunk line h with file line f; ok is false for a
// mismatch.
func pairScore(h, f line) (int32, bool) {
	switch {
	case h.norm != f.norm:
		if !h.trivial && !f.trivial && similar(h.toks, f.toks) {
			return scoreModified, true
		}
		return 0, false
	case h.trivial:
		return scoreTrivial, true
	case h.raw == f.raw:
		return scoreExact, true
	default:
		return scoreNormalized, true
	}
}

func classify(h, f line) Class {
	switch {
	case h.norm != f.norm:
		return Modified
	case h.raw == f.raw:
		return Exact
	default:
		return Normalized
	}
}

// joins reports whether target equals the concatenated loose text of
// lines[from:to]. The length check (via prefix sums) rejects almost every
// candidate before any string comparison.
func joins(target string, lines []line, from, to int, prefix []int) bool {
	if prefix[to]-prefix[from] != len(target) || isTrivial(target) {
		return false
	}
	off := 0
	for _, l := range lines[from:to] {
		if !strings.HasPrefix(target[off:], l.loose) {
			return false
		}
		off += len(l.loose)
	}
	return true
}

func prefixLens(ls []line) []int {
	p := make([]int, len(ls)+1)
	for i, l := range ls {
		p[i+1] = p[i] + len(l.loose)
	}
	return p
}

func free(used []bool, from, to int) bool {
	for _, u := range used[from:to] {
		if u {
			return false
		}
	}
	return true
}

func span(from, to int) []int {
	out := make([]int, 0, to-from)
	for i := from; i < to; i++ {
		out = append(out, i)
	}
	return out
}

// narrow keeps the alignment matrix bounded for very large inputs by cutting the
// file down to a window around where the hunk's substantive lines occur most
// densely. Typical hunks and files never hit this.
func narrow(H, F []line) []line {
	if len(H)*len(F) <= maxCells {
		return F
	}
	want := map[string]bool{}
	for _, l := range H {
		if !l.trivial {
			want[l.norm] = true
		}
	}
	var hits []int
	for j, l := range F {
		if want[l.norm] {
			hits = append(hits, j)
		}
	}
	size := max(maxCells/max(len(H), 1), 1)
	if len(hits) == 0 || size >= len(F) {
		return F[:min(size, len(F))]
	}
	// Slide a window of `size` lines over the hits and keep the densest.
	bestStart, bestCount := hits[0], 0
	for a, b := 0, 0; a < len(hits); a++ {
		for b < len(hits) && hits[b] < hits[a]+size {
			b++
		}
		if b-a > bestCount {
			bestStart, bestCount = hits[a], b-a
		}
	}
	start := max(min(bestStart-size/4, len(F)-size), 0)
	return F[start : start+size]
}
