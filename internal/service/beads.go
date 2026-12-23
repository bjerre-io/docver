package service

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bjerre-io/docver/internal/beads"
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
		if errors.Is(err, beads.ErrNotInitialized) {
			// Nothing to read until bd init; never initialized by docver.
			_, err := s.DB.Exec(ctx, `update bead_source set checked_at = now(), error = '' where database = $1`, database)
			return false, err
		}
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
	// The prefix only names ids in text: a failure to read it keeps the last one.
	prefix, err := s.Beads.Prefix(ctx, database)
	if err != nil {
		s.Log.Warn("beads prefix", "database", database, "err", err)
	}

	// Every bead is cached (changes/bead-boards.md, 1. Data): the boards show the
	// unlinked ones too.
	var refs []pendingRef
	for _, i := range issues {
		for _, r := range refsOf(i) {
			r.database, r.bead = database, i.ID
			refs = append(refs, r)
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
	if _, err := tx.Exec(ctx, `delete from bead_dep where database = $1`, database); err != nil {
		return false, err
	}
	have := map[string]bool{}
	for _, i := range issues {
		have[i.ID] = true
	}
	edges := 0
	for _, i := range issues {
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
		var created *time.Time
		if !i.CreatedAt.IsZero() {
			created = &i.CreatedAt
		}
		labels := i.Labels
		if labels == nil {
			labels = []string{}
		}
		if _, err := tx.Exec(ctx, `insert into bead (database, id, title, status, priority, issue_type, assignee, parent, spec_id, external_ref, ready, updated_at, seen_head,
				description, acceptance, labels, estimate, created_at, closed_at, close_reason)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)`,
			database, i.ID, i.Title, i.Status, prio, typ, i.Assignee, i.Parent, i.SpecID, i.ExternalRef, ready[i.ID], updated, head,
			clip(i.Description, beadTextMax), clip(i.Acceptance, beadTextMax), labels, i.Estimate, created, i.ClosedAt, i.CloseReason); err != nil {
			return false, err
		}
		for _, d := range i.Dependencies {
			if d.DependsOnID == "" || d.Type == "" {
				continue
			}
			if _, err := tx.Exec(ctx, `insert into bead_dep (database, from_id, to_id, type) values ($1, $2, $3, $4) on conflict do nothing`,
				database, i.ID, d.DependsOnID, d.Type); err != nil {
				return false, err
			}
			edges++
		}
		// bd gives the parent as a field too; keep it as an edge when the list didn't.
		if i.Parent != "" && have[i.Parent] {
			if _, err := tx.Exec(ctx, `insert into bead_dep (database, from_id, to_id, type) values ($1, $2, $3, 'parent-child') on conflict do nothing`,
				database, i.ID, i.Parent); err != nil {
				return false, err
			}
		}
	}
	if _, err := tx.Exec(ctx, `update bead_source set head = $2, read_at = now(), checked_at = now(), error = '',
			prefix = case when $3 = '' then prefix else $3 end where database = $1`, database, head, prefix); err != nil {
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
	if head != last {
		// The sets showing this database (changes/live-updates.md, 1): their boards reload.
		s.recordBeadsEvent(ctx, database, head)
	}
	s.Log.Info("beads read", "database", database, "head", head, "beads", len(issues), "edges", edges, "refs", len(refs))
	return true, nil
}

// beadTextMax is how much of a bead's description and acceptance is cached; the
// detail view has the whole text from bd show.
const beadTextMax = 4096

// clip cuts s to at most n bytes, on a character boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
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
