package service

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Sections of a Markdown document, addressed by their heading's anchor slug: the same
// slugs docver-web gives headings (markdown-it-anchor with docver-web's slugify), so a
// reference copied in the editor resolves here.

// Section is one heading and what is under it, up to the next heading of the same or a
// higher level.
type Section struct {
	Level int      `json:"level"`
	Text  string   `json:"heading"`
	Slug  string   `json:"slug"`
	Path  []string `json:"heading_path"` // the headings above it and its own: "Design", "Resolving"
	Line  int      `json:"line"`         // 1-based line of the heading in the whole document
	start int      // index of the heading line in the document's lines
	end   int      // index one past the section's last line
}

var (
	wikiAnyRe = regexp.MustCompile(`!?\[\[[^\]]*\]\]`)
	mdLinkRe  = regexp.MustCompile(`(!?)\[([^\]]*)\]\([^)]*\)`)
)

// anchorText is a heading's text as markdown-it-anchor sees it: only the text and code
// tokens, so a [[wiki link]] and an image drop out and a [link](url) keeps its text.
func anchorText(h string) string {
	h = wikiAnyRe.ReplaceAllString(h, "")
	h = mdLinkRe.ReplaceAllStringFunc(h, func(m string) string {
		sm := mdLinkRe.FindStringSubmatch(m)
		if sm[1] == "!" {
			return ""
		}
		return sm[2]
	})
	return h
}

// displayText is a heading's or item's text for display and matching: links become
// their text, code and emphasis marks go, words (snake_case too) stay as written.
func displayText(s string) string {
	s = mdLinkRe.ReplaceAllStringFunc(s, func(m string) string {
		sm := mdLinkRe.FindStringSubmatch(m)
		if sm[1] == "!" {
			return ""
		}
		return sm[2]
	})
	s = wikiAnyRe.ReplaceAllStringFunc(s, func(m string) string {
		m = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(m, "!"), "[["), "]]")
		if _, label, ok := strings.Cut(m, "|"); ok {
			return label
		}
		return strings.Split(m, "#")[0]
	})
	s = strings.NewReplacer("`", "", "**", "", "~~", "", "__", "").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

// slugify is docver-web's: trim, lower case, keep letters, digits, white space and
// hyphens, then each run of white space becomes one hyphen.
func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsSpace(r) || r == '-' {
			b.WriteRune(r)
		}
	}
	return strings.Join(splitSpace(b.String()), "-")
}

// splitSpace splits on runs of white space and keeps a leading or trailing empty part,
// as JavaScript's replace(/\s+/g, '-') does.
func splitSpace(s string) []string {
	var parts []string
	cur, inSpace := strings.Builder{}, false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				parts = append(parts, cur.String())
				cur.Reset()
				inSpace = true
			}
			continue
		}
		inSpace = false
		cur.WriteRune(r)
	}
	return append(parts, cur.String())
}

// sections parses the headings of a document (outside code fences and frontmatter),
// with markdown-it-anchor's unique slugs: a repeated slug gets -1, -2, ...
func sections(doc string) []Section {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	first := 0
	if len(lines) > 0 && lines[0] == "---" {
		for i := 1; i < len(lines); i++ {
			if lines[i] == "---" {
				first = i + 1
				break
			}
		}
	}
	var out []Section
	used := map[string]bool{}
	var stack []Section
	fence := ""
	for i := first; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if fence != "" {
			if strings.HasPrefix(t, fence) {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fence = t[:3]
			continue
		}
		// An indented line (4+ spaces) is code, not a heading.
		if strings.HasPrefix(lines[i], "    ") || strings.HasPrefix(lines[i], "\t") {
			continue
		}
		m := headingRe.FindStringSubmatch(t)
		if m == nil {
			continue
		}
		level := len(m[1])
		text := strings.TrimSpace(m[2])
		base := slugify(anchorText(text))
		slug := base
		for n := 1; used[slug]; n++ {
			slug = base + "-" + strconv.Itoa(n)
		}
		used[slug] = true
		for len(stack) > 0 && stack[len(stack)-1].Level >= level {
			stack = stack[:len(stack)-1]
		}
		p := make([]string, 0, len(stack)+1)
		for _, s := range stack {
			p = append(p, s.Text)
		}
		p = append(p, displayText(text))
		s := Section{Level: level, Text: displayText(text), Slug: slug, Path: p, Line: i + 1, start: i, end: len(lines)}
		stack = append(stack, s)
		out = append(out, s)
	}
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j].Level <= out[i].Level {
				out[i].end = out[j].start
				break
			}
		}
	}
	return out
}

// findSection returns the section with this slug, and the document's lines.
func findSection(doc, slug string) (*Section, []string) {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	for _, s := range sections(doc) {
		if s.Slug == slug {
			return &s, lines
		}
	}
	return nil, lines
}

// sectionText is the section's Markdown, its heading line included, without trailing
// blank lines.
func sectionText(s *Section, lines []string) string {
	return strings.TrimRight(strings.Join(lines[s.start:s.end], "\n"), "\n \t") + "\n"
}

// sectionBody is the section's text below its heading, for comparisons: white space
// at line ends and blank-line runs don't count as a change.
func sectionBody(s *Section, lines []string) string {
	var out []string
	blank := false
	for _, l := range lines[s.start+1 : s.end] {
		l = strings.TrimRight(l, " \t")
		if l == "" {
			if !blank && len(out) > 0 {
				out = append(out, "")
			}
			blank = true
			continue
		}
		blank = false
		out = append(out, l)
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

var itemRe = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+(?:\[([ xX])\]\s+)?(.+)$`)

// Item is a list item of a section (a task item or a plain one), the unit beads are
// made from and matched on.
type Item struct {
	Text    string `json:"text"`
	Task    bool   `json:"task,omitempty"`
	Checked bool   `json:"checked,omitempty"`
}

// items lists the section's list items outside code. When the section has task items,
// only those count: the other bullets are prose.
func items(s *Section, lines []string) []Item {
	var all, tasks []Item
	fence := false
	for _, l := range lines[s.start+1 : s.end] {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fence = !fence
			continue
		}
		if fence {
			continue
		}
		m := itemRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		it := Item{Text: displayText(m[2])}
		if m[1] != "" {
			it.Task, it.Checked = true, m[1] != " "
			tasks = append(tasks, it)
		}
		all = append(all, it)
	}
	if len(tasks) > 0 {
		return tasks
	}
	return all
}

// words are a text's lower-case words, for similarity.
func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

// similarity is the Dice coefficient of two texts' word multisets: 1 for the same
// words, 0 for none in common.
func similarity(a, b string) float64 {
	wa, wb := words(a), words(b)
	if len(wa) == 0 && len(wb) == 0 {
		return 1
	}
	if len(wa) == 0 || len(wb) == 0 {
		return 0
	}
	count := map[string]int{}
	for _, w := range wa {
		count[w]++
	}
	common := 0
	for _, w := range wb {
		if count[w] > 0 {
			count[w]--
			common++
		}
	}
	return 2 * float64(common) / float64(len(wa)+len(wb))
}

// ItemChange is how one item fared between two versions of a section.
type ItemChange struct {
	Change string `json:"change"` // kept, edited, added, removed
	Base   *Item  `json:"base,omitempty"`
	Head   *Item  `json:"head,omitempty"`
}

const itemMatch = 0.6

// matchItems pairs a section's items across two versions: the same text is kept, a
// close one (word similarity ≥ 0.6, best first) is edited, the rest added or removed.
func matchItems(base, head []Item) []ItemChange {
	var out []ItemChange
	usedB, usedH := make([]bool, len(base)), make([]bool, len(head))
	norm := func(s string) string { return strings.Join(words(s), " ") }
	for i, b := range base {
		for j, h := range head {
			if !usedH[j] && norm(b.Text) == norm(h.Text) {
				usedB[i], usedH[j] = true, true
				out = append(out, ItemChange{Change: "kept", Base: &base[i], Head: &head[j]})
				break
			}
		}
	}
	type pair struct {
		i, j int
		s    float64
	}
	var pairs []pair
	for i := range base {
		for j := range head {
			if !usedB[i] && !usedH[j] {
				if s := similarity(base[i].Text, head[j].Text); s >= itemMatch {
					pairs = append(pairs, pair{i, j, s})
				}
			}
		}
	}
	for len(pairs) > 0 {
		best := 0
		for k, p := range pairs {
			if p.s > pairs[best].s {
				best = k
			}
		}
		p := pairs[best]
		usedB[p.i], usedH[p.j] = true, true
		out = append(out, ItemChange{Change: "edited", Base: &base[p.i], Head: &head[p.j]})
		rest := pairs[:0]
		for _, q := range pairs {
			if q.i != p.i && q.j != p.j {
				rest = append(rest, q)
			}
		}
		pairs = rest
	}
	for i := range base {
		if !usedB[i] {
			out = append(out, ItemChange{Change: "removed", Base: &base[i]})
		}
	}
	for j := range head {
		if !usedH[j] {
			out = append(out, ItemChange{Change: "added", Head: &head[j]})
		}
	}
	return out
}

// reanchor finds where a section went in a new version of its document, when its slug
// is gone: the heading of the same level whose title and text are most alike, with a
// bonus for the same parent heading. nil when nothing is close enough.
func reanchor(old *Section, oldLines []string, doc string) *Section {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	oldBody := sectionBody(old, oldLines)
	oldParent := strings.Join(old.Path[:len(old.Path)-1], "/")
	var best *Section
	bestScore := 0.0
	for _, s := range sections(doc) {
		if s.Level != old.Level {
			continue
		}
		score := 0.4*similarity(old.Text, s.Text) + 0.6*similarity(oldBody, sectionBody(&s, lines))
		if strings.Join(s.Path[:len(s.Path)-1], "/") == oldParent {
			score += 0.1
		}
		if score > bestScore {
			s := s
			best, bestScore = &s, score
		}
	}
	if bestScore < 0.5 {
		return nil
	}
	return best
}
