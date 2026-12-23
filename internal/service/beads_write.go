package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/bjerre-io/docver/internal/auth"
	"github.com/bjerre-io/docver/internal/beads"
)

// The bead gateway (changes/beads-integration.md, 6. Beads from documents, From
// docver itself): a thin layer over bd for callers that can't reach the Dolt server
// (cloud agents, docver-web). Reads need docs; writes need docs-write and run as the
// Dolt user docver with --actor <Forgejo username>. Arguments map to bd flags one to
// one and the output is bd's JSON. After a write the database is reread at once, so
// the cache shows it without waiting for the next poll.

// gatewayDB checks that docver works with the database: one a set's docver.yaml
// names (or the configuration lists) and that is on the server.
func (s *Service) gatewayDB(ctx context.Context, database string) error {
	if s.Beads == nil {
		return problem(503, "Beads aren't configured", "this docver has no beads server")
	}
	if !slices.Contains(s.beadDatabases(ctx), database) {
		return notFound(fmt.Sprintf("no beads database %q (a set's docver.yaml names the databases docver works with)", database))
	}
	return nil
}

func checkBeadID(id string) error {
	if !beads.ValidID(id) {
		return badRequest(fmt.Sprintf("bead id %q: letters, digits, '.', '_' and '-', starting with a letter or digit", id))
	}
	return nil
}

// bdFailed turns bd's refusal (unknown bead, claimed by someone else, a cycle) into
// a 409 the caller can read; bd's own message says why.
func bdFailed(err error) error {
	return problem(409, "bd refused", err.Error(), "gate", "bd")
}

// afterWrite rereads the database so the cache has the write.
func (s *Service) afterWrite(ctx context.Context, database string) {
	if _, err := s.SyncBeads(context.WithoutCancel(ctx), database, true); err != nil {
		s.Log.Warn("beads sync after a write", "database", database, "err", err)
	}
}

// ReadyBeads is `bd ready` on each database of a set, as bd gives it.
type ReadyBeads struct {
	Set       string                     `json:"set"`
	Databases map[string]json.RawMessage `json:"databases"` // bd ready --json per database
	Errors    map[string]string          `json:"errors,omitempty"`
}

// BeadsReady is GET /v1/sets/{set}/beads/ready: the ready work of the set's databases.
func (s *Service) BeadsReady(ctx context.Context, slug string) (*ReadyBeads, error) {
	if s.Beads == nil {
		return nil, problem(503, "Beads aren't configured", "this docver has no beads server")
	}
	id, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	dbs, err := s.setBeadDatabases(ctx, id)
	if err != nil {
		return nil, err
	}
	out := &ReadyBeads{Set: slug, Databases: map[string]json.RawMessage{}}
	for _, db := range dbs {
		if s.gatewayDB(ctx, db) != nil {
			continue
		}
		b, err := s.Beads.ReadJSON(ctx, db, "ready", "--limit=0")
		if err != nil {
			if out.Errors == nil {
				out.Errors = map[string]string{}
			}
			out.Errors[db] = err.Error()
			continue
		}
		out.Databases[db] = b
	}
	return out, nil
}

// BeadShow is `bd show` of one bead, as bd gives it (with its comments).
func (s *Service) BeadShow(ctx context.Context, database, id string) (json.RawMessage, error) {
	if err := s.gatewayDB(ctx, database); err != nil {
		return nil, err
	}
	if err := checkBeadID(id); err != nil {
		return nil, err
	}
	b, err := s.Beads.ReadJSON(ctx, database, "show", id, "--include-comments=true")
	if err != nil {
		return nil, bdFailed(err)
	}
	return b, nil
}

// BeadHistory is GET /v1/beads/{database}/{id}/history: bd's audit events for the
// bead (created, claimed, status, priority, assignee, dependencies, closed), newest
// first, as bd gives them; docver keeps no copy (changes/board-v2.md 4, Timeline).
func (s *Service) BeadHistory(ctx context.Context, database, id string) (json.RawMessage, error) {
	if err := s.gatewayDB(ctx, database); err != nil {
		return nil, err
	}
	if err := checkBeadID(id); err != nil {
		return nil, err
	}
	b, err := s.Beads.ReadJSON(ctx, database, "history", id, "--events")
	if err != nil {
		return nil, bdFailed(err)
	}
	return b, nil
}

// write runs bd as the caller after the checks every write shares.
func (s *Service) beadWrite(ctx context.Context, who *auth.Who, database string, args ...string) (json.RawMessage, error) {
	if err := s.gatewayDB(ctx, database); err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	out, err := s.Beads.Write(ctx, database, user, args...)
	if err != nil {
		return nil, bdFailed(err)
	}
	s.afterWrite(ctx, database)
	return out, nil
}

// BeadClaim is `bd update <id> --claim`: assigned to the caller and in progress.
func (s *Service) BeadClaim(ctx context.Context, who *auth.Who, database, id string) (json.RawMessage, error) {
	if err := checkBeadID(id); err != nil {
		return nil, err
	}
	return s.beadWrite(ctx, who, database, "update", id, "--claim")
}

// BeadClose is `bd close <id> --reason …`.
func (s *Service) BeadClose(ctx context.Context, who *auth.Who, database, id, reason string) (json.RawMessage, error) {
	if err := checkBeadID(id); err != nil {
		return nil, err
	}
	if strings.TrimSpace(reason) == "" {
		return nil, badRequest("closing a bead needs a reason")
	}
	return s.beadWrite(ctx, who, database, "close", id, "--reason="+reason)
}

// BeadDepArg is one dependency edge: the bead depends on ID (type blocks unless said).
type BeadDepArg struct {
	ID   string `json:"id"`
	Type string `json:"type,omitempty"`
}

// The edge types the gateway makes; parent-child goes through parent.
var depTypes = []string{"blocks", "related", "discovered-from", "tracks", "supersedes", "relates-to", "caused-by", "validates"}

func (d *BeadDepArg) check() error {
	if err := checkBeadID(d.ID); err != nil {
		return err
	}
	if d.Type == "" {
		d.Type = "blocks"
	}
	if !slices.Contains(depTypes, d.Type) {
		return badRequest(fmt.Sprintf("dependency type %q: one of %s", d.Type, strings.Join(depTypes, ", ")))
	}
	return nil
}

// BeadNew is a bead to create. A spec_id is checked against docver, and its base
// (docver_sha) filled in from the set's main when not given.
type BeadNew struct {
	Title       string       `json:"title"`
	Description string       `json:"description,omitempty"`
	Type        string       `json:"type,omitempty"`     // task (default), bug, feature, epic, chore
	Priority    *int         `json:"priority,omitempty"` // 0–4, default 2
	Assignee    string       `json:"assignee,omitempty"`
	Labels      []string     `json:"labels,omitempty"`
	Parent      string       `json:"parent,omitempty"`
	Acceptance  string       `json:"acceptance,omitempty"`
	SpecID      string       `json:"spec_id,omitempty"`        // docver:<set>/<path>[#<section>]
	DocverSHA   string       `json:"docver_sha,omitempty"`     // the base; default the set's main
	Item        string       `json:"docver_item,omitempty"`    // the item it was made from (≤200 characters)
	Comment     string       `json:"docver_comment,omitempty"` // a comment thread it came from
	Refs        []string     `json:"docver_refs,omitempty"`    // further references
	Deps        []BeadDepArg `json:"deps,omitempty"`           // what it depends on
}

var beadTypes = []string{"task", "bug", "feature", "epic", "chore", "decision", "spike", "story", "milestone"}

func checkPriority(p *int) error {
	if p != nil && (*p < 0 || *p > 4) {
		return badRequest("priority: 0 (highest) to 4")
	}
	return nil
}

func checkLabels(ls []string) error {
	for _, l := range ls {
		if l == "" || strings.ContainsAny(l, ",\n") {
			return badRequest(fmt.Sprintf("label %q: not empty, no commas", l))
		}
	}
	return nil
}

// specBase checks a reference and returns the commit of its rev (the base to record).
func (s *Service) specBase(ctx context.Context, ref string) (string, error) {
	pr, err := ParseRef(ref)
	if err != nil {
		return "", err
	}
	r, err := s.ResolveDocRef(ctx, ref, "")
	if err != nil {
		return "", err
	}
	if pr.Section != "" && !r.SectionFound {
		return "", badRequest(fmt.Sprintf("%s: no such section", ref))
	}
	return r.Commit, nil
}

// BeadCreate is `bd create` with the docver fields filled in.
func (s *Service) BeadCreate(ctx context.Context, who *auth.Who, database string, n BeadNew) (json.RawMessage, error) {
	n.Title = strings.TrimSpace(n.Title)
	if n.Title == "" || strings.Contains(n.Title, "\n") {
		return nil, badRequest("a bead needs a title, on one line")
	}
	if n.Type == "" {
		n.Type = "task"
	}
	if !slices.Contains(beadTypes, n.Type) {
		return nil, badRequest(fmt.Sprintf("type %q: one of %s", n.Type, strings.Join(beadTypes, ", ")))
	}
	if err := checkPriority(n.Priority); err != nil {
		return nil, err
	}
	if err := checkLabels(n.Labels); err != nil {
		return nil, err
	}
	if n.Parent != "" {
		if err := checkBeadID(n.Parent); err != nil {
			return nil, err
		}
	}
	for i := range n.Deps {
		if err := n.Deps[i].check(); err != nil {
			return nil, err
		}
	}
	if len([]rune(n.Item)) > 200 {
		n.Item = string([]rune(n.Item)[:200])
	}
	meta := map[string]any{}
	if n.SpecID != "" {
		base, err := s.specBase(ctx, n.SpecID)
		if err != nil {
			return nil, err
		}
		if n.DocverSHA == "" {
			n.DocverSHA = base
		}
	}
	for _, r := range n.Refs {
		if _, err := s.specBase(ctx, r); err != nil {
			return nil, err
		}
	}
	for k, v := range map[string]string{"docver_sha": n.DocverSHA, "docver_item": n.Item, "docver_comment": n.Comment} {
		if v != "" {
			meta[k] = v
		}
	}
	if len(n.Refs) > 0 {
		meta["docver_refs"] = n.Refs
	}
	if err := s.gatewayDB(ctx, database); err != nil {
		return nil, err
	}

	args := []string{"create", "--title=" + n.Title, "--type=" + n.Type}
	if n.Description != "" {
		args = append(args, "--description="+n.Description)
	}
	if n.Priority != nil {
		args = append(args, "--priority="+strconv.Itoa(*n.Priority))
	}
	if n.Assignee != "" {
		args = append(args, "--assignee="+n.Assignee)
	}
	if len(n.Labels) > 0 {
		args = append(args, "--labels="+strings.Join(n.Labels, ","))
	}
	if n.Parent != "" {
		args = append(args, "--parent="+n.Parent)
	}
	if n.Acceptance != "" {
		args = append(args, "--acceptance="+n.Acceptance)
	}
	if n.SpecID != "" {
		args = append(args, "--spec-id="+n.SpecID)
	}
	if len(meta) > 0 {
		b, _ := json.Marshal(meta)
		args = append(args, "--metadata="+string(b))
	}
	if len(n.Deps) > 0 {
		ds := make([]string, len(n.Deps))
		for i, d := range n.Deps {
			ds[i] = d.Type + ":" + d.ID
		}
		args = append(args, "--deps="+strings.Join(ds, ","))
	}
	return s.beadWrite(ctx, who, database, args...)
}

// BeadChange is what `bd update` changes; nil or empty leaves a field alone.
type BeadChange struct {
	Title        *string        `json:"title,omitempty"`
	Description  *string        `json:"description,omitempty"`
	Status       *string        `json:"status,omitempty"` // open, in_progress, blocked, deferred; closing is close
	Priority     *int           `json:"priority,omitempty"`
	Assignee     *string        `json:"assignee,omitempty"` // "" unassigns
	Acceptance   *string        `json:"acceptance,omitempty"`
	Notes        string         `json:"append_notes,omitempty"` // appended to the notes
	AddLabels    []string       `json:"add_labels,omitempty"`
	RemoveLabels []string       `json:"remove_labels,omitempty"`
	SpecID       *string        `json:"spec_id,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`    // keys set; a null value removes the key
	AddDeps      []BeadDepArg   `json:"add_deps,omitempty"`    // new edges: the bead depends on these
	RemoveDeps   []string       `json:"remove_deps,omitempty"` // ids it no longer depends on
}

var openStatuses = []string{"open", "in_progress", "blocked", "deferred"}

// BeadUpdate is `bd update` (and `bd dep add`/`remove` for edges), then `bd show`.
func (s *Service) BeadUpdate(ctx context.Context, who *auth.Who, database, id string, c BeadChange) (json.RawMessage, error) {
	if err := checkBeadID(id); err != nil {
		return nil, err
	}
	if err := s.gatewayDB(ctx, database); err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	var args []string
	if c.Title != nil {
		t := strings.TrimSpace(*c.Title)
		if t == "" || strings.Contains(t, "\n") {
			return nil, badRequest("a bead needs a title, on one line")
		}
		args = append(args, "--title="+t)
	}
	if c.Description != nil {
		args = append(args, "--description="+*c.Description)
	}
	if c.Status != nil {
		if !slices.Contains(openStatuses, *c.Status) {
			return nil, badRequest(fmt.Sprintf("status %q: one of %s (close a bead with close, which needs a reason)", *c.Status, strings.Join(openStatuses, ", ")))
		}
		args = append(args, "--status="+*c.Status)
	}
	if err := checkPriority(c.Priority); err != nil {
		return nil, err
	}
	if c.Priority != nil {
		args = append(args, "--priority="+strconv.Itoa(*c.Priority))
	}
	if c.Assignee != nil {
		args = append(args, "--assignee="+*c.Assignee)
	}
	if c.Acceptance != nil {
		args = append(args, "--acceptance="+*c.Acceptance)
	}
	if c.Notes != "" {
		args = append(args, "--append-notes="+c.Notes)
	}
	if err := checkLabels(append(slices.Clone(c.AddLabels), c.RemoveLabels...)); err != nil {
		return nil, err
	}
	for _, l := range c.AddLabels {
		args = append(args, "--add-label="+l)
	}
	for _, l := range c.RemoveLabels {
		args = append(args, "--remove-label="+l)
	}
	if c.SpecID != nil {
		if *c.SpecID != "" {
			if _, err := s.specBase(ctx, *c.SpecID); err != nil {
				return nil, err
			}
		}
		args = append(args, "--spec-id="+*c.SpecID)
	}
	if len(c.Metadata) > 0 {
		// Merged into the bead's metadata: bd replaces it whole.
		cur, err := s.Beads.ReadJSON(ctx, database, "show", id)
		if err != nil {
			return nil, bdFailed(err)
		}
		var shown []struct {
			Metadata map[string]any `json:"metadata"`
		}
		if err := json.Unmarshal(cur, &shown); err != nil || len(shown) == 0 {
			return nil, fmt.Errorf("bd show: unexpected output: %v", err)
		}
		m := shown[0].Metadata
		if m == nil {
			m = map[string]any{}
		}
		for k, v := range c.Metadata {
			if v == nil {
				delete(m, k)
			} else {
				m[k] = v
			}
		}
		b, _ := json.Marshal(m)
		args = append(args, "--metadata="+string(b))
	}
	for i := range c.AddDeps {
		if err := c.AddDeps[i].check(); err != nil {
			return nil, err
		}
	}
	for _, d := range c.RemoveDeps {
		if err := checkBeadID(d); err != nil {
			return nil, err
		}
	}
	if len(args) == 0 && len(c.AddDeps) == 0 && len(c.RemoveDeps) == 0 {
		return nil, badRequest("nothing to change")
	}

	wrote := false
	defer func() {
		if wrote {
			s.afterWrite(ctx, database)
		}
	}()
	if len(args) > 0 {
		if _, err := s.Beads.Write(ctx, database, user, append([]string{"update", id}, args...)...); err != nil {
			return nil, bdFailed(err)
		}
		wrote = true
	}
	for _, d := range c.AddDeps {
		if _, err := s.Beads.Write(ctx, database, user, "dep", "add", id, d.ID, "--type="+d.Type); err != nil {
			return nil, bdFailed(err)
		}
		wrote = true
	}
	for _, d := range c.RemoveDeps {
		if _, err := s.Beads.Write(ctx, database, user, "dep", "remove", id, d); err != nil {
			return nil, bdFailed(err)
		}
		wrote = true
	}
	out, err := s.Beads.ReadJSON(ctx, database, "show", id)
	if err != nil {
		return nil, bdFailed(err)
	}
	return out, nil
}
