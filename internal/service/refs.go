package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/aymanbagabas/go-udiff"
	"github.com/bjerre-io/docver/internal/forgejo"
	"github.com/jackc/pgx/v5"
)

// References into docver, as beads and other tools hold them:
//
//	docver:<set>/<path>[@<rev>][#<section>]
//
// <rev> is any git ref (left out: live main); <section> a heading's anchor slug
// (changes/beads-integration.md, Reference format).

const refScheme = "docver:"

// DocRef is a parsed reference.
type DocRef struct {
	Set     string `json:"set"`
	Path    string `json:"path"`
	Rev     string `json:"rev,omitempty"`
	Section string `json:"section,omitempty"`
}

func (r DocRef) String() string {
	s := refScheme + r.Set + "/" + r.Path
	if r.Rev != "" {
		s += "@" + r.Rev
	}
	if r.Section != "" {
		s += "#" + r.Section
	}
	return s
}

// ParseRef reads docver:<set>/<path>[@<rev>][#<section>].
func ParseRef(s string) (DocRef, error) {
	var r DocRef
	bad := func(why string) (DocRef, error) {
		return r, badRequest(fmt.Sprintf("%q isn't a docver reference (docver:<set>/<path>[@<rev>][#<section>]): %s", s, why))
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), refScheme)
	if !ok {
		return bad("it doesn't start with docver:")
	}
	rest, r.Section, _ = strings.Cut(rest, "#")
	if i := strings.LastIndex(rest, "@"); i >= 0 {
		rest, r.Rev = rest[:i], rest[i+1:]
		if r.Rev == "" {
			return bad("empty @rev")
		}
		if _, err := cleanRef(r.Rev); err != nil {
			return r, err
		}
	}
	set, p, ok := strings.Cut(rest, "/")
	if !ok || set == "" || p == "" {
		return bad("no <set>/<path>")
	}
	cp, err := cleanPath(p)
	if err != nil {
		return r, err
	}
	r.Set, r.Path = set, cp
	return r, nil
}

// Moved says where a reference pointed before a rename.
type Moved struct {
	Path    string `json:"path,omitempty"`
	Section string `json:"section,omitempty"`
}

// Resolved is what a reference points at now.
type Resolved struct {
	Ref          string   `json:"ref"`     // the reference as given
	Current      string   `json:"current"` // the reference after renames
	Set          string   `json:"set"`
	Path         string   `json:"path"`
	Rev          string   `json:"rev"`
	Commit       string   `json:"commit"`            // the rev's commit
	Section      string   `json:"section,omitempty"` // the slug now
	Heading      string   `json:"heading,omitempty"` // the heading's text
	HeadingPath  []string `json:"heading_path,omitempty"`
	SectionFound bool     `json:"section_found"`
	MovedFrom    *Moved   `json:"moved_from,omitempty"`
	URL          string   `json:"url"`
	// With a base sha: did the section (or the document, without a section) change
	// between that commit and the rev, and where to see how.
	Base         string `json:"base,omitempty"`
	ChangedSince *bool  `json:"changed_since,omitempty"`
	CompareURL   string `json:"compare_url,omitempty"`
}

// renamedTo follows a path's renames forward on a set's main, newest last: a file
// renamed twice resolves to its last name; renaming back is followed in time order.
func (s *Service) renamedTo(ctx context.Context, setID int64, p string) (string, error) {
	var after time.Time
	for hop := 0; hop < 20; hop++ {
		var next string
		var at time.Time
		err := s.DB.QueryRow(ctx, `select new_path, at from doc_rename where doc_set_id = $1 and old_path = $2 and at > $3
			order by at limit 1`, setID, p, after).Scan(&next, &at)
		if errors.Is(err, pgx.ErrNoRows) {
			return p, nil
		}
		if err != nil {
			return "", err
		}
		p, after = next, at
	}
	return p, nil
}

// formerNames are the paths a file had before, newest first.
func (s *Service) formerNames(ctx context.Context, setID int64, p string) ([]string, error) {
	var out []string
	seen := map[string]bool{p: true}
	before := time.Now().Add(time.Hour)
	for hop := 0; hop < 20; hop++ {
		var prev string
		var at time.Time
		err := s.DB.QueryRow(ctx, `select old_path, at from doc_rename where doc_set_id = $1 and new_path = $2 and at < $3
			order by at desc limit 1`, setID, p, before).Scan(&prev, &at)
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !seen[prev] {
			out = append(out, prev)
			seen[prev] = true
		}
		p, before = prev, at
	}
	return out, nil
}

// fileAt reads a file at a commit, trying the names it had there when it has been
// renamed since. ok is false when none of them exists at that commit.
func (s *Service) fileAt(ctx context.Context, setID int64, slug, p, commit string) (*forgejo.File, bool, error) {
	f, err := s.FJ.File(ctx, s.Cfg.Org, slug, p, commit)
	if err == nil {
		return f, true, nil
	}
	if !forgejo.IsStatus(err, 404) {
		return nil, false, err
	}
	names, err := s.formerNames(ctx, setID, p)
	if err != nil {
		return nil, false, err
	}
	for _, n := range names {
		f, err := s.FJ.File(ctx, s.Cfg.Org, slug, n, commit)
		if err == nil {
			return f, true, nil
		}
		if !forgejo.IsStatus(err, 404) {
			return nil, false, err
		}
	}
	return nil, false, nil
}

func (s *Service) webURL(r DocRef) string {
	u := strings.TrimSuffix(s.Cfg.WebBase, "/") + "/s/" + url.PathEscape(r.Set) + "/view/" + (&url.URL{Path: r.Path}).EscapedPath()
	if r.Rev != "" {
		u += "?ref=" + url.QueryEscape(r.Rev)
	}
	if r.Section != "" {
		u += "#" + url.PathEscape(r.Section)
	}
	return u
}

func (s *Service) compareURL(set, base, head string) string {
	return strings.TrimSuffix(s.Cfg.WebBase, "/") + "/s/" + url.PathEscape(set) + "/compare?base=" + url.QueryEscape(base) + "&head=" + url.QueryEscape(head)
}

// lastWithSection finds the newest version of a file (by its history at commit) that
// still had a heading with this slug: where a renamed heading was last seen.
func (s *Service) lastWithSection(ctx context.Context, setID int64, slug, p, commit, section string) (*Section, []string, error) {
	paths := []string{p}
	former, err := s.formerNames(ctx, setID, p)
	if err != nil {
		return nil, nil, err
	}
	paths = append(paths, former...)
	for _, fp := range paths {
		cs, err := s.FJ.Commits(ctx, s.Cfg.Org, slug, commit, fp, 30)
		if err != nil {
			if forgejo.IsStatus(err, 404) {
				continue
			}
			return nil, nil, err
		}
		for _, c := range cs {
			f, err := s.FJ.File(ctx, s.Cfg.Org, slug, fp, c.SHA)
			if err != nil {
				continue // deleted in that commit
			}
			if sec, lines := findSection(f.Content, section); sec != nil {
				return sec, lines, nil
			}
		}
	}
	return nil, nil, nil
}

// ResolveDocRef says what a reference points at now: the file after renames, the section
// after heading renames (by outline position and text), its web URL, and with a base
// sha whether it changed since.
func (s *Service) ResolveDocRef(ctx context.Context, ref, base string) (*Resolved, error) {
	r, err := ParseRef(ref)
	if err != nil {
		return nil, err
	}
	setID, err := s.setID(ctx, r.Set)
	if err != nil {
		return nil, err
	}
	rev := r.Rev
	if rev == "" {
		rev = "main"
	}
	commit, err := s.FJ.ResolveRef(ctx, s.Cfg.Org, r.Set, rev)
	if err != nil {
		return nil, fjErr(err, fmt.Sprintf("no ref %q in %q", rev, r.Set))
	}
	out := &Resolved{Ref: ref, Set: r.Set, Rev: rev, Commit: commit}
	cur := r
	f, err := s.FJ.File(ctx, s.Cfg.Org, r.Set, r.Path, commit)
	if err != nil && forgejo.IsStatus(err, 404) {
		np, rerr := s.renamedTo(ctx, setID, r.Path)
		if rerr != nil {
			return nil, rerr
		}
		if np != r.Path {
			f, err = s.FJ.File(ctx, s.Cfg.Org, r.Set, np, commit)
			if err == nil {
				cur.Path = np
				out.MovedFrom = &Moved{Path: r.Path}
			}
		}
	}
	if err != nil {
		return nil, fjErr(err, fmt.Sprintf("no file %q at %q in %q", r.Path, rev, r.Set))
	}
	out.Path = cur.Path

	var sec *Section
	var lines []string
	if r.Section != "" {
		sec, lines = findSection(f.Content, r.Section)
		if sec == nil {
			// The heading was renamed or removed: find it where it was last seen (at the
			// base, or the newest version that had it) and look for it in this version.
			var old *Section
			var oldLines []string
			if base != "" {
				if bf, ok, err := s.fileAt(ctx, setID, r.Set, cur.Path, base); err != nil {
					return nil, err
				} else if ok {
					old, oldLines = findSection(bf.Content, r.Section)
				}
			}
			if old == nil {
				if old, oldLines, err = s.lastWithSection(ctx, setID, r.Set, cur.Path, commit, r.Section); err != nil {
					return nil, err
				}
			}
			if old != nil {
				if sec = reanchor(old, oldLines, f.Content); sec != nil {
					lines = strings.Split(strings.ReplaceAll(f.Content, "\r\n", "\n"), "\n")
					cur.Section = sec.Slug
					if out.MovedFrom == nil {
						out.MovedFrom = &Moved{}
					}
					out.MovedFrom.Section = r.Section
				}
			}
		}
		if sec != nil {
			out.SectionFound = true
			out.Section, out.Heading, out.HeadingPath = sec.Slug, sec.Text, sec.Path
		}
	}
	out.Current = cur.String()
	out.URL = s.webURL(cur)

	if base != "" {
		if _, err := cleanRef(base); err != nil {
			return nil, err
		}
		changed := true
		bf, ok, err := s.fileAt(ctx, setID, r.Set, cur.Path, base)
		if err != nil {
			return nil, err
		}
		switch {
		case !ok:
			// no file at the base: changed
		case r.Section == "":
			changed = strings.TrimSpace(body(bf.Content)) != strings.TrimSpace(body(f.Content))
		case sec != nil:
			if bs, bl := findSection(bf.Content, r.Section); bs != nil {
				changed = sectionBody(bs, bl) != sectionBody(sec, lines)
			}
		}
		out.Base, out.ChangedSince = base, &changed
		out.CompareURL = s.compareURL(r.Set, base, rev)
	}
	return out, nil
}

// SectionRead is a section of a document, with where it sits.
type SectionRead struct {
	Set         string   `json:"set"`
	Path        string   `json:"path"`
	Ref         string   `json:"ref"`
	Commit      string   `json:"commit"` // the newest commit at ref that touched the file
	BlobSHA     string   `json:"blob_sha"`
	Section     string   `json:"section"`
	Heading     string   `json:"heading"`
	HeadingPath []string `json:"heading_path"`
	Line        int      `json:"line"`
	Content     string   `json:"content"`
}

// sectionNotFound lists the slugs there are, so the caller can correct the reference.
func sectionNotFound(p, ref, section, doc string) *Problem {
	var slugs []string
	for _, s := range sections(doc) {
		slugs = append(slugs, s.Slug)
	}
	return problem(404, "Not found", fmt.Sprintf("no section %q in %q at %q", section, p, ref), "sections", slugs)
}

// ReadSection is one heading of a document and what is under it.
func (s *Service) ReadSection(ctx context.Context, slug, p, ref, section string) (*SectionRead, error) {
	f, err := s.File(ctx, slug, p, ref)
	if err != nil {
		return nil, err
	}
	sec, lines := findSection(f.Content, section)
	if sec == nil {
		return nil, sectionNotFound(f.Path, f.Ref, section, f.Content)
	}
	return &SectionRead{Set: slug, Path: f.Path, Ref: f.Ref, Commit: f.Commit, BlobSHA: f.BlobSHA,
		Section: sec.Slug, Heading: sec.Text, HeadingPath: sec.Path, Line: sec.Line, Content: sectionText(sec, lines)}, nil
}

// SectionDiff is how one section changed between two commits.
type SectionDiff struct {
	Set      string       `json:"set"`
	Path     string       `json:"path"`
	Section  string       `json:"section"`
	Base     string       `json:"base"`
	Head     string       `json:"head"`
	BasePath string       `json:"base_path,omitempty"` // the file's name at base, when it was renamed since
	HeadSlug string       `json:"head_section,omitempty"`
	BaseText string       `json:"base_text"` // "" when the section didn't exist
	HeadText string       `json:"head_text"`
	Changed  bool         `json:"changed"`
	Diff     string       `json:"diff"`
	Items    []ItemChange `json:"items"`
	Heading  string       `json:"heading,omitempty"`
	Found    string       `json:"found"` // both, base, head, neither
}

// SectionDiff compares a section at two refs, following file renames and a renamed
// heading, and matches its list items by text: kept, edited, added, removed.
func (s *Service) SectionDiff(ctx context.Context, slug, p, section, base, head string) (*SectionDiff, error) {
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	if p, err = cleanPath(p); err != nil {
		return nil, err
	}
	if base == "" {
		return nil, badRequest("base is required")
	}
	if base, err = cleanRef(base); err != nil {
		return nil, err
	}
	if head, err = cleanRef(head); err != nil {
		return nil, err
	}
	np, err := s.renamedTo(ctx, setID, p)
	if err != nil {
		return nil, err
	}
	d := &SectionDiff{Set: slug, Path: np, Section: section, Base: base, Head: head, Items: []ItemChange{}}
	hf, hok, err := s.fileAt(ctx, setID, slug, np, head)
	if err != nil {
		return nil, err
	}
	bf, bok, err := s.fileAt(ctx, setID, slug, np, base)
	if err != nil {
		return nil, err
	}
	if !hok && !bok {
		return nil, notFound(fmt.Sprintf("no file %q at %q or %q in %q", p, base, head, slug))
	}
	if bok && bf.Path != np {
		d.BasePath = bf.Path
	}
	var bs, hs *Section
	var bl, hl []string
	if bok {
		if section == "" {
			bl = strings.Split(strings.ReplaceAll(bf.Content, "\r\n", "\n"), "\n")
		} else {
			bs, bl = findSection(bf.Content, section)
		}
	}
	if hok {
		if section == "" {
			hl = strings.Split(strings.ReplaceAll(hf.Content, "\r\n", "\n"), "\n")
		} else if hs, hl = findSection(hf.Content, section); hs == nil && bs != nil {
			if hs = reanchor(bs, bl, hf.Content); hs != nil {
				hl = strings.Split(strings.ReplaceAll(hf.Content, "\r\n", "\n"), "\n")
				d.HeadSlug = hs.Slug
			}
		}
	}
	whole := func(lines []string) *Section { return &Section{start: -1, end: len(lines), Path: []string{""}} }
	if section == "" {
		if bok {
			bs = whole(bl)
			bs.start = 0
		}
		if hok {
			hs = whole(hl)
			hs.start = 0
		}
	}
	switch {
	case bs != nil && hs != nil:
		d.Found = "both"
	case bs != nil:
		d.Found = "base"
	case hs != nil:
		d.Found = "head"
	default:
		d.Found = "neither"
	}
	if bs != nil {
		if section == "" {
			d.BaseText = bf.Content
		} else {
			d.BaseText = sectionText(bs, bl)
		}
	}
	if hs != nil {
		if section == "" {
			d.HeadText = hf.Content
		} else {
			d.HeadText = sectionText(hs, hl)
			d.Heading = hs.Text
		}
	}
	if d.Heading == "" && bs != nil && section != "" {
		d.Heading = bs.Text
	}
	label := np
	if section != "" {
		label += "#" + section
	}
	d.Diff = udiff.Unified("a/"+label, "b/"+label, d.BaseText, d.HeadText)
	d.Changed = d.Diff != ""
	var bi, hi []Item
	if bs != nil {
		bi = itemsOf(bs, bl, section == "")
	}
	if hs != nil {
		hi = itemsOf(hs, hl, section == "")
	}
	d.Items = matchItems(bi, hi)
	if d.Items == nil {
		d.Items = []ItemChange{}
	}
	return d, nil
}

// itemsOf is items() for a section, or for a whole document when whole: there the
// section starts before the first line.
func itemsOf(s *Section, lines []string, whole bool) []Item {
	if whole {
		return items(&Section{start: -1, end: len(lines)}, lines)
	}
	return items(s, lines)
}
