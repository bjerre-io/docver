package service

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bjerre-io/docver/internal/beads"
	"github.com/jackc/pgx/v5"
)

// Reading the beads cache: a set's or a document's beads with filters, one bead in
// detail, and the known prefixes (changes/bead-boards.md, 1. Data).

// Bead is a cached bead with one of its references (none for an unlinked bead).
type Bead struct {
	Database    string     `json:"database"`
	Set         string     `json:"set,omitempty"` // in BeadDocs
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Status      string     `json:"status"`
	Priority    *int16     `json:"priority,omitempty"`
	Type        string     `json:"issue_type"`
	Assignee    string     `json:"assignee,omitempty"`
	Labels      []string   `json:"labels,omitempty"`
	Parent      string     `json:"parent,omitempty"`
	Ready       bool       `json:"ready"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ClosedAt    *time.Time `json:"closed_at,omitempty"`
	CloseReason string     `json:"close_reason,omitempty"`
	Estimate    *int32     `json:"estimate,omitempty"` // minutes
	Ref         string     `json:"ref"`                // "" for an unlinked bead
	Path        string     `json:"path"`
	Section     string     `json:"section"` // the slug now; "" = the whole document
	Heading     string     `json:"heading,omitempty"`
	Item        string     `json:"item,omitempty"`
	Base        string     `json:"docver_sha,omitempty"`
	Role        string     `json:"role"`  // spec, source, related; "" unlinked
	Drift       string     `json:"drift"` // "" unlinked
	ExternalRef string     `json:"external_ref,omitempty"`
	// The description's first line, for cards (changes/board-v2.md 4).
	Summary string `json:"summary,omitempty"`
	// Open blockers and how many open beads wait for this one (changes/board-v2.md 5),
	// from blocks edges in the cache, so cards needn't load the graph.
	BlockedBy []string `json:"blocked_by,omitempty"`
	Unblocks  int      `json:"unblocks,omitempty"`
}

// BeadSource is how fresh a database's cache is.
type BeadSource struct {
	Database string     `json:"database"`
	Prefix   string     `json:"prefix,omitempty"`
	ReadAt   *time.Time `json:"read_at,omitempty"`
	Stale    bool       `json:"stale"` // the last check failed: shown "as of read_at"
	Error    string     `json:"error,omitempty"`
}

// DocBeads is the beads pointing into a document, or into a whole set.
type DocBeads struct {
	Set     string       `json:"set"`
	Path    string       `json:"path,omitempty"`
	Beads   []Bead       `json:"beads"`
	Sources []BeadSource `json:"sources"`
	// Counts per document (set-wide only): by status, and how many need a rebase.
	Docs map[string]*BeadCounts `json:"docs,omitempty"`
}

type BeadCounts struct {
	Total      int `json:"total"`
	Closed     int `json:"closed"`
	InProgress int `json:"in_progress"`
	Drifted    int `json:"drifted"` // behind, changed, moved or orphaned
}

// BeadFilter narrows a set's beads. Empty fields don't filter; lists match any.
type BeadFilter struct {
	Path     string   // one document (doc= or path=)
	Status   []string // as bd has it: open, in_progress, blocked, closed, ...
	Type     []string
	Label    []string // has any of them
	Assignee string   // "-" = nobody
	Ready    *bool
	Drift    []string // current, behind, changed, moved, orphaned; "needs" = any but current
	Epic     string   // the epic and everything under it
	Q        string   // in the id or title
	// Linked: "yes" (default) the beads pointing into the set; "no" the beads of
	// the set's databases that point nowhere in docver; "any" both.
	Linked string
}

func splitList(v string) []string {
	var out []string
	for _, f := range strings.Split(v, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// BeadFilterFromQuery reads ?status=&type=&label=&assignee=&ready=&drift=&epic=&doc=&q=&linked=.
func BeadFilterFromQuery(q url.Values) (BeadFilter, error) {
	f := BeadFilter{
		Path: q.Get("doc"), Status: splitList(q.Get("status")), Type: splitList(q.Get("type")),
		Label: splitList(q.Get("label")), Assignee: strings.TrimSpace(q.Get("assignee")),
		Drift: splitList(q.Get("drift")), Epic: strings.TrimSpace(q.Get("epic")),
		Q: strings.TrimSpace(q.Get("q")), Linked: q.Get("linked"),
	}
	if f.Path == "" {
		f.Path = q.Get("path")
	}
	switch q.Get("ready") {
	case "":
	case "true", "yes", "1":
		t := true
		f.Ready = &t
	case "false", "no", "0":
		v := false
		f.Ready = &v
	default:
		return f, badRequest("ready: true or false")
	}
	return f, f.check()
}

func (f *BeadFilter) check() error {
	switch f.Linked {
	case "":
		f.Linked = "yes"
	case "yes", "no", "any":
	default:
		return badRequest("linked: yes, no or any")
	}
	for _, d := range f.Drift {
		switch d {
		case "current", "behind", "changed", "moved", "orphaned", "needs":
		default:
			return badRequest(fmt.Sprintf("drift %q: current, behind, changed, moved, orphaned or needs", d))
		}
	}
	return nil
}

func anyOf(list []string, v string) bool {
	if len(list) == 0 {
		return true
	}
	for _, x := range list {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

// match is the filter's test for one row; underEpic says whether a bead is the
// filter's epic or under it.
func (f BeadFilter) match(b Bead, underEpic func(db, id string) bool) bool {
	if !anyOf(f.Status, b.Status) || !anyOf(f.Type, b.Type) {
		return false
	}
	if len(f.Label) > 0 {
		hit := false
		for _, l := range b.Labels {
			hit = hit || anyOf(f.Label, l)
		}
		if !hit {
			return false
		}
	}
	switch f.Assignee {
	case "":
	case "-":
		if b.Assignee != "" {
			return false
		}
	default:
		if !strings.EqualFold(f.Assignee, b.Assignee) {
			return false
		}
	}
	if f.Ready != nil && *f.Ready != b.Ready {
		return false
	}
	if len(f.Drift) > 0 {
		hit := false
		for _, d := range f.Drift {
			hit = hit || d == b.Drift || (d == "needs" && b.Drift != "" && b.Drift != "current")
		}
		if !hit {
			return false
		}
	}
	if f.Q != "" {
		q := strings.ToLower(f.Q)
		if !strings.Contains(strings.ToLower(b.ID), q) && !strings.Contains(strings.ToLower(b.Title), q) {
			return false
		}
	}
	if f.Epic != "" && !underEpic(b.Database, b.ID) {
		return false
	}
	return true
}

const beadColumns = `b.database, b.id, b.title, b.status, b.priority, b.issue_type, b.assignee, b.labels, b.parent,
	b.ready, b.created_at, b.updated_at, b.closed_at, b.close_reason, b.estimate, b.external_ref,
	left(btrim(split_part(btrim(b.description, E' \n\r\t'), E'\n', 1), E' \r\t#*'), 200)`

func scanBead(row pgx.CollectableRow, b *Bead, more ...any) error {
	return row.Scan(append([]any{&b.Database, &b.ID, &b.Title, &b.Status, &b.Priority, &b.Type, &b.Assignee, &b.Labels, &b.Parent,
		&b.Ready, &b.CreatedAt, &b.UpdatedAt, &b.ClosedAt, &b.CloseReason, &b.Estimate, &b.ExternalRef, &b.Summary}, more...)...)
}

// setBeadDatabases is the databases a set's beads come from: those its docver.yaml
// names and those its references come from.
func (s *Service) setBeadDatabases(ctx context.Context, setID int64) ([]string, error) {
	rows, err := s.DB.Query(ctx, `select b->>'database' from doc_set, jsonb_array_elements(beads) b where id = $1
		union select distinct database from bead_ref where doc_set_id = $1 order by 1`, setID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// BeadsFor lists the beads pointing into a document (path given) or a whole set.
func (s *Service) BeadsFor(ctx context.Context, slug, p string) (*DocBeads, error) {
	return s.SetBeads(ctx, slug, BeadFilter{Path: p})
}

// SetBeads lists a set's beads, filtered: one row per reference, and one for each
// unlinked bead (linked no or any).
func (s *Service) SetBeads(ctx context.Context, slug string, f BeadFilter) (*DocBeads, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	p := f.Path
	if p != "" {
		if np, err := s.renamedTo(ctx, setID, p); err == nil {
			p = np
		}
	}
	var bs []Bead
	if f.Linked != "no" {
		rows, err := s.DB.Query(ctx, `select `+beadColumns+`, r.ref, r.path, r.section, r.heading, r.item, r.docver_sha, r.role, r.drift
			from bead_ref r join bead b on b.database = r.database and b.id = r.bead_id
			where r.doc_set_id = $1 and ($2 = '' or r.path = $2)
			order by r.path, r.section, b.status = 'closed', b.priority nulls last, b.id`, setID, p)
		if err != nil {
			return nil, err
		}
		bs, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Bead, error) {
			var b Bead
			err := scanBead(row, &b, &b.Ref, &b.Path, &b.Section, &b.Heading, &b.Item, &b.Base, &b.Role, &b.Drift)
			return b, err
		})
		if err != nil {
			return nil, err
		}
	}
	dbs, err := s.setBeadDatabases(ctx, setID)
	if err != nil {
		return nil, err
	}
	if f.Linked != "yes" && p == "" && len(dbs) > 0 {
		rows, err := s.DB.Query(ctx, `select `+beadColumns+` from bead b
			where b.database = any($1) and not exists (select 1 from bead_ref r where r.database = b.database and r.bead_id = b.id)
			order by b.status = 'closed', b.priority nulls last, b.database, b.id`, dbs)
		if err != nil {
			return nil, err
		}
		un, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Bead, error) {
			var b Bead
			err := scanBead(row, &b)
			return b, err
		})
		if err != nil {
			return nil, err
		}
		bs = append(bs, un...)
	}

	underEpic := func(string, string) bool { return true }
	if f.Epic != "" {
		parents := map[[2]string]string{}
		rows, err := s.DB.Query(ctx, `select database, id, parent from bead where parent <> ''`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var db, id, parent string
			if err := rows.Scan(&db, &id, &parent); err != nil {
				rows.Close()
				return nil, err
			}
			parents[[2]string{db, id}] = parent
		}
		rows.Close()
		underEpic = func(db, id string) bool {
			for n := 0; id != "" && n < 64; n++ {
				if strings.EqualFold(id, f.Epic) {
					return true
				}
				id = parents[[2]string{db, id}]
			}
			return false
		}
	}
	out := &DocBeads{Set: slug, Path: p, Beads: []Bead{}}
	for _, b := range bs {
		if f.match(b, underEpic) {
			out.Beads = append(out.Beads, b)
		}
	}
	if p == "" {
		out.Docs = map[string]*BeadCounts{}
		seen := map[string]bool{}
		for _, b := range out.Beads {
			k := b.Path + "\x00" + b.Database + "\x00" + b.ID
			if b.Ref == "" || seen[k] {
				continue
			}
			seen[k] = true
			c := out.Docs[b.Path]
			if c == nil {
				c = &BeadCounts{}
				out.Docs[b.Path] = c
			}
			c.Total++
			switch b.Status {
			case "closed":
				c.Closed++
			case "in_progress":
				c.InProgress++
			}
			if b.Drift != "current" && b.Status != "closed" {
				c.Drifted++
			}
		}
	}
	if err := s.fillBlocking(ctx, dbs, out.Beads); err != nil {
		return nil, err
	}
	out.Sources, err = s.beadSources(ctx)
	return out, err
}

// fillBlocking sets BlockedBy (the open beads each one waits for, through blocks) and
// Unblocks (the open beads waiting for it). A closed blocker no longer blocks, and a
// closed dependent no longer waits; a blocker docver hasn't cached counts as open.
func (s *Service) fillBlocking(ctx context.Context, dbs []string, bs []Bead) error {
	if len(bs) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, b := range bs {
		if !seen[b.Database] {
			seen[b.Database] = true
			if !slices.Contains(dbs, b.Database) {
				dbs = append(dbs, b.Database)
			}
		}
	}
	rows, err := s.DB.Query(ctx, `select e.database, e.from_id, e.to_id, coalesce(t.status, ''), coalesce(f.status, '')
		from bead_dep e
		left join bead t on t.database = e.database and t.id = e.to_id
		left join bead f on f.database = e.database and f.id = e.from_id
		where e.type = 'blocks' and e.database = any($1) order by e.to_id`, dbs)
	if err != nil {
		return err
	}
	defer rows.Close()
	blockedBy := map[[2]string][]string{}
	unblocks := map[[2]string]int{}
	for rows.Next() {
		var db, from, to, toStatus, fromStatus string
		if err := rows.Scan(&db, &from, &to, &toStatus, &fromStatus); err != nil {
			return err
		}
		if toStatus != "closed" {
			blockedBy[[2]string{db, from}] = append(blockedBy[[2]string{db, from}], to)
		}
		if fromStatus != "closed" && fromStatus != "" {
			unblocks[[2]string{db, to}]++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range bs {
		k := [2]string{bs[i].Database, bs[i].ID}
		bs[i].BlockedBy, bs[i].Unblocks = blockedBy[k], unblocks[k]
	}
	return nil
}

func (s *Service) beadSources(ctx context.Context) ([]BeadSource, error) {
	rows, err := s.DB.Query(ctx, `select database, prefix, read_at, error from bead_source order by database`)
	if err != nil {
		return nil, err
	}
	src, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (BeadSource, error) {
		var b BeadSource
		err := row.Scan(&b.Database, &b.Prefix, &b.ReadAt, &b.Error)
		b.Stale = b.Error != ""
		return b, err
	})
	if src == nil {
		src = []BeadSource{}
	}
	return src, err
}

// BeadDocs is where a bead points: for search by bead id.
func (s *Service) BeadDocs(ctx context.Context, id string) ([]Bead, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, badRequest("a bead id is needed")
	}
	rows, err := s.DB.Query(ctx, `select b.database, b.id, b.title, b.status, b.issue_type, b.ready, b.updated_at,
			r.ref, r.path, r.section, r.heading, r.role, r.drift, d.slug
		from bead b join bead_ref r on r.database = b.database and r.bead_id = b.id
		join doc_set d on d.id = r.doc_set_id
		where lower(b.id) = lower($1) order by d.slug, r.path`, id)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Bead, error) {
		var b Bead
		err := row.Scan(&b.Database, &b.ID, &b.Title, &b.Status, &b.Type, &b.Ready, &b.UpdatedAt,
			&b.Ref, &b.Path, &b.Section, &b.Heading, &b.Role, &b.Drift, &b.Set)
		return b, err
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, notFound(fmt.Sprintf("no bead %q points into a doc set", id))
	}
	return out, nil
}

// BeadRef is one of a bead's references, as the detail view shows it.
type BeadRef struct {
	Set     string `json:"set"`
	Ref     string `json:"ref"`
	Path    string `json:"path"`
	Section string `json:"section"`
	Heading string `json:"heading,omitempty"`
	Item    string `json:"item,omitempty"`
	Base    string `json:"docver_sha,omitempty"`
	Role    string `json:"role"`
	Drift   string `json:"drift"`
}

// BeadEdge is a dependency of or on a bead, with the other bead's title and status
// when docver has it.
type BeadEdge struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Title  string `json:"title,omitempty"`
	Status string `json:"status,omitempty"`
	Ready  bool   `json:"ready,omitempty"`
}

// BeadDetail is one bead: the cached fields, its references, its edges both ways,
// and from bd show its whole text, notes and comments (live; the cached text when
// Dolt can't be read).
type BeadDetail struct {
	Bead
	SpecID      string          `json:"spec_id,omitempty"`
	Description string          `json:"description,omitempty"`
	Acceptance  string          `json:"acceptance,omitempty"`
	Refs        []BeadRef       `json:"refs"`
	DependsOn   []BeadEdge      `json:"depends_on"` // this bead depends on these (blocked by, parent, discovered from, ...)
	Dependents  []BeadEdge      `json:"dependents"` // these depend on it (blocks, children, discovered here, ...)
	Notes       string          `json:"notes,omitempty"`
	Design      string          `json:"design,omitempty"`
	Comments    []beads.Comment `json:"comments"` // newest first
	Live        bool            `json:"live"`     // notes and comments were read from bd now
	LiveError   string          `json:"live_error,omitempty"`
	Source      BeadSource      `json:"source"`
}

// BeadDetail is GET /v1/beads/{database}/{id}.
func (s *Service) BeadDetail(ctx context.Context, database, id string) (*BeadDetail, error) {
	var d BeadDetail
	rows, err := s.DB.Query(ctx, `select `+beadColumns+`, b.spec_id, b.description, b.acceptance from bead b where b.database = $1 and lower(b.id) = lower($2)`, database, id)
	if err != nil {
		return nil, err
	}
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (BeadDetail, error) {
		var x BeadDetail
		err := scanBead(row, &x.Bead, &x.SpecID, &x.Description, &x.Acceptance)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	if len(got) == 0 {
		return nil, notFound(fmt.Sprintf("no bead %q in database %q", id, database))
	}
	d = got[0]
	d.Ref, d.Role, d.Drift = "", "", ""

	rrows, err := s.DB.Query(ctx, `select ds.slug, r.ref, r.path, r.section, r.heading, r.item, r.docver_sha, r.role, r.drift
		from bead_ref r join doc_set ds on ds.id = r.doc_set_id where r.database = $1 and r.bead_id = $2
		order by r.role = 'related', ds.slug, r.path, r.section`, database, d.ID)
	if err != nil {
		return nil, err
	}
	if d.Refs, err = pgx.CollectRows(rrows, pgx.RowToStructByPos[BeadRef]); err != nil {
		return nil, err
	}
	edges := func(q string) ([]BeadEdge, error) {
		rows, err := s.DB.Query(ctx, q, database, d.ID)
		if err != nil {
			return nil, err
		}
		es, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (BeadEdge, error) {
			var e BeadEdge
			var title, status *string
			var ready *bool
			err := row.Scan(&e.ID, &e.Type, &title, &status, &ready)
			if title != nil {
				e.Title, e.Status, e.Ready = *title, *status, *ready
			}
			return e, err
		})
		if es == nil {
			es = []BeadEdge{}
		}
		return es, err
	}
	if d.DependsOn, err = edges(`select e.to_id, e.type, o.title, o.status, o.ready from bead_dep e
		left join bead o on o.database = e.database and o.id = e.to_id
		where e.database = $1 and e.from_id = $2 order by e.type, e.to_id`); err != nil {
		return nil, err
	}
	if d.Dependents, err = edges(`select e.from_id, e.type, o.title, o.status, o.ready from bead_dep e
		left join bead o on o.database = e.database and o.id = e.from_id
		where e.database = $1 and e.to_id = $2 order by e.type, e.from_id`); err != nil {
		return nil, err
	}
	one := []Bead{d.Bead}
	if err := s.fillBlocking(ctx, []string{database}, one); err != nil {
		return nil, err
	}
	d.BlockedBy, d.Unblocks = one[0].BlockedBy, one[0].Unblocks
	src, err := s.beadSources(ctx)
	if err != nil {
		return nil, err
	}
	for _, x := range src {
		if x.Database == database {
			d.Source = x
		}
	}

	d.Comments = []beads.Comment{}
	if s.Beads == nil {
		d.LiveError = "beads aren't configured"
		return &d, nil
	}
	sh, err := s.Beads.Show(ctx, database, d.ID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		d.LiveError = err.Error()
		return &d, nil
	}
	d.Live = true
	d.Description, d.Acceptance, d.Notes, d.Design = sh.Description, sh.Acceptance, sh.Notes, sh.Design
	d.Comments = append(d.Comments, sh.Comments...)
	sort.SliceStable(d.Comments, func(i, j int) bool { return d.Comments[i].CreatedAt.After(d.Comments[j].CreatedAt) })
	return &d, nil
}

// BeadPrefixes is each database's issue prefix, as bd reports it: for linking bead
// ids written in documents.
func (s *Service) BeadPrefixes(ctx context.Context) ([]BeadsLink, error) {
	rows, err := s.DB.Query(ctx, `select database, prefix from bead_source where prefix <> '' order by database`)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[BeadsLink])
	if out == nil {
		out = []BeadsLink{}
	}
	return out, err
}
