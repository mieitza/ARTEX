package db

import (
	"strings"
)

// Evidence matching for tool_output facts (#124 row 1).
//
// A fact's evidence must quote the tool output it is tied to. Some models
// quote the right text but reflow it: two output lines end up on one evidence
// line, joined by a space, by " | ", or by a literal backslash-n, and runs of
// spaces or column padding shrink to one space. A strict substring check
// refuses all of those, so on such models no fact ever proves a goal.
//
// The rules below accept that reflowing and nothing more. An evidence line
// matches when, compared with every run of whitespace (newlines included)
// collapsed to one space, it is part of the output; or, failing that, when
// cutting it at the joiners in evidenceJoiners leaves pieces that each match
// on their own. The joiners themselves are the only characters a match does
// not take from the output, and they carry no claim. The length rule is kept
// for every piece: a piece under evidenceWholeLineRunes runes must equal a
// whole output line, so "yes" or "root" cannot be found inside a longer word.

// evidenceJoiners are the separators a model writes between output lines it
// merges onto one evidence line. A literal backslash-n (the two characters)
// comes from a model that escapes a newline once too often.
var evidenceJoiners = []string{`\r\n`, `\n`, " || ", " | ", " ; ", " ⏎ "}

// evidenceElisions mark text a model left out of the middle of an output line
// it quotes, such as a long token shortened to "eyJ0eXAi...".
var evidenceElisions = []string{"...", "…"}

// evidenceMaxPieces bounds the pieces one evidence line may be cut into, so a
// line cannot be shredded into many short fragments.
const evidenceMaxPieces = 20

// evidenceElidedMinRunes is the shortest fragment an elided quote may keep.
// Together the fragments must still reach evidenceWholeLineRunes.
const evidenceElidedMinRunes = 6

// collapseSpace trims s and turns every run of whitespace in it, newlines
// included, into one space.
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// splitAll cuts s at every one of seps.
func splitAll(s string, seps []string) []string {
	parts := []string{s}
	for _, sep := range seps {
		var next []string
		for _, p := range parts {
			next = append(next, strings.Split(p, sep)...)
		}
		parts = next
	}
	return parts
}

// evidencePieces cuts an evidence line at evidenceJoiners and returns its
// pieces, trimmed, blank ones dropped. ok is false when the line has no joiner
// or too many pieces.
func evidencePieces(line string) (pieces []string, ok bool) {
	parts := splitAll(line, evidenceJoiners)
	if len(parts) < 2 {
		return nil, false
	}
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			pieces = append(pieces, p)
		}
	}
	return pieces, len(pieces) > 0 && len(pieces) <= evidenceMaxPieces
}

// elidedFragments cuts a quote at its elision marks and returns the kept
// fragments with whitespace collapsed. ok is false when the quote has no mark,
// keeps a fragment shorter than evidenceElidedMinRunes, keeps too many, or
// keeps fewer than evidenceWholeLineRunes runes in all.
func elidedFragments(p string) (frags []string, ok bool) {
	parts := splitAll(p, evidenceElisions)
	if len(parts) < 2 {
		return nil, false
	}
	total := 0
	for _, part := range parts {
		part = collapseSpace(part)
		if part == "" {
			continue
		}
		n := len([]rune(part))
		if n < evidenceElidedMinRunes {
			return nil, false
		}
		total += n
		frags = append(frags, part)
	}
	return frags, len(frags) > 0 && len(frags) <= evidenceMaxPieces && total >= evidenceWholeLineRunes
}

// fragmentsInOrder reports whether text holds every fragment, each after the
// one before it.
func fragmentsInOrder(text string, frags []string) bool {
	for _, f := range frags {
		i := strings.Index(text, f)
		if i < 0 {
			return false
		}
		text = text[i+len(f):]
	}
	return true
}

// evidenceText is one tool output prepared for evidence matching. The
// collapsed forms are built on first use.
type evidenceText struct {
	raw       string
	collapsed string // collapseSpace(raw)
	lineOf    []int  // for each byte of collapsed, its line of raw; -1 between lines
	lines     []string
	whole     map[string]bool
	ready     bool
}

func newEvidenceText(raw string) *evidenceText { return &evidenceText{raw: raw} }

func (e *evidenceText) prepare() {
	if e.ready {
		return
	}
	e.ready = true
	e.whole = map[string]bool{}
	var b strings.Builder
	for i, line := range strings.Split(e.raw, "\n") {
		c := collapseSpace(line)
		e.whole[c] = true
		e.lines = append(e.lines, c)
		if c == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
			e.lineOf = append(e.lineOf, -1)
		}
		b.WriteString(c)
		for range len(c) {
			e.lineOf = append(e.lineOf, i)
		}
	}
	e.collapsed = b.String()
}

// lineSegments returns the parts of a collapsed quote that fall on each
// output line, for a quote that spans several lines; nil when it is on one.
func (e *evidenceText) lineSegments(c string) []string {
	e.prepare()
	at := strings.Index(e.collapsed, c)
	if at < 0 {
		return nil
	}
	var segs []string
	start, cur := at, -1
	flush := func(end int) {
		if cur >= 0 {
			if seg := strings.TrimSpace(e.collapsed[start:end]); seg != "" {
				segs = append(segs, seg)
			}
		}
	}
	for i := at; i < at+len(c); i++ {
		if l := e.lineOf[i]; l != cur {
			flush(i)
			start, cur = i, l
		}
	}
	flush(at + len(c))
	if len(segs) < 2 {
		return nil
	}
	return segs
}

// holdsPiece reports whether one piece of evidence is in the output: a piece
// of evidenceWholeLineRunes runes or more anywhere in it, whitespace
// collapsed; a shorter one only as a whole output line.
func (e *evidenceText) holdsPiece(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return true
	}
	if len([]rune(p)) >= evidenceWholeLineRunes {
		if strings.Contains(e.raw, p) {
			return true
		}
		e.prepare()
		return strings.Contains(e.collapsed, collapseSpace(p))
	}
	e.prepare()
	return e.whole[collapseSpace(p)]
}

// holdsElided reports whether one output line holds the fragments of an
// elided quote, in order.
func (e *evidenceText) holdsElided(frags []string) bool {
	e.prepare()
	for _, line := range e.lines {
		if fragmentsInOrder(line, frags) {
			return true
		}
	}
	return false
}

// echoProbe is text a matched result took from the evidence, with the anchor
// that finds tool inputs which may hold it. An elided probe is held by an
// input that holds its fragments in order.
type echoProbe struct {
	text   string
	frags  []string
	anchor string
}

// matchPiece matches one piece, as written or as an elided quote, and returns
// the probes that check it against earlier tool inputs. A piece found only
// with whitespace collapsed across output lines is also probed line by line,
// so text planted as separate arguments cannot be quoted merged.
func (e *evidenceText) matchPiece(p string) ([]echoProbe, bool) {
	if e.holdsPiece(p) {
		if strings.Contains(e.raw, p) {
			return []echoProbe{{text: p, anchor: jsonSafeRun(p)}}, true
		}
		// Reflowed text needs an anchor that survives the reflowing.
		probes := []echoProbe{{text: p, anchor: evidenceAnchor(p)}}
		for _, seg := range e.lineSegments(collapseSpace(p)) {
			if len([]rune(seg)) >= evidenceElidedMinRunes {
				probes = append(probes, echoProbe{text: seg, anchor: evidenceAnchor(seg)})
			}
		}
		return probes, true
	}
	if frags, ok := elidedFragments(p); ok && e.holdsElided(frags) {
		return []echoProbe{{text: p, frags: frags, anchor: evidenceAnchor(p)}}, true
	}
	return nil, false
}

// matchLine reports whether the output holds one evidence line, whole or cut
// at its joiners, each part as written or elided, and returns what it matched.
func (e *evidenceText) matchLine(line string) (used []echoProbe, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, true
	}
	if probes, ok := e.matchPiece(line); ok {
		return probes, true
	}
	pieces, cut := evidencePieces(line)
	if !cut {
		return nil, false
	}
	for _, piece := range pieces {
		probes, ok := e.matchPiece(piece)
		if !ok {
			return nil, false
		}
		used = append(used, probes...)
	}
	return used, true
}

// evidenceAnchor returns text that any tool input, stored as JSON, must hold
// verbatim when its decoded strings hold s with whitespace collapsed, or hold
// the fragments of s cut at its elision marks: the longest JSON-safe run of
// any whitespace-free word of any fragment.
func evidenceAnchor(s string) string {
	best := ""
	for _, frag := range splitAll(s, evidenceElisions) {
		for _, f := range strings.Fields(frag) {
			if r := jsonSafeRun(f); len(r) > len(best) {
				best = r
			}
		}
	}
	return best
}

// holdsProbe reports whether text holds a probe: verbatim or with whitespace
// collapsed on both sides, or for an elided probe its fragments in order.
func holdsProbe(text string, p echoProbe) bool {
	if len(p.frags) > 0 {
		return fragmentsInOrder(collapseSpace(text), p.frags)
	}
	if p.text == "" {
		return false
	}
	if strings.Contains(text, p.text) {
		return true
	}
	c := collapseSpace(p.text)
	return c != "" && strings.Contains(collapseSpace(text), c)
}
