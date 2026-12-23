package service

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// The dependency graph of a document's or a set's beads (docver
// changes/bead-boards.md, 5. The document board): one node per bead with its
// references in the set, the edges between them from bead_dep, and, faded at the
// edge, the beads outside the filter that a node is blocked by. Layout is the
// browser's.

// GraphNode is one bead. Its Ref, Path, Section, ... are its first reference's;
// Refs has them all.
type GraphNode struct {
	Bead
	Refs    []BeadRef `json:"refs"`
	Outside bool      `json:"outside,omitempty"` // not in the filter: a node depends on it
}

// GraphEdge is a dependency: From depends on To (for blocks: To blocks From).
type GraphEdge struct {
	Database string `json:"database"`
	From     string `json:"from"`
	To       string `json:"to"`
	Type     string `json:"type"`
}

type BeadGraph struct {
	Set     string       `json:"set"`
	Path    string       `json:"path,omitempty"`
	Nodes   []GraphNode  `json:"nodes"`
	Edges   []GraphEdge  `json:"edges"`
	Sources []BeadSource `json:"sources"`
}

type beadKey struct{ db, id string }

// SetBeadGraph is GET /v1/sets/{set}/beads/graph: the beads SetBeads gives for the
// filter, as a graph.
func (s *Service) SetBeadGraph(ctx context.Context, slug string, f BeadFilter) (*BeadGraph, error) {
	d, err := s.SetBeads(ctx, slug, f)
	if err != nil {
		return nil, err
	}
	g := &BeadGraph{Set: slug, Path: d.Path, Nodes: []GraphNode{}, Edges: []GraphEdge{}, Sources: d.Sources}
	at := map[beadKey]int{}
	ref := func(b Bead) BeadRef {
		return BeadRef{Set: slug, Ref: b.Ref, Path: b.Path, Section: b.Section, Heading: b.Heading, Item: b.Item, Base: b.Base, Role: b.Role, Drift: b.Drift}
	}
	for _, b := range d.Beads {
		k := beadKey{b.Database, b.ID}
		i, ok := at[k]
		if !ok {
			at[k] = len(g.Nodes)
			g.Nodes = append(g.Nodes, GraphNode{Bead: b, Refs: []BeadRef{}})
			i = len(g.Nodes) - 1
		}
		if b.Ref != "" {
			g.Nodes[i].Refs = append(g.Nodes[i].Refs, ref(b))
		}
	}
	if len(g.Nodes) == 0 {
		return g, nil
	}
	dbs, ids := make([]string, 0, len(g.Nodes)), make([]string, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		dbs, ids = append(dbs, n.Database), append(ids, n.ID)
	}
	rows, err := s.DB.Query(ctx, `select distinct e.database, e.from_id, e.to_id, e.type
		from bead_dep e join unnest($1::text[], $2::text[]) as n(db, id)
		  on e.database = n.db and (e.from_id = n.id or e.to_id = n.id)
		order by e.database, e.from_id, e.to_id, e.type`, dbs, ids)
	if err != nil {
		return nil, err
	}
	edges, err := pgx.CollectRows(rows, pgx.RowToStructByPos[GraphEdge])
	if err != nil {
		return nil, err
	}
	// Keep edges between nodes; bring in what a node is blocked by.
	var outDBs, outIDs []string
	wanted := map[beadKey]bool{}
	for _, e := range edges {
		_, from := at[beadKey{e.Database, e.From}]
		_, to := at[beadKey{e.Database, e.To}]
		switch {
		case from && to:
			g.Edges = append(g.Edges, e)
		case from && e.Type == "blocks":
			k := beadKey{e.Database, e.To}
			if !wanted[k] {
				wanted[k] = true
				outDBs, outIDs = append(outDBs, e.Database), append(outIDs, e.To)
			}
			g.Edges = append(g.Edges, e)
		}
	}
	if len(outIDs) == 0 {
		return g, nil
	}
	rows, err = s.DB.Query(ctx, `select `+beadColumns+` from bead b join unnest($1::text[], $2::text[]) as n(db, id)
		on b.database = n.db and b.id = n.id order by b.database, b.id`, outDBs, outIDs)
	if err != nil {
		return nil, err
	}
	outs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Bead, error) {
		var b Bead
		err := scanBead(row, &b)
		return b, err
	})
	if err != nil {
		return nil, err
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	for _, b := range outs {
		n := GraphNode{Bead: b, Refs: []BeadRef{}, Outside: true}
		rrows, err := s.DB.Query(ctx, `select $3::text, r.ref, r.path, r.section, r.heading, r.item, r.docver_sha, r.role, r.drift
			from bead_ref r where r.database = $1 and r.bead_id = $2 and r.doc_set_id = $4
			order by r.role = 'related', r.path, r.section`, b.Database, b.ID, slug, setID)
		if err != nil {
			return nil, err
		}
		if n.Refs, err = pgx.CollectRows(rrows, pgx.RowToStructByPos[BeadRef]); err != nil {
			return nil, err
		}
		if len(n.Refs) > 0 {
			r := n.Refs[0]
			n.Ref, n.Path, n.Section, n.Heading, n.Item, n.Base, n.Role, n.Drift = r.Ref, r.Path, r.Section, r.Heading, r.Item, r.Base, r.Role, r.Drift
		}
		at[beadKey{b.Database, b.ID}] = len(g.Nodes)
		g.Nodes = append(g.Nodes, n)
	}
	// An edge to a bead docver doesn't have (another database, deleted) is dropped.
	kept := g.Edges[:0]
	for _, e := range g.Edges {
		if _, ok := at[beadKey{e.Database, e.To}]; ok {
			kept = append(kept, e)
		}
	}
	g.Edges = kept
	return g, nil
}
