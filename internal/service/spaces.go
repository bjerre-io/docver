package service

import (
	"context"
	"path"
	"sort"
	"strings"

	"github.com/bjerre-io/docver/internal/auth"
)

// Spaces: every project set has four, each a top-level folder, in this order. A
// document's role in the lifecycle is the space it sits in; doc_type is a subtype
// inside it (requirements, design, ... in spec/).
//
//	spec/      the definitive description of the software, curated
//	research/  explorations, spikes, comparisons; never authoritative
//	changes/   one document per change: how to carry out that change
//	qa/        how to test the product: procedures, what they cover, runs
var Spaces = []string{"spec", "research", "changes", "qa"}

// spaceOf is the space a path is in, or "".
func spaceOf(p string) string {
	top, _, ok := strings.Cut(p, "/")
	if !ok {
		return ""
	}
	for _, s := range Spaces {
		if top == s {
			return s
		}
	}
	return ""
}

// Move is one file of an organize plan.
type Move struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type OrganizePlan struct {
	Commit string `json:"commit"` // the head the plan is for
	Moves  []Move `json:"moves"`
}

// organizeTarget is where a Markdown file outside the spaces belongs: QA documents
// and test plans in qa/, research in research/, changes in changes/, the rest
// (overview, requirements, designs, notes) in spec/. Folders are kept below the space.
func organizeTarget(p string, fm map[string]string) string {
	t := strings.ToLower(strings.TrimSpace(fm["doc_type"]))
	name := strings.TrimSuffix(strings.ToLower(path.Base(p)), ".md")
	top, rest, nested := strings.Cut(p, "/")
	switch {
	case t == "qa" || t == "test-plan" || name == "test-plan" || top == "qa":
		if nested && top == "qa" {
			return "qa/" + rest
		}
		return "qa/" + p
	case t == "research" || top == "research":
		if nested && top == "research" {
			return "research/" + rest
		}
		return "research/" + p
	case t == "change" || top == "changes":
		if nested && top == "changes" {
			return "changes/" + rest
		}
		return "changes/" + p
	}
	return "spec/" + p
}

// OrganizePlan proposes moving the set's documents on main into the spaces: every
// .md file outside them but README.md. Links keep working: [[links]] resolve by path,
// by the end of a path and by file name.
func (s *Service) OrganizePlan(ctx context.Context, slug string) (*OrganizePlan, error) {
	if _, ed, err := s.editing(ctx, slug); err != nil {
		return nil, err
	} else if ed != EditDirect {
		return nil, problem(409, "Conflict", "only a set edited in place is organized on main", "conflict", "main")
	}
	b, err := s.FJ.Branch(ctx, s.Cfg.Org, slug, "main")
	if err != nil {
		return nil, fjErr(err, "main")
	}
	tree, err := s.FJ.Tree(ctx, s.Cfg.Org, slug, b.Commit.ID)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for _, e := range tree {
		taken[e.Path] = true
	}
	plan := &OrganizePlan{Commit: b.Commit.ID, Moves: []Move{}}
	for _, e := range tree {
		p := e.Path
		if !strings.HasSuffix(p, ".md") || spaceOf(p) != "" || strings.EqualFold(p, "README.md") {
			continue
		}
		f, err := s.FJ.File(ctx, s.Cfg.Org, slug, p, b.Commit.ID)
		if err != nil {
			return nil, err
		}
		fm, _ := frontmatter(f.Content)
		to := organizeTarget(p, fm)
		if taken[to] {
			continue // leave it; the person can move it by hand
		}
		taken[to] = true
		plan.Moves = append(plan.Moves, Move{From: p, To: to})
	}
	sort.Slice(plan.Moves, func(i, j int) bool { return plan.Moves[i].To < plan.Moves[j].To })
	return plan, nil
}

// Organize applies a plan made for commit (main must not have moved since, and nobody
// may have uncommitted edits to the files moved), as one commit by the caller.
func (s *Service) Organize(ctx context.Context, who *auth.Who, slug, commit string) (*CommitResult, error) {
	plan, err := s.OrganizePlan(ctx, slug)
	if err != nil {
		return nil, err
	}
	if commit != plan.Commit {
		return nil, problem(409, "Conflict", "main changed since the plan was made: look at it again", "conflict", "stale-head", "head", plan.Commit)
	}
	if len(plan.Moves) == 0 {
		return nil, badRequest("nothing to organize")
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	from := make([]string, len(plan.Moves))
	ops := make([]FileOp, len(plan.Moves))
	for i, m := range plan.Moves {
		from[i] = m.From
		ops[i] = FileOp{Op: "move", From: m.From, Path: m.To}
	}
	var busy []string
	rows, err := s.DB.Query(ctx, `select distinct path from draft where doc_set_id = $1 and branch = 'main' and path = any($2) order by 1`, setID, from)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		busy = append(busy, p)
	}
	rows.Close()
	if len(busy) > 0 {
		return nil, problem(409, "Conflict", "uncommitted edits to "+strings.Join(busy, ", ")+": commit or discard them first", "conflict", "drafts", "paths", busy)
	}
	return s.Commit(ctx, who, slug, NewCommit{Branch: "main", BaseCommit: commit, Message: "Organize the documents into spaces", Changes: ops})
}
