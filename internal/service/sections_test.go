package service

import (
	"strings"
	"testing"
)

func TestSlugs(t *testing.T) {
	doc := "---\ntitle: x\n# not a heading\n---\n# Beads integration\n\n## 1. Reference format\n\n```\n# in code\n```\n\n" +
		"## Resolving and reading?\n\n## See [the spec](http://x/y) and [[library#Links]]\n\n## `read_doc` with **section**\n\n" +
		"## Plan\n\n### Phase 1\n\n## Plan\n\n## Plan 1\n\n    # indented code\n\n## Æble — søg\n"
	var got []string
	for _, s := range sections(doc) {
		got = append(got, s.Slug)
	}
	want := []string{"beads-integration", "1-reference-format", "resolving-and-reading", "see-the-spec-and", "read_doc-with-section",
		"plan", "phase-1", "plan-1", "plan-1-1", "æble-søg"}
	// docver-web keeps "_" out (not a letter or digit): read_doc → readdoc.
	want[4] = "readdoc-with-section"
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("slugs\n got %v\nwant %v", got, want)
	}
}

func TestSectionsAndItems(t *testing.T) {
	doc := "# Change\n\nIntro.\n\n## Plan\n\n### Phase 1\n* [ ] read_doc with section\n* [x] resolve_ref\n- a plain bullet\n\n" +
		"### Phase 2\n1. first\n2. second\n\n## Tests\n\n- one\n"
	s, lines := findSection(doc, "plan")
	if s == nil || s.Level != 2 || strings.Join(s.Path, " > ") != "Change > Plan" {
		t.Fatalf("plan: %+v", s)
	}
	if c, _ := findSection("# `read_doc` with **section** and [[library#Links|links]]\n", "readdoc-with-section-and"); c == nil || c.Text != "read_doc with section and links" {
		t.Fatalf("plan: %+v", s)
	}
	if txt := sectionText(s, lines); !strings.HasPrefix(txt, "## Plan\n") || !strings.Contains(txt, "2. second") || strings.Contains(txt, "Tests") {
		t.Fatalf("plan text: %q", txt)
	}
	p1, _ := findSection(doc, "phase-1")
	its := items(p1, lines)
	if len(its) != 2 || !its[0].Task || its[0].Checked || !its[1].Checked || its[1].Text != "resolve_ref" || its[0].Text != "read_doc with section" {
		t.Fatalf("task items win over bullets: %+v", its)
	}
	p2, _ := findSection(doc, "phase-2")
	if its := items(p2, lines); len(its) != 2 || its[0].Text != "first" || its[0].Task {
		t.Fatalf("numbered items: %+v", its)
	}
	if s, _ := findSection(doc, "nope"); s != nil {
		t.Fatal("found a missing section")
	}
}

func TestMatchItems(t *testing.T) {
	base := []Item{{Text: "read_doc with section"}, {Text: "resolve_ref with changed_since"}, {Text: "copy as reference"}}
	head := []Item{{Text: "Read_doc with section"}, {Text: "resolve_ref with changed_since and heading re-anchoring"}, {Text: "explicit anchors"}}
	got := map[string]string{}
	for _, c := range matchItems(base, head) {
		switch c.Change {
		case "kept", "edited":
			got[c.Base.Text] = c.Change + ":" + c.Head.Text
		case "removed":
			got[c.Base.Text] = "removed"
		case "added":
			got["+"+c.Head.Text] = "added"
		}
	}
	if got["read_doc with section"] != "kept:Read_doc with section" ||
		got["resolve_ref with changed_since"] != "edited:resolve_ref with changed_since and heading re-anchoring" ||
		got["copy as reference"] != "removed" || got["+explicit anchors"] != "added" || len(got) != 4 {
		t.Fatalf("matched: %v", got)
	}
}

func TestReanchor(t *testing.T) {
	old := "# D\n\n## Design\n\n### Renames\nFiles renamed in git are recorded at reindex and old paths resolve.\n\n### Anchors\nOptional explicit anchors.\n"
	cur := "# D\n\n## Design\n\n### File renames\nFiles renamed in git are recorded at reindex, and old paths resolve.\n\n### Anchors\nOptional explicit anchors.\n"
	os, ol := findSection(old, "renames")
	got := reanchor(os, ol, cur)
	if got == nil || got.Slug != "file-renames" {
		t.Fatalf("reanchor: %+v", got)
	}
	gone := "# D\n\n## Design\n\n### Anchors\nOptional explicit anchors.\n"
	if got := reanchor(os, ol, gone); got != nil {
		t.Fatalf("reanchored a removed section to %q", got.Slug)
	}
}

func TestRenamesBetween(t *testing.T) {
	text := "# Requirements\n\nThe system must resolve references after renames and keep old links working for readers.\n"
	got := renamesBetween(
		[]string{"requirements.md", "design.md", "gone.md"},
		map[string]string{"requirements.md": "b1", "design.md": "b2", "gone.md": "b3"},
		map[string]newDoc{
			"spec/requirements.md": {"b1", text},
			"spec/design.md":       {"b9", "# Design\n\nResolving references, renames, sections and the editor's links.\n\nMore.\n"},
			"spec/other.md":        {"b8", "# Something else entirely\n"},
		},
		func(p string) string {
			if p == "design.md" {
				return "# Design\n\nResolving references, renames, sections and the editor's links.\n"
			}
			return "# Old\n\nnothing alike\n"
		})
	if got["requirements.md"] != "spec/requirements.md" || got["design.md"] != "spec/design.md" || len(got) != 2 {
		t.Fatalf("renames: %v", got)
	}
}

func TestParseRef(t *testing.T) {
	r, err := ParseRef("docver:fleet/spec/caching.md@accepted/3#cache-invalidation")
	if err != nil || r.Set != "fleet" || r.Path != "spec/caching.md" || r.Rev != "accepted/3" || r.Section != "cache-invalidation" {
		t.Fatalf("parse: %+v %v", r, err)
	}
	if r.String() != "docver:fleet/spec/caching.md@accepted/3#cache-invalidation" {
		t.Fatalf("string: %s", r)
	}
	if r, err := ParseRef("docver:fleet/design.md"); err != nil || r.Rev != "" || r.Section != "" {
		t.Fatalf("plain: %+v %v", r, err)
	}
	for _, bad := range []string{"fleet/design.md", "docver:fleet", "docver:fleet/../x.md", "docver:fleet/a.md@", "docver:/a.md"} {
		if _, err := ParseRef(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}
