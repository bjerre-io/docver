package service

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The library index: every Markdown document on a set's main, with its kind, title,
// status and summary, and the [[links]] between documents. It is rebuilt from git when
// main moves, so git stays the source of truth and the index can always be rebuilt.

// LibraryDoc is one indexed document.
type LibraryDoc struct {
	Set       string    `json:"set"`
	SetTitle  string    `json:"set_title"`
	Path      string    `json:"path"`
	Kind      string    `json:"kind"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	Summary   string    `json:"summary"`
	UpdatedAt time.Time `json:"updated_at"`
	// Stage is a change's (proposed, ready, in-progress, done, dropped).
	Stage string `json:"stage,omitempty"`
	// LastRun and LastResult are a QA document's newest run.
	LastRun    *time.Time `json:"last_run,omitempty"`
	LastResult string     `json:"last_result,omitempty"`
}

// Backlink is a document that links to another, and from which section.
type Backlink struct {
	LibraryDoc
	Heading       string `json:"heading,omitempty"`        // the section the link is in
	TargetHeading string `json:"target_heading,omitempty"` // the section it points at
}

var (
	// [[target]], [[target#heading]], [[target|label]], [[set:target#heading|label]]
	wikiFullRe = regexp.MustCompile(`\[\[([^\[\]|#]+)(?:#([^\[\]|]*))?(?:\|[^\[\]]*)?\]\]`)
	headingRe  = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*\s*$`)
	numberedRe = regexp.MustCompile(`^\d+[.)] `)
	mdStripRe  = regexp.MustCompile("[*_`~]|!?\\[\\[([^\\]|#]+)[^\\]]*\\]\\]|!?\\[([^\\]]*)\\]\\([^)]*\\)")
)

// docKind is the document's kind: its doc_type, else qa/ or research/ by folder, else note.
func docKind(p string, fm map[string]string) string {
	if t := strings.TrimSpace(fm["doc_type"]); t != "" {
		return t
	}
	switch strings.SplitN(p, "/", 2)[0] {
	case "qa":
		return "qa"
	case "research":
		return "research"
	case "changes":
		return "change"
	case "spec":
		return "spec"
	}
	return "note"
}

// body is the document without its frontmatter.
func body(doc string) string {
	doc = strings.ReplaceAll(doc, "\r\n", "\n")
	if strings.HasPrefix(doc, "---\n") {
		if end := strings.Index(doc[4:], "\n---"); end >= 0 {
			rest := doc[4+end+4:]
			if i := strings.IndexByte(rest, '\n'); i >= 0 {
				return rest[i+1:]
			}
			return ""
		}
	}
	return doc
}

func plain(s string) string {
	s = mdStripRe.ReplaceAllStringFunc(s, func(m string) string {
		sm := mdStripRe.FindStringSubmatch(m)
		switch {
		case sm[1] != "":
			return strings.TrimSpace(sm[1])
		case strings.HasSuffix(m, ")") && strings.Contains(m, "]("):
			return sm[2]
		}
		return ""
	})
	return strings.Join(strings.Fields(s), " ")
}

// describe reads a document's title and summary: the frontmatter title or the first
// heading, and the first paragraph of prose (not a heading, list, table, quote or code).
func describe(p, doc string, fm map[string]string) (title, summary string) {
	title = strings.TrimSpace(fm["title"])
	var para []string
	inFence := false
	for _, line := range strings.Split(body(doc), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			if len(para) > 0 {
				break
			}
			continue
		}
		if inFence {
			continue
		}
		if m := headingRe.FindStringSubmatch(t); m != nil {
			if title == "" {
				title = plain(m[2])
			}
			if len(para) > 0 {
				break
			}
			continue
		}
		if t == "" {
			if len(para) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(t, "|") || strings.HasPrefix(t, ">") || strings.HasPrefix(t, "* ") || strings.HasPrefix(t, "- ") ||
			strings.HasPrefix(t, "+ ") || numberedRe.MatchString(t) || strings.HasPrefix(t, "<") {
			if len(para) > 0 {
				break
			}
			continue
		}
		para = append(para, t)
	}
	if title == "" {
		title = strings.TrimSuffix(path.Base(p), ".md")
	}
	summary = plain(strings.Join(para, " "))
	if r := []rune(summary); len(r) > 240 {
		summary = strings.TrimSpace(string(r[:237])) + "…"
	}
	return title, summary
}

type parsedLink struct {
	heading, set, target, targetHeading string
}

// linkTarget is how a link names a document: lower case, without .md and a leading ./.
func linkTarget(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	t = strings.TrimPrefix(strings.TrimPrefix(t, "./"), "/")
	return strings.TrimSuffix(t, ".md")
}

// links finds the [[links]] of a document outside code, with the section each is in.
func links(doc string) []parsedLink {
	var out []parsedLink
	section := ""
	inFence := false
	for _, line := range strings.Split(body(doc), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if m := headingRe.FindStringSubmatch(t); m != nil {
			section = plain(m[2])
		}
		t = codeSpanRe.ReplaceAllString(t, "")
		for _, m := range wikiFullRe.FindAllStringSubmatch(t, -1) {
			target, set := m[1], ""
			if i := strings.Index(target, ":"); i > 0 && !strings.Contains(target[:i], "/") {
				set, target = strings.TrimSpace(target[:i]), target[i+1:]
			}
			out = append(out, parsedLink{heading: section, set: set, target: linkTarget(target), targetHeading: strings.TrimSpace(m[2])})
		}
	}
	return out
}

// Reindex brings a set's library index up to main's head. Files whose blob didn't
// change keep their rows; a set whose head is the indexed commit costs one request.
func (s *Service) Reindex(ctx context.Context, setID int64, slug string) error {
	b, err := s.FJ.Branch(ctx, s.Cfg.Org, slug, "main")
	if err != nil {
		return fjErr(err, "main of "+slug)
	}
	head := b.Commit.ID
	var indexed string
	err = s.DB.QueryRow(ctx, `select commit_sha from doc_index where doc_set_id = $1`, setID).Scan(&indexed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if indexed == head {
		return nil
	}
	tree, err := blobs(ctx, s.FJ, s.Cfg.Org, slug, head)
	if err != nil {
		return err
	}
	have := map[string]string{}
	rows, err := s.DB.Query(ctx, `select path, blob_sha from doc where doc_set_id = $1`, setID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var p, b string
		if err := rows.Scan(&p, &b); err != nil {
			rows.Close()
			return err
		}
		have[p] = b
	}
	rows.Close()

	type indexedDoc struct {
		path, blob, kind, title, status, summary string
		stage, lastResult                        string
		lastRun                                  *time.Time
		links                                    []parsedLink
		content                                  string
	}
	var changed []indexedDoc
	for p, blob := range tree {
		if !strings.HasSuffix(p, ".md") || strings.EqualFold(path.Base(p), "README.md") || have[p] == blob {
			continue
		}
		f, err := s.FJ.File(ctx, s.Cfg.Org, slug, p, head)
		if err != nil {
			return err
		}
		fm, _ := frontmatter(f.Content)
		title, summary := describe(p, f.Content, fm)
		status := strings.ToLower(strings.TrimSpace(fm["status"]))
		if status != "curated" {
			status = "draft"
		}
		d := indexedDoc{path: p, blob: blob, kind: docKind(p, fm), title: title, status: status, summary: summary, links: links(f.Content), content: f.Content}
		if isChange(p, d.kind) {
			d.stage = stageOf(fm)
		}
		if isQA(p, d.kind) {
			d.lastRun, d.lastResult = lastRun(f.Content)
		}
		changed = append(changed, d)
	}

	// Renames: a document gone from the index whose blob, or most of whose text, is now
	// at a new path. Recorded so references to the old path still resolve.
	var removed []string
	for p := range have {
		if b, ok := tree[p]; !ok || b == "" {
			removed = append(removed, p)
		}
	}
	added := map[string]newDoc{}
	for _, d := range changed {
		if _, ok := have[d.path]; !ok {
			added[d.path] = newDoc{d.blob, d.content}
		}
	}
	renames := renamesBetween(removed, have, added, func(p string) string {
		if indexed == "" {
			return ""
		}
		f, err := s.FJ.File(ctx, s.Cfg.Org, slug, p, indexed)
		if err != nil {
			return ""
		}
		return f.Content
	})

	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	for old, nw := range renames {
		if _, err := tx.Exec(ctx, `insert into doc_rename (doc_set_id, old_path, new_path, commit_sha) values ($1, $2, $3, $4)
			on conflict do nothing`, setID, old, nw, head); err != nil {
			return err
		}
	}
	for p := range have {
		if b, ok := tree[p]; !ok || !strings.HasSuffix(p, ".md") || b == "" {
			if _, err := tx.Exec(ctx, `delete from doc where doc_set_id = $1 and path = $2`, setID, p); err != nil {
				return err
			}
		}
	}
	setIDs := map[string]*int64{}
	setOf := func(slug string) (*int64, error) {
		if slug == "" {
			return &setID, nil
		}
		if id, ok := setIDs[slug]; ok {
			return id, nil
		}
		var id int64
		err := tx.QueryRow(ctx, `select id from doc_set where slug = $1`, slug).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			setIDs[slug] = nil
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		setIDs[slug] = &id
		return &id, nil
	}
	for _, d := range changed {
		if _, err := tx.Exec(ctx, `insert into doc (doc_set_id, path, blob_sha, kind, title, status, summary, stage, last_run, last_result, updated_at)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now())
			on conflict (doc_set_id, path) do update set blob_sha = excluded.blob_sha, kind = excluded.kind, title = excluded.title,
				status = excluded.status, summary = excluded.summary, stage = excluded.stage, last_run = excluded.last_run,
				last_result = excluded.last_result, updated_at = now()`,
			setID, d.path, d.blob, d.kind, d.title, d.status, d.summary, d.stage, d.lastRun, d.lastResult); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `delete from doc_link where doc_set_id = $1 and path = $2`, setID, d.path); err != nil {
			return err
		}
		for _, l := range d.links {
			tid, err := setOf(l.set)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `insert into doc_link (doc_set_id, path, heading, target_set_id, target, target_heading) values ($1, $2, $3, $4, $5, $6)`,
				setID, d.path, l.heading, tid, l.target, l.targetHeading); err != nil {
				return err
			}
		}
	}
	sl := s.setLinks(ctx, slug, head, tree)
	if _, err := tx.Exec(ctx, `update doc_set set repos = $2, beads = $3 where id = $1`, setID, sl.repos(), sl.beadsJSON()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `insert into doc_index (doc_set_id, commit_sha, at) values ($1, $2, now())
		on conflict (doc_set_id) do update set commit_sha = excluded.commit_sha, at = now()`, setID, head); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if indexed != "" {
		s.recordPush(ctx, setID, slug, "main", indexed, head, tree)
	}
	// Beads pointing into the set: their sections may have moved on.
	if err := s.refreshDrift(ctx, setID); err != nil {
		s.Log.Warn("bead drift", "set", slug, "err", err)
	}
	return nil
}

// reindexSlug is Reindex for a set known by slug; failures are logged, not returned:
// the index catches up at the next change or resync.
func (s *Service) reindexSlug(ctx context.Context, slug string) {
	id, err := s.setID(ctx, slug)
	if err == nil {
		err = s.Reindex(ctx, id, slug)
	}
	if err != nil {
		s.Log.Error("library index", "set", slug, "err", err)
	}
}

const libraryColumns = `s.slug, s.title, d.path, d.kind, d.title, d.status, d.summary, d.updated_at, d.stage, d.last_run, d.last_result`

func scanLibraryDoc(row pgx.Row, extra ...any) (LibraryDoc, error) {
	var d LibraryDoc
	err := row.Scan(append([]any{&d.Set, &d.SetTitle, &d.Path, &d.Kind, &d.Title, &d.Status, &d.Summary, &d.UpdatedAt, &d.Stage, &d.LastRun, &d.LastResult}, extra...)...)
	return d, err
}

// DocQuery filters the library.
type DocQuery struct {
	Q      string // words in the title, summary or path
	Kind   string
	Set    string
	Status string
	Stage  string // changes at this stage
	Limit  int
}

// Docs lists the library's documents, newest first.
func (s *Service) Docs(ctx context.Context, q DocQuery) ([]LibraryDoc, error) {
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 200
	}
	sql := `select ` + libraryColumns + ` from doc d join doc_set s on s.id = d.doc_set_id
		where ($1 = '' or s.slug = $1) and ($2 = '' or d.kind = $2) and ($3 = '' or d.status = $3) and ($4 = '' or d.stage = $4)`
	args := []any{q.Set, q.Kind, q.Status, q.Stage}
	for _, w := range strings.Fields(q.Q) {
		args = append(args, "%"+strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(w)+"%")
		n := len(args)
		sql += fmt.Sprintf(` and (d.title ilike $%d or d.summary ilike $%d or d.path ilike $%d or s.title ilike $%d)`, n, n, n, n)
	}
	args = append(args, q.Limit)
	sql += fmt.Sprintf(` order by d.updated_at desc, s.slug, d.path limit $%d`, len(args))
	rows, err := s.DB.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LibraryDoc{}
	for rows.Next() {
		d, err := scanLibraryDoc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Backlinks lists the documents that link to set/path (by path, the end of its path
// or file name), in any set.
func (s *Service) Backlinks(ctx context.Context, slug, p string) ([]Backlink, error) {
	id, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	// A link names the document by its path or any end of it: spec/platform/x,
	// platform/x or x.
	parts := strings.Split(linkTarget(p), "/")
	targets := make([]string, len(parts))
	for i := range parts {
		targets[i] = strings.Join(parts[i:], "/")
	}
	rows, err := s.DB.Query(ctx, `select distinct `+libraryColumns+`, l.heading, l.target_heading
		from doc_link l join doc d on d.doc_set_id = l.doc_set_id and d.path = l.path join doc_set s on s.id = d.doc_set_id
		where l.target_set_id = $1 and l.target = any($2) and not (l.doc_set_id = $1 and d.path = $3)
		order by s.slug, d.path, l.heading`, id, targets, p)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Backlink{}
	for rows.Next() {
		var b Backlink
		if b.LibraryDoc, err = scanLibraryDoc(rows, &b.Heading, &b.TargetHeading); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// renameMatch is how alike an old and a new document must be to count as a rename.
const renameMatch = 0.6

// newDoc is an added document, for rename detection.
type newDoc struct{ blob, content string }

// renamesBetween pairs removed documents with added ones: the same blob first, then the
// most similar text (word similarity ≥ 0.6), each document used once. content reads a
// removed document's text at the indexed commit ("" when it can't).
func renamesBetween(removed []string, oldBlob map[string]string, added map[string]newDoc, content func(string) string) map[string]string {
	out := map[string]string{}
	taken := map[string]bool{}
	sort.Strings(removed)
	var rest []string
	for _, r := range removed {
		match := ""
		for p, d := range added {
			if !taken[p] && d.blob == oldBlob[r] && (match == "" || p < match) {
				match = p
			}
		}
		if match != "" {
			out[r], taken[match] = match, true
		} else {
			rest = append(rest, r)
		}
	}
	type pair struct {
		old, nw string
		s       float64
	}
	var pairs []pair
	for _, r := range rest {
		oc := content(r)
		if strings.TrimSpace(oc) == "" {
			continue
		}
		ob := body(oc)
		for p, d := range added {
			if taken[p] {
				continue
			}
			if sc := similarity(ob, body(d.content)); sc >= renameMatch {
				pairs = append(pairs, pair{r, p, sc})
			}
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].s != pairs[j].s {
			return pairs[i].s > pairs[j].s
		}
		return pairs[i].old+pairs[i].nw < pairs[j].old+pairs[j].nw
	})
	for _, p := range pairs {
		if _, done := out[p.old]; done || taken[p.nw] {
			continue
		}
		out[p.old], taken[p.nw] = p.nw, true
	}
	return out
}
