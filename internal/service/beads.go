package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bjerre-io/docver/internal/beads"
	"github.com/jackc/pgx/v5"
)

// Beads (bd) that point into doc sets, cached from the fleet's Dolt server
// (changes/beads-integration.md, How docver reads beads). A bead points at a document
// with spec_id (role spec), docver_item or docver_comment in its metadata (source, on
// the spec's reference) and docver_refs (related).

// PollBeads checks each database's head every interval and rereads it when it moved.
func (s *Service) PollBeads(ctx context.Context, every time.Duration) {
	if s.Beads == nil {
		return
	}
	if v, err := s.Beads.Version(ctx); err != nil {
		s.Log.Error("bd", "err", err)
	} else {
		s.Log.Info("beads", "bd", v, "databases", s.Beads.Databases())
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		for _, db := range s.beadDatabases(ctx) {
			if _, err := s.SyncBeads(ctx, db, false); err != nil && ctx.Err() == nil {
				s.Log.Warn("beads sync", "database", db, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SyncBeads rereads a database's beads when its head moved (or always, with force),
// replaces its cache and recomputes drift. It reports whether it read.
func (s *Service) SyncBeads(ctx context.Context, database string, force bool) (bool, error) {
	if _, err := s.DB.Exec(ctx, `insert into bead_source (database) values ($1) on conflict do nothing`, database); err != nil {
		return false, err
	}
	var last string
	if err := s.DB.QueryRow(ctx, `select head from bead_source where database = $1`, database).Scan(&last); err != nil {
		return false, err
	}
	fail := func(err error) (bool, error) {
		s.DB.Exec(context.WithoutCancel(ctx), `update bead_source set checked_at = now(), error = $2 where database = $1`, database, err.Error())
		return false, err
	}
	if err := s.Beads.Prepare(ctx, database); err != nil {
		return fail(err)
	}
	head, err := s.Beads.Head(ctx, database)
	if err != nil {
		return fail(err)
	}
	if head == last && !force {
		_, err := s.DB.Exec(ctx, `update bead_source set checked_at = now(), error = '' where database = $1`, database)
		return false, err
	}
	issues, err := s.Beads.List(ctx, database)
	if err != nil {
		return fail(err)
	}
	ready, err := s.Beads.Ready(ctx, database)
	if err != nil {
		return fail(err)
	}

	// The beads docver shows: those with a docver reference, their parents (epics
	// group them) and the beads discovered from them.
	byID := map[string]beads.Issue{}
	for _, i := range issues {
		byID[i.ID] = i
	}
	keep := map[string]bool{}
	for _, i := range issues {
		if len(refsOf(i)) > 0 {
			keep[i.ID] = true
			for p := i.Parent; p != "" && !keep[p]; p = byID[p].Parent {
				keep[p] = true
			}
		}
	}
	for _, i := range issues {
		for _, d := range i.Dependencies {
			if d.Type == "discovered-from" && keep[d.DependsOnID] {
				keep[i.ID] = true
			}
		}
	}

	var refs []pendingRef
	for _, i := range issues {
		if keep[i.ID] {
			for _, r := range refsOf(i) {
				r.database, r.bead = database, i.ID
				refs = append(refs, r)
			}
		}
	}
	// References: resolved against the set now (renames and re-anchored headings
	// applied), with their drift; before the transaction, since it asks Forgejo. A
	// reference into a set docver doesn't have is skipped.
	for k := range refs {
		r := &refs[k]
		id, err := s.setID(ctx, r.ref.Set)
		if err != nil {
			var p *Problem
			if errors.As(err, &p) && p.Status == 404 {
				continue
			}
			return false, err
		}
		r.setID, r.drift = id, s.driftOf(ctx, r.raw, r.item, r.base)
	}

	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `delete from bead where database = $1`, database); err != nil {
		return false, err
	}
	for _, i := range issues {
		if !keep[i.ID] {
			continue
		}
		updated := i.UpdatedAt
		if updated.IsZero() {
			updated = time.Now()
		}
		var prio *int16
		if i.Priority != nil {
			p := int16(*i.Priority)
			prio = &p
		}
		typ := i.IssueType
		if typ == "" {
			typ = "task"
		}
		if _, err := tx.Exec(ctx, `insert into bead (database, id, title, status, priority, issue_type, assignee, parent, spec_id, external_ref, ready, updated_at, seen_head)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
			database, i.ID, i.Title, i.Status, prio, typ, i.Assignee, i.Parent, i.SpecID, i.ExternalRef, ready[i.ID], updated, head); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, `update bead_source set head = $2, read_at = now(), checked_at = now(), error = '' where database = $1`, database, head); err != nil {
		return false, err
	}
	for _, r := range refs {
		if r.setID == 0 {
			continue
		}
		if _, err := tx.Exec(ctx, `insert into bead_ref (database, bead_id, doc_set_id, ref, path, section, heading, rev, item, docver_sha, role, drift)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) on conflict do nothing`,
			r.database, r.bead, r.setID, r.raw, r.drift.path, r.drift.section, r.drift.heading, r.ref.Rev, r.item, r.base, r.role, r.drift.drift); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	s.Log.Info("beads read", "database", database, "head", head, "beads", len(keep), "refs", len(refs))
	return true, nil
}

type pendingRef struct {
	database, bead string
	ref            DocRef
	raw            string
	role           string
	item, base     string
	setID          int64
	drift          drift
}

// refsOf is a bead's docver references, each with its role.
func refsOf(i beads.Issue) []pendingRef {
	m := i.Meta()
	var out []pendingRef
	add := func(raw, role string) {
		r, err := ParseRef(strings.TrimSpace(raw))
		if err != nil {
			return
		}
		out = append(out, pendingRef{ref: r, raw: raw, role: role, item: m.Item, base: m.SHA})
	}
	if strings.HasPrefix(i.SpecID, "docver:") {
		role := "spec"
		if m.Item != "" || m.Comment != "" {
			role = "source"
		}
		add(i.SpecID, role)
	}
	for _, r := range m.Refs {
		add(r, "related")
	}
	return out
}

type drift struct {
	path, section, heading, drift string
}

// driftOf resolves a reference and says how its target moved on since the bead's base
// (changes/beads-integration.md, 8): current, behind, moved, changed or orphaned.
func (s *Service) driftOf(ctx context.Context, ref, item, base string) drift {
	r, _ := ParseRef(ref)
	out := drift{path: r.Path, section: r.Section, drift: "current"}
	res, err := s.ResolveDocRef(ctx, ref, base)
	if err != nil {
		var p *Problem
		if errors.As(err, &p) && p.Status == 404 {
			out.drift = "orphaned"
		} else {
			s.Log.Warn("bead reference", "ref", ref, "err", err)
		}
		return out
	}
	out.path, out.section, out.heading = res.Path, res.Section, res.Heading
	if r.Section != "" && !res.SectionFound {
		out.section = r.Section
		out.drift = "orphaned"
		return out
	}
	if item != "" {
		switch s.itemState(ctx, res, item, base) {
		case "removed":
			out.drift = "orphaned"
			return out
		case "edited":
			out.drift = "changed"
			return out
		case "kept":
			// The item is unchanged: the rest of its section changing only puts it behind.
			if res.ChangedSince != nil && *res.ChangedSince {
				out.drift = "behind"
				return out
			}
		}
	} else if res.ChangedSince != nil && *res.ChangedSince {
		out.drift = "changed"
		return out
	}
	if res.MovedFrom != nil {
		out.drift = "moved"
		return out
	}
	if base != "" && r.Rev == "" && !strings.HasPrefix(res.Commit, base) {
		if s.docChanged(ctx, r.Set, res.Path, base, res.Commit) {
			out.drift = "behind"
		}
	}
	return out
}

// itemState finds the bead's item in its section now: kept, edited or removed
// ("" when it can't tell).
func (s *Service) itemState(ctx context.Context, res *Resolved, item, base string) string {
	f, err := s.FJ.File(ctx, s.Cfg.Org, res.Set, res.Path, res.Commit)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(f.Content, "\r\n", "\n"), "\n")
	var sec *Section
	if res.Section != "" {
		if sec, lines = findSection(f.Content, res.Section); sec == nil {
			return ""
		}
	}
	head := itemsOf(sec, lines, res.Section == "")
	best, bestText := 0.0, ""
	for _, it := range head {
		if sm := similarity(item, it.Text); sm > best {
			best, bestText = sm, it.Text
		}
	}
	switch {
	case best >= 0.999 || strings.EqualFold(strings.TrimSpace(bestText), strings.TrimSpace(item)):
		return "kept"
	case best >= 0.6:
		return "edited"
	default:
		return "removed"
	}
}

// docChanged says whether a document differs between two commits.
func (s *Service) docChanged(ctx context.Context, set, p, base, head string) bool {
	setID, err := s.setID(ctx, set)
	if err != nil {
		return true
	}
	bf, ok, err := s.fileAt(ctx, setID, set, p, base)
	if err != nil || !ok {
		return true
	}
	hf, err := s.FJ.File(ctx, s.Cfg.Org, set, p, head)
	if err != nil {
		return true
	}
	return bf.SHA != hf.SHA
}

// refreshDrift recomputes the drift of every reference into a set, after its main moved.
func (s *Service) refreshDrift(ctx context.Context, setID int64) error {
	rows, err := s.DB.Query(ctx, `select database, bead_id, ref, role, item, docver_sha from bead_ref where doc_set_id = $1`, setID)
	if err != nil {
		return err
	}
	type key struct{ database, bead, ref, role, item, base string }
	var ks []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.database, &k.bead, &k.ref, &k.role, &k.item, &k.base); err != nil {
			return err
		}
		ks = append(ks, k)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, k := range ks {
		d := s.driftOf(ctx, k.ref, k.item, k.base)
		if _, err := s.DB.Exec(ctx, `update bead_ref set path = $6, section = $7, heading = $8, drift = $9, checked_at = now()
			where database = $1 and bead_id = $2 and doc_set_id = $3 and ref = $4 and role = $5`,
			k.database, k.bead, setID, k.ref, k.role, d.path, d.section, d.heading, d.drift); err != nil {
			return err
		}
	}
	return nil
}

// Bead is a cached bead with one of its references.
type Bead struct {
	Database    string    `json:"database"`
	Set         string    `json:"set,omitempty"` // in BeadDocs
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Status      string    `json:"status"`
	Priority    *int16    `json:"priority,omitempty"`
	Type        string    `json:"issue_type"`
	Assignee    string    `json:"assignee,omitempty"`
	Parent      string    `json:"parent,omitempty"`
	Ready       bool      `json:"ready"`
	UpdatedAt   time.Time `json:"updated_at"`
	Ref         string    `json:"ref"`
	Path        string    `json:"path"`
	Section     string    `json:"section"` // the slug now; "" = the whole document
	Heading     string    `json:"heading,omitempty"`
	Item        string    `json:"item,omitempty"`
	Base        string    `json:"docver_sha,omitempty"`
	Role        string    `json:"role"`
	Drift       string    `json:"drift"`
	ExternalRef string    `json:"external_ref,omitempty"`
}

// BeadSource is how fresh a database's cache is.
type BeadSource struct {
	Database string     `json:"database"`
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

// BeadsFor lists the beads pointing into a document (path given) or a whole set.
func (s *Service) BeadsFor(ctx context.Context, slug, p string) (*DocBeads, error) {
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	if p != "" {
		if np, err := s.renamedTo(ctx, setID, p); err == nil {
			p = np
		}
	}
	rows, err := s.DB.Query(ctx, `select b.database, b.id, b.title, b.status, b.priority, b.issue_type, b.assignee, b.parent,
			b.ready, b.updated_at, r.ref, r.path, r.section, r.heading, r.item, r.docver_sha, r.role, r.drift, b.external_ref
		from bead_ref r join bead b on b.database = r.database and b.id = r.bead_id
		where r.doc_set_id = $1 and ($2 = '' or r.path = $2)
		order by r.path, r.section, b.status = 'closed', b.priority nulls last, b.id`, setID, p)
	if err != nil {
		return nil, err
	}
	out := &DocBeads{Set: slug, Path: p, Beads: []Bead{}}
	bs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Bead, error) {
		var b Bead
		err := row.Scan(&b.Database, &b.ID, &b.Title, &b.Status, &b.Priority, &b.Type, &b.Assignee, &b.Parent,
			&b.Ready, &b.UpdatedAt, &b.Ref, &b.Path, &b.Section, &b.Heading, &b.Item, &b.Base, &b.Role, &b.Drift, &b.ExternalRef)
		return b, err
	})
	if err != nil {
		return nil, err
	}
	out.Beads = append(out.Beads, bs...)
	if p == "" {
		out.Docs = map[string]*BeadCounts{}
		seen := map[string]bool{}
		for _, b := range bs {
			k := b.Path + "\x00" + b.Database + "\x00" + b.ID
			if seen[k] {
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
	srows, err := s.DB.Query(ctx, `select database, read_at, error from bead_source order by database`)
	if err != nil {
		return nil, err
	}
	out.Sources, err = pgx.CollectRows(srows, func(row pgx.CollectableRow) (BeadSource, error) {
		var b BeadSource
		err := row.Scan(&b.Database, &b.ReadAt, &b.Error)
		b.Stale = b.Error != ""
		return b, err
	})
	if out.Sources == nil {
		out.Sources = []BeadSource{}
	}
	return out, err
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
