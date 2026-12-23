// Package tools is docver's MCP server (api.bjerre.io/mcp/docs): the same service layer
// as the JSON API, so the rules are the same, except that MCP can't approve, accept
// or set stages; those stay human actions in the web app.
package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/bjerre-io/docver/internal/auth"
	"github.com/bjerre-io/docver/internal/service"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	statementTimeout = "5s"
	queryRowCap      = 500
)

type Tools struct {
	S   *service.Service
	Log *slog.Logger
}

const Instructions = "Design documents, versioned in doc sets (one per project or fix), each a Forgejo repo of Markdown files. " +
	"Find documents with search (across sets: kind, title, summary) and backlinks; find sets with find_doc_sets " +
	"(by text, design # or dev log #), then get_doc_set, list_docs and read_doc. " +
	"Refs are branches, lifecycle tags (review/N.k, accepted/N, pqa/M, final/M) or commits. " +
	"Most sets are edited in place: write_docs to branch main with main's head as base_commit. " +
	"A set whose policy has editing \"reviewed\" takes no writes on main: start_branch (opens a draft change), " +
	"write_docs on that branch, then submit_round when a version is ready for review; comment adds line comments. " +
	"Never create a doc set without asking the user first. " +
	"A code repo with a .docver.yaml is linked to a doc set (get_doc_set shows its repo and beads databases): " +
	"its work is tracked in beads (bd); work a bead with the prompt bead_workflow, whose spec_id is a docver reference to resolve_ref and read_doc. " +
	"Approving, accepting and stage tags are done by people in the web app, not here."

func who(req *mcp.CallToolRequest) *auth.Who {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return nil
	}
	w, _ := req.Extra.TokenInfo.Extra[auth.WhoKey].(*auth.Who)
	return w
}

func result(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
}

// toolError reports a problem to the client as a tool error, with its members.
func (t *Tools) toolError(err error) (*mcp.CallToolResult, any, error) {
	var p *service.Problem
	msg := "the request failed; see docver's log"
	if errors.As(err, &p) {
		m := map[string]any{"error": p.Title, "detail": p.Detail}
		for k, v := range p.Extra {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		msg = string(b)
	} else if !errors.Is(err, context.Canceled) {
		t.Log.Error("tool failed", "err", err)
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil, nil
}

func ro(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, OpenWorldHint: ptr(false)}
}

func w(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, DestructiveHint: ptr(false), OpenWorldHint: ptr(false)}
}

func ptr[T any](v T) *T { return &v }

type FindArgs struct {
	Q      string `json:"q,omitempty" jsonschema:"text in the title or slug"`
	Kind   string `json:"kind,omitempty" jsonschema:"project or fix"`
	Stage  string `json:"stage,omitempty" jsonschema:"drafting, baseline, pqa or final"`
	Design int    `json:"design,omitempty" jsonschema:"a design number"`
	Devlog int    `json:"devlog,omitempty" jsonschema:"a dev log number"`
}

func (t *Tools) Find(ctx context.Context, _ *mcp.CallToolRequest, a FindArgs) (*mcp.CallToolResult, any, error) {
	if a.Design > 0 && a.Q == "" && a.Kind == "" && a.Stage == "" && a.Devlog == 0 {
		sets, err := t.S.Lookup(ctx, "design", a.Design)
		if err != nil {
			return t.notFoundHint(err)
		}
		return result(map[string]any{"sets": sets})
	}
	if a.Devlog > 0 && a.Q == "" && a.Kind == "" && a.Stage == "" && a.Design == 0 {
		sets, err := t.S.Lookup(ctx, "devlog", a.Devlog)
		if err != nil {
			return t.notFoundHint(err)
		}
		return result(map[string]any{"sets": sets})
	}
	page, err := t.S.ListSets(ctx, service.Filter{Q: a.Q, Kind: a.Kind, Stage: a.Stage, Design: a.Design, Devlog: a.Devlog, Limit: 50})
	if err != nil {
		return t.toolError(err)
	}
	return result(page)
}

// notFoundHint turns "no set carries this number" into a plain answer with the hint.
func (t *Tools) notFoundHint(err error) (*mcp.CallToolResult, any, error) {
	var p *service.Problem
	if errors.As(err, &p) && p.Status == 404 && p.Extra["create"] != nil {
		return result(map[string]any{"sets": []any{}, "note": p.Detail + ". Ask the user before calling create_doc_set.", "create_doc_set_hint": p.Extra["create"]})
	}
	return t.toolError(err)
}

type SetArgs struct {
	Set string `json:"set" jsonschema:"the doc set's slug"`
}

func (t *Tools) GetSet(ctx context.Context, _ *mcp.CallToolRequest, a SetArgs) (*mcp.CallToolResult, any, error) {
	st, err := t.S.GetSet(ctx, a.Set)
	if err != nil {
		return t.toolError(err)
	}
	tl, err := t.S.Timeline(ctx, a.Set)
	if err != nil {
		return t.toolError(err)
	}
	bs, err := t.S.Branches(ctx, a.Set)
	if err != nil {
		return t.toolError(err)
	}
	return result(map[string]any{"set": st, "timeline": tl, "branches": bs})
}

type RefArgs struct {
	Set string `json:"set" jsonschema:"the doc set's slug"`
	Ref string `json:"ref,omitempty" jsonschema:"branch, tag or commit; default main"`
}

func (t *Tools) ListDocs(ctx context.Context, _ *mcp.CallToolRequest, a RefArgs) (*mcp.CallToolResult, any, error) {
	tr, err := t.S.Tree(ctx, a.Set, a.Ref)
	if err != nil {
		return t.toolError(err)
	}
	return result(tr)
}

type ReadArgs struct {
	Set  string `json:"set" jsonschema:"the doc set's slug"`
	Path string `json:"path" jsonschema:"file path, e.g. design.md"`
	Ref  string `json:"ref,omitempty" jsonschema:"branch, tag (accepted/7, final/1) or commit; default main"`
	// The user's unsaved draft of the file on that branch, if any (from the web editor).
	IncludeMyDraft bool   `json:"include_my_draft,omitempty" jsonschema:"return my unsaved draft of the file on that branch instead, if I have one"`
	Section        string `json:"section,omitempty" jsonschema:"only this section: a heading's anchor slug (as in docver:<set>/<path>#<section>), with everything under it"`
}

func (t *Tools) ReadDoc(ctx context.Context, req *mcp.CallToolRequest, a ReadArgs) (*mcp.CallToolResult, any, error) {
	if a.IncludeMyDraft && a.Ref != "" && a.Ref != "main" {
		d, err := t.S.GetDraft(ctx, who(req), a.Set, a.Ref, a.Path)
		var p *service.Problem
		switch {
		case err == nil && d.Content != nil:
			head := fmt.Sprintf("<!-- %s/%s: my draft on %s (version %d, %s; started from blob %s at %s) -->\n",
				a.Set, d.Path, d.Branch, d.Version, d.Status, d.BaseBlobSHA, d.BaseCommit)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: head + *d.Content}}}, nil, nil
		case err == nil:
			return result(map[string]any{"note": "my draft deletes this file", "draft": d})
		case errors.As(err, &p) && p.Status == 404:
			// no draft: the branch's version below
		default:
			return t.toolError(err)
		}
	}
	if a.Section != "" {
		sr, err := t.S.ReadSection(ctx, a.Set, a.Path, a.Ref, a.Section)
		if err != nil {
			return t.toolError(err)
		}
		head := fmt.Sprintf("<!-- %s/%s#%s at %s (blob %s, last commit %s); section %q, line %d -->\n",
			a.Set, sr.Path, sr.Section, sr.Ref, sr.BlobSHA, sr.Commit, strings.Join(sr.HeadingPath, " > "), sr.Line)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: head + sr.Content}}}, nil, nil
	}
	f, err := t.S.File(ctx, a.Set, a.Path, a.Ref)
	if err != nil {
		return t.toolError(err)
	}
	head := fmt.Sprintf("<!-- %s/%s at %s (blob %s, last commit %s) -->\n", a.Set, f.Path, f.Ref, f.BlobSHA, f.Commit)
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: head + f.Content}}}, nil, nil
}

type ResolveRefArgs struct {
	Ref string `json:"ref" jsonschema:"a reference: docver:<set>/<path>[@<rev>][#<section>], e.g. a bead's spec_id"`
	SHA string `json:"sha,omitempty" jsonschema:"a commit the reference was last read at (a bead's metadata.docver_sha): returns changed_since"`
}

func (t *Tools) ResolveRef(ctx context.Context, _ *mcp.CallToolRequest, a ResolveRefArgs) (*mcp.CallToolResult, any, error) {
	r, err := t.S.ResolveDocRef(ctx, a.Ref, a.SHA)
	if err != nil {
		return t.toolError(err)
	}
	return result(r)
}

type SectionDiffArgs struct {
	Set     string `json:"set" jsonschema:"the doc set's slug"`
	Path    string `json:"path" jsonschema:"file path; an old name after a rename works too"`
	Section string `json:"section,omitempty" jsonschema:"a heading's anchor slug; empty compares the whole document"`
	Base    string `json:"base" jsonschema:"the older ref or commit, e.g. a bead's docver_sha"`
	Head    string `json:"head,omitempty" jsonschema:"the newer ref or commit; default main"`
}

func (t *Tools) SectionDiff(ctx context.Context, _ *mcp.CallToolRequest, a SectionDiffArgs) (*mcp.CallToolResult, any, error) {
	d, err := t.S.SectionDiff(ctx, a.Set, a.Path, a.Section, a.Base, a.Head)
	if err != nil {
		return t.toolError(err)
	}
	return result(d)
}

type BeadsForDocArgs struct {
	Set      string   `json:"set" jsonschema:"the doc set's slug"`
	Path     string   `json:"path,omitempty" jsonschema:"a document's path; empty lists the beads of the whole set, with counts per document"`
	Status   []string `json:"status,omitempty" jsonschema:"only these statuses, as bd has them: open, in_progress, blocked, closed, ..."`
	Type     []string `json:"type,omitempty" jsonschema:"only these issue types: task, bug, feature, epic, ..."`
	Label    []string `json:"label,omitempty" jsonschema:"only beads with any of these labels"`
	Assignee string   `json:"assignee,omitempty" jsonschema:"only this assignee; - for unassigned"`
	Ready    *bool    `json:"ready,omitempty" jsonschema:"true: only beads in bd ready; false: only those not ready"`
	Drift    []string `json:"drift,omitempty" jsonschema:"only these drifts: current, behind, changed, moved, orphaned; needs = any but current"`
	Epic     string   `json:"epic,omitempty" jsonschema:"only this epic and the beads under it"`
	Q        string   `json:"q,omitempty" jsonschema:"text in the bead's id or title"`
	Linked   string   `json:"linked,omitempty" jsonschema:"yes (default): beads pointing into the set; no: beads of the set's databases pointing nowhere in docver (unplanned work); any: both"`
}

func (t *Tools) BeadsForDoc(ctx context.Context, _ *mcp.CallToolRequest, a BeadsForDocArgs) (*mcp.CallToolResult, any, error) {
	d, err := t.S.SetBeads(ctx, a.Set, service.BeadFilter{Path: a.Path, Status: a.Status, Type: a.Type, Label: a.Label,
		Assignee: a.Assignee, Ready: a.Ready, Drift: a.Drift, Epic: a.Epic, Q: a.Q, Linked: a.Linked})
	if err != nil {
		return t.toolError(err)
	}
	return result(d)
}

func (t *Tools) BeadGraph(ctx context.Context, _ *mcp.CallToolRequest, a BeadsForDocArgs) (*mcp.CallToolResult, any, error) {
	g, err := t.S.SetBeadGraph(ctx, a.Set, service.BeadFilter{Path: a.Path, Status: a.Status, Type: a.Type, Label: a.Label,
		Assignee: a.Assignee, Ready: a.Ready, Drift: a.Drift, Epic: a.Epic, Q: a.Q, Linked: a.Linked})
	if err != nil {
		return t.toolError(err)
	}
	return result(g)
}

// The bead gateway (changes/beads-integration.md, From docver itself): bd for
// agents that can't reach the Dolt server. Output is bd's JSON.

type BeadsReadyArgs struct {
	Set string `json:"set" jsonschema:"the doc set's slug: its docver.yaml names the beads databases"`
}

func (t *Tools) BeadsReady(ctx context.Context, _ *mcp.CallToolRequest, a BeadsReadyArgs) (*mcp.CallToolResult, any, error) {
	d, err := t.S.BeadsReady(ctx, a.Set)
	if err != nil {
		return t.toolError(err)
	}
	return result(d)
}

type BeadRefArgs struct {
	Database string `json:"database" jsonschema:"the beads database (get_doc_set or beads_for_doc sources name it)"`
	ID       string `json:"id" jsonschema:"the bead's id, e.g. dv-a1b"`
}

func (t *Tools) BeadShow(ctx context.Context, _ *mcp.CallToolRequest, a BeadRefArgs) (*mcp.CallToolResult, any, error) {
	d, err := t.S.BeadShow(ctx, a.Database, a.ID)
	if err != nil {
		return t.toolError(err)
	}
	return result(d)
}

func (t *Tools) BeadHistory(ctx context.Context, _ *mcp.CallToolRequest, a BeadRefArgs) (*mcp.CallToolResult, any, error) {
	d, err := t.S.BeadHistory(ctx, a.Database, a.ID)
	if err != nil {
		return t.toolError(err)
	}
	return result(d)
}

func (t *Tools) BeadClaim(ctx context.Context, req *mcp.CallToolRequest, a BeadRefArgs) (*mcp.CallToolResult, any, error) {
	d, err := t.S.BeadClaim(ctx, who(req), a.Database, a.ID)
	if err != nil {
		return t.toolError(err)
	}
	return result(d)
}

type BeadCloseArgs struct {
	Database string `json:"database" jsonschema:"the beads database"`
	ID       string `json:"id" jsonschema:"the bead's id"`
	Reason   string `json:"reason" jsonschema:"why it's closed: what was done, or why it's no longer needed"`
}

func (t *Tools) BeadClose(ctx context.Context, req *mcp.CallToolRequest, a BeadCloseArgs) (*mcp.CallToolResult, any, error) {
	d, err := t.S.BeadClose(ctx, who(req), a.Database, a.ID, a.Reason)
	if err != nil {
		return t.toolError(err)
	}
	return result(d)
}

type BeadDepArg struct {
	ID   string `json:"id" jsonschema:"the bead it depends on"`
	Type string `json:"type,omitempty" jsonschema:"blocks (default), related, discovered-from, tracks, supersedes, relates-to, caused-by, validates"`
}

func depArgs(ds []BeadDepArg) []service.BeadDepArg {
	out := make([]service.BeadDepArg, len(ds))
	for i, d := range ds {
		out[i] = service.BeadDepArg{ID: d.ID, Type: d.Type}
	}
	return out
}

type BeadCreateArgs struct {
	Database    string       `json:"database" jsonschema:"the beads database"`
	Title       string       `json:"title" jsonschema:"one line, from the item it implements"`
	Description string       `json:"description,omitempty" jsonschema:"one or two lines and the web link; never copy spec text: the bead points, the document explains"`
	Type        string       `json:"type,omitempty" jsonschema:"task (default), bug, feature, epic, chore, ..."`
	Priority    *int         `json:"priority,omitempty" jsonschema:"0 (highest) to 4; default 2"`
	Assignee    string       `json:"assignee,omitempty"`
	Labels      []string     `json:"labels,omitempty"`
	Parent      string       `json:"parent,omitempty" jsonschema:"the epic's id"`
	Acceptance  string       `json:"acceptance,omitempty" jsonschema:"acceptance criteria"`
	SpecID      string       `json:"spec_id,omitempty" jsonschema:"docver:<set>/<path>#<section>, unpinned; checked, and its commit recorded as docver_sha"`
	DocverSHA   string       `json:"docver_sha,omitempty" jsonschema:"the base, if not the set's main now"`
	Item        string       `json:"docver_item,omitempty" jsonschema:"the text of the item it was made from (up to 200 characters)"`
	Comment     string       `json:"docver_comment,omitempty" jsonschema:"a comment thread it came from"`
	Refs        []string     `json:"docver_refs,omitempty" jsonschema:"further docver references"`
	Deps        []BeadDepArg `json:"deps,omitempty" jsonschema:"what it depends on"`
}

func (t *Tools) BeadCreate(ctx context.Context, req *mcp.CallToolRequest, a BeadCreateArgs) (*mcp.CallToolResult, any, error) {
	d, err := t.S.BeadCreate(ctx, who(req), a.Database, service.BeadNew{Title: a.Title, Description: a.Description, Type: a.Type,
		Priority: a.Priority, Assignee: a.Assignee, Labels: a.Labels, Parent: a.Parent, Acceptance: a.Acceptance, SpecID: a.SpecID,
		DocverSHA: a.DocverSHA, Item: a.Item, Comment: a.Comment, Refs: a.Refs, Deps: depArgs(a.Deps)})
	if err != nil {
		return t.toolError(err)
	}
	return result(d)
}

type BeadUpdateArgs struct {
	Database     string         `json:"database" jsonschema:"the beads database"`
	ID           string         `json:"id" jsonschema:"the bead's id"`
	Title        *string        `json:"title,omitempty"`
	Description  *string        `json:"description,omitempty"`
	Status       *string        `json:"status,omitempty" jsonschema:"open, in_progress, blocked or deferred; close with bead_close"`
	Priority     *int           `json:"priority,omitempty" jsonschema:"0 (highest) to 4"`
	Assignee     *string        `json:"assignee,omitempty" jsonschema:"empty unassigns"`
	Acceptance   *string        `json:"acceptance,omitempty"`
	Notes        string         `json:"append_notes,omitempty" jsonschema:"text appended to the notes"`
	AddLabels    []string       `json:"add_labels,omitempty"`
	RemoveLabels []string       `json:"remove_labels,omitempty"`
	SpecID       *string        `json:"spec_id,omitempty" jsonschema:"a new docver reference"`
	Metadata     map[string]any `json:"metadata,omitempty" jsonschema:"keys to set in the bead's metadata (e.g. docver_sha); null removes a key"`
	AddDeps      []BeadDepArg   `json:"add_deps,omitempty" jsonschema:"new dependencies: the bead depends on these"`
	RemoveDeps   []string       `json:"remove_deps,omitempty" jsonschema:"ids it no longer depends on"`
}

func (t *Tools) BeadUpdate(ctx context.Context, req *mcp.CallToolRequest, a BeadUpdateArgs) (*mcp.CallToolResult, any, error) {
	d, err := t.S.BeadUpdate(ctx, who(req), a.Database, a.ID, service.BeadChange{Title: a.Title, Description: a.Description, Status: a.Status,
		Priority: a.Priority, Assignee: a.Assignee, Acceptance: a.Acceptance, Notes: a.Notes, AddLabels: a.AddLabels, RemoveLabels: a.RemoveLabels,
		SpecID: a.SpecID, Metadata: a.Metadata, AddDeps: depArgs(a.AddDeps), RemoveDeps: a.RemoveDeps})
	if err != nil {
		return t.toolError(err)
	}
	return result(d)
}

type CompareArgs struct {
	Set  string `json:"set" jsonschema:"the doc set's slug"`
	Base string `json:"base" jsonschema:"older ref, e.g. review/7.1"`
	Head string `json:"head" jsonschema:"newer ref, e.g. review/7.2"`
}

func (t *Tools) Compare(ctx context.Context, _ *mcp.CallToolRequest, a CompareArgs) (*mcp.CallToolResult, any, error) {
	c, err := t.S.Compare(ctx, a.Set, a.Base, a.Head, false)
	if err != nil {
		return t.toolError(err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s) ... %s (%s): %d files changed\n\n", c.Base, c.BaseCommit[:min(12, len(c.BaseCommit))], c.Head, c.HeadCommit[:min(12, len(c.HeadCommit))], len(c.Files))
	for _, f := range c.Files {
		b.WriteString(f.Diff)
		b.WriteString("\n")
	}
	if c.Truncated {
		b.WriteString("(truncated)\n")
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: b.String()}}}, nil, nil
}

type ChangeArgs struct {
	Set    string `json:"set" jsonschema:"the doc set's slug"`
	Number int    `json:"number" jsonschema:"the change (pull request) number"`
}

func (t *Tools) GetChange(ctx context.Context, _ *mcp.CallToolRequest, a ChangeArgs) (*mcp.CallToolResult, any, error) {
	c, err := t.S.GetChange(ctx, a.Set, a.Number)
	if err != nil {
		return t.toolError(err)
	}
	return result(c)
}

type ListChangesArgs struct {
	Set   string `json:"set,omitempty" jsonschema:"one doc set; empty for all"`
	State string `json:"state,omitempty" jsonschema:"draft, in_review, changes_requested, approved, accepted or abandoned; empty for open ones"`
	Mine  bool   `json:"mine,omitempty" jsonschema:"only changes I opened"`
}

func (t *Tools) ListChanges(ctx context.Context, req *mcp.CallToolRequest, a ListChangesArgs) (*mcp.CallToolResult, any, error) {
	if a.Set != "" {
		cs, err := t.S.Changes(ctx, a.Set, a.State)
		if err != nil {
			return t.toolError(err)
		}
		return result(map[string]any{"changes": cs})
	}
	by := ""
	if a.Mine {
		if wh := who(req); wh != nil {
			by = wh.Username
		}
	}
	cs, err := t.S.ChangesAcross(ctx, a.State, by)
	if err != nil {
		return t.toolError(err)
	}
	return result(map[string]any{"changes": cs})
}

type QueryArgs struct {
	SQL string `json:"sql" jsonschema:"one read-only SELECT over the docs tables (doc_set, external_id, change, review_round, acceptance, lifecycle_event, draft, asset, asset_ref, doc, doc_link, doc_index, comment)"`
}

// Query runs one statement as docs_read (SELECT only) in a read-only transaction.
func (t *Tools) Query(ctx context.Context, _ *mcp.CallToolRequest, a QueryArgs) (*mcp.CallToolResult, any, error) {
	q := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(a.SQL), ";"))
	if q == "" {
		return t.toolError(&service.Problem{Status: 400, Title: "Bad request", Detail: "sql is required"})
	}
	tx, err := t.S.DB.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return t.toolError(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	for _, s := range []string{"SET LOCAL statement_timeout = '" + statementTimeout + "'", "SET LOCAL ROLE docs_read"} {
		if _, err := tx.Exec(ctx, s); err != nil {
			return t.toolError(err)
		}
	}
	rows, err := tx.Query(ctx, "SELECT to_jsonb(r) FROM ("+q+") r")
	if err != nil {
		return t.toolError(&service.Problem{Status: 400, Title: "Query failed", Detail: err.Error()})
	}
	defer rows.Close()
	out := []json.RawMessage{}
	more := false
	for rows.Next() {
		if len(out) == queryRowCap {
			more = true
			break
		}
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return t.toolError(err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return t.toolError(&service.Problem{Status: 400, Title: "Query failed", Detail: err.Error()})
	}
	return result(map[string]any{"rows": out, "truncated": more})
}

type CreateArgs struct {
	Kind     string `json:"kind" jsonschema:"project or fix"`
	Title    string `json:"title"`
	Slug     string `json:"slug" jsonschema:"repo name: lower-case letters, digits and -, 2-63 characters"`
	DesignID int    `json:"design_id,omitempty" jsonschema:"a design number"`
	Devlog   []int  `json:"devlog,omitempty" jsonschema:"dev log numbers"`
	Editing  string `json:"editing,omitempty" jsonschema:"direct (default: edited in place on main) or reviewed (main only through accepted changes)"`
}

func (t *Tools) Create(ctx context.Context, req *mcp.CallToolRequest, a CreateArgs) (*mcp.CallToolResult, any, error) {
	st, err := t.S.CreateSet(ctx, who(req), service.NewSet{Kind: a.Kind, Title: a.Title, Slug: a.Slug, DesignID: a.DesignID, Devlog: a.Devlog, Editing: a.Editing})
	if err != nil {
		return t.toolError(err)
	}
	return result(st)
}

type LinkArgs struct {
	Set   string `json:"set" jsonschema:"the doc set's slug"`
	Kind  string `json:"kind" jsonschema:"design or devlog"`
	Value int    `json:"value" jsonschema:"the number"`
}

func (t *Tools) Link(ctx context.Context, req *mcp.CallToolRequest, a LinkArgs) (*mcp.CallToolResult, any, error) {
	st, err := t.S.LinkID(ctx, who(req), a.Set, a.Kind, a.Value)
	if err != nil {
		return t.toolError(err)
	}
	return result(st)
}

type StartBranchArgs struct {
	Set   string `json:"set" jsonschema:"the doc set's slug"`
	Type  string `json:"type" jsonschema:"feature or fix"`
	Slug  string `json:"slug" jsonschema:"branch name after feature/ or fix/: lower-case letters, digits and -"`
	From  string `json:"from,omitempty" jsonschema:"branch, tag or commit to start from; default main"`
	Title string `json:"title,omitempty" jsonschema:"title of the draft change; default from the slug"`
}

func (t *Tools) StartBranch(ctx context.Context, req *mcp.CallToolRequest, a StartBranchArgs) (*mcp.CallToolResult, any, error) {
	out, err := t.S.StartBranch(ctx, who(req), a.Set, service.NewBranch{Type: a.Type, Slug: a.Slug, From: a.From, Title: a.Title})
	if err != nil {
		return t.toolError(err)
	}
	return result(out)
}

type FileOpArg struct {
	Op      string  `json:"op" jsonschema:"put (create or replace), delete or move"`
	Path    string  `json:"path" jsonschema:"file path in the set, e.g. design.md"`
	From    string  `json:"from,omitempty" jsonschema:"move only: the old path"`
	Content *string `json:"content,omitempty" jsonschema:"the whole new file (put; optional for move)"`
	BlobSHA string  `json:"blob_sha,omitempty" jsonschema:"the blob sha you read the file at (from list_docs or read_doc), to detect concurrent edits"`
}

type WriteDocsArgs struct {
	Set        string      `json:"set" jsonschema:"the doc set's slug"`
	Branch     string      `json:"branch" jsonschema:"main (sets edited in place), or feature/<slug> or fix/<slug>"`
	BaseCommit string      `json:"base_commit" jsonschema:"the branch head you read from (get_doc_set branches, or a previous write_docs)"`
	Message    string      `json:"message" jsonschema:"commit message: what changed and why"`
	Changes    []FileOpArg `json:"changes" jsonschema:"the files, all in one commit"`
}

func (t *Tools) WriteDocs(ctx context.Context, req *mcp.CallToolRequest, a WriteDocsArgs) (*mcp.CallToolResult, any, error) {
	ops := make([]service.FileOp, len(a.Changes))
	for i, c := range a.Changes {
		ops[i] = service.FileOp{Op: c.Op, Path: c.Path, From: c.From, Content: c.Content, BlobSHA: c.BlobSHA}
	}
	out, err := t.S.Commit(ctx, who(req), a.Set, service.NewCommit{Branch: a.Branch, BaseCommit: a.BaseCommit, Message: a.Message, Changes: ops})
	if err != nil {
		return t.toolError(err)
	}
	return result(out)
}

type RoundArgs struct {
	Set    string `json:"set" jsonschema:"the doc set's slug"`
	Number int    `json:"number" jsonschema:"the change number"`
	Note   string `json:"note,omitempty" jsonschema:"what reviewers should look at in this round"`
}

func (t *Tools) SubmitRound(ctx context.Context, req *mcp.CallToolRequest, a RoundArgs) (*mcp.CallToolResult, any, error) {
	out, err := t.S.SubmitRound(ctx, who(req), a.Set, a.Number, a.Note)
	if err != nil {
		return t.toolError(err)
	}
	return result(out)
}

type CommentArgs struct {
	Set    string `json:"set" jsonschema:"the doc set's slug"`
	Number int    `json:"number" jsonschema:"the change number"`
	Path   string `json:"path" jsonschema:"file path"`
	Line   int    `json:"line" jsonschema:"line number in the file at the change's head (it must be in the diff)"`
	Side   string `json:"side,omitempty" jsonschema:"new (default) or old"`
	Body   string `json:"body" jsonschema:"the comment, Markdown"`
}

func (t *Tools) Comment(ctx context.Context, req *mcp.CallToolRequest, a CommentArgs) (*mcp.CallToolResult, any, error) {
	out, err := t.S.AddComment(ctx, who(req), a.Set, a.Number, service.NewComment{Path: a.Path, Line: a.Line, Side: a.Side, Body: a.Body})
	if err != nil {
		return t.toolError(err)
	}
	return result(out)
}

type UploadArgs struct {
	Data string `json:"data" jsonschema:"the image, base64 (PNG, JPEG, WebP, GIF or SVG; up to 10 MB)"`
	Mime string `json:"mime,omitempty" jsonschema:"its type, e.g. image/png (checked against the bytes)"`
	Alt  string `json:"alt" jsonschema:"alt text: what the image shows"`
}

func (t *Tools) UploadImage(ctx context.Context, req *mcp.CallToolRequest, a UploadArgs) (*mcp.CallToolResult, any, error) {
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(a.Data))
	if err != nil {
		return t.toolError(&service.Problem{Status: 400, Title: "Bad request", Detail: "data must be base64"})
	}
	as, err := t.S.Upload(ctx, who(req), data, a.Mime, a.Alt)
	if err != nil {
		return t.toolError(err)
	}
	return result(as)
}

type SearchArgs struct {
	Q      string `json:"q,omitempty" jsonschema:"words to find in titles, summaries and paths"`
	Kind   string `json:"kind,omitempty" jsonschema:"a doc_type, e.g. design, qa, research, note"`
	Set    string `json:"set,omitempty" jsonschema:"only this doc set"`
	Status string `json:"status,omitempty" jsonschema:"draft or curated"`
	Stage  string `json:"stage,omitempty" jsonschema:"changes at this stage: proposed, ready, in-progress, done or dropped"`
}

func (t *Tools) Search(ctx context.Context, req *mcp.CallToolRequest, a SearchArgs) (*mcp.CallToolResult, any, error) {
	docs, err := t.S.Docs(ctx, service.DocQuery{Q: a.Q, Kind: a.Kind, Set: a.Set, Status: a.Status, Stage: a.Stage, Limit: 50})
	if err != nil {
		return t.toolError(err)
	}
	return result(map[string]any{"docs": docs})
}

type BacklinksArgs struct {
	Set  string `json:"set" jsonschema:"the doc set's slug"`
	Path string `json:"path" jsonschema:"the document's path, e.g. design.md"`
}

func (t *Tools) Backlinks(ctx context.Context, req *mcp.CallToolRequest, a BacklinksArgs) (*mcp.CallToolResult, any, error) {
	bl, err := t.S.Backlinks(ctx, a.Set, a.Path)
	if err != nil {
		return t.toolError(err)
	}
	return result(map[string]any{"backlinks": bl})
}

type SetStageArgs struct {
	Set   string `json:"set" jsonschema:"the doc set's slug"`
	Path  string `json:"path" jsonschema:"the change document, under changes/"`
	Stage string `json:"stage" jsonschema:"proposed, ready, in-progress, done or dropped"`
}

func (t *Tools) SetChangeStage(ctx context.Context, req *mcp.CallToolRequest, a SetStageArgs) (*mcp.CallToolResult, any, error) {
	r, err := t.S.SetChangeStage(ctx, who(req), a.Set, a.Path, a.Stage)
	if err != nil {
		return t.toolError(err)
	}
	return result(r)
}

type RecordRunArgs struct {
	Set    string `json:"set" jsonschema:"the doc set's slug"`
	Path   string `json:"path" jsonschema:"the QA document, under qa/"`
	Result string `json:"result" jsonschema:"pass, fail, partial or blocked"`
	Note   string `json:"note,omitempty" jsonschema:"one line: what failed, the build or commit tested, anything worth knowing"`
}

func (t *Tools) RecordRun(ctx context.Context, req *mcp.CallToolRequest, a RecordRunArgs) (*mcp.CallToolResult, any, error) {
	r, err := t.S.RecordRun(ctx, who(req), a.Set, a.Path, a.Result, a.Note)
	if err != nil {
		return t.toolError(err)
	}
	return result(r)
}

type CoverageArgs struct {
	Set string `json:"set" jsonschema:"the doc set's slug"`
}

func (t *Tools) Coverage(ctx context.Context, req *mcp.CallToolRequest, a CoverageArgs) (*mcp.CallToolResult, any, error) {
	c, err := t.S.Coverage(ctx, a.Set)
	if err != nil {
		return t.toolError(err)
	}
	return result(map[string]any{"spec": c})
}

type ListCommentsArgs struct {
	Set  string `json:"set,omitempty" jsonschema:"only this doc set"`
	Path string `json:"path,omitempty" jsonschema:"only this document (with set)"`
	Open bool   `json:"open,omitempty" jsonschema:"only unresolved threads"`
}

func (t *Tools) ListComments(ctx context.Context, req *mcp.CallToolRequest, a ListCommentsArgs) (*mcp.CallToolResult, any, error) {
	ts, err := t.S.Threads(ctx, service.CommentQuery{Set: a.Set, Path: a.Path, Open: a.Open, Limit: 100})
	if err != nil {
		return t.toolError(err)
	}
	return result(map[string]any{"threads": ts})
}

type CommentDocArgs struct {
	Set   string `json:"set" jsonschema:"the doc set's slug"`
	Path  string `json:"path" jsonschema:"the document, e.g. design.md"`
	Quote string `json:"quote,omitempty" jsonschema:"the exact text commented on, as it reads in the formatted document (no Markdown marks); empty comments on the whole document"`
	Body  string `json:"body" jsonschema:"the comment (Markdown)"`
}

func (t *Tools) CommentDoc(ctx context.Context, req *mcp.CallToolRequest, a CommentDocArgs) (*mcp.CallToolResult, any, error) {
	th, err := t.S.StartThread(ctx, who(req), a.Set, service.NewThread{Path: a.Path, Quote: a.Quote, Body: a.Body})
	if err != nil {
		return t.toolError(err)
	}
	return result(th)
}

type ReplyCommentArgs struct {
	Thread int64  `json:"thread" jsonschema:"the thread's id (from list_comments)"`
	Body   string `json:"body" jsonschema:"the reply (Markdown)"`
}

func (t *Tools) ReplyComment(ctx context.Context, req *mcp.CallToolRequest, a ReplyCommentArgs) (*mcp.CallToolResult, any, error) {
	th, err := t.S.Reply(ctx, who(req), a.Thread, service.NewReply{Body: a.Body})
	if err != nil {
		return t.toolError(err)
	}
	return result(th)
}

type ResolveCommentArgs struct {
	Thread int64 `json:"thread" jsonschema:"the thread's id"`
	Reopen bool  `json:"reopen,omitempty" jsonschema:"reopen a resolved thread instead"`
}

func (t *Tools) ResolveComment(ctx context.Context, req *mcp.CallToolRequest, a ResolveCommentArgs) (*mcp.CallToolResult, any, error) {
	th, err := t.S.Resolve(ctx, who(req), a.Thread, !a.Reopen)
	if err != nil {
		return t.toolError(err)
	}
	return result(th)
}

// Register adds every tool. Write tools check docs-write themselves (the service does).
// BeadWorkflow is how an agent works a bead whose spec is in docver: beads first,
// reaching into docver for the why (changes/beads-integration.md, The agent workflow).
const BeadWorkflow = `You are working beads (bd) whose specs live in docver.

1. Pick work in beads: ` + "`bd ready`" + `, then ` + "`bd update <id> --claim`" + `.
2. ` + "`bd show <id> --json`" + `. Its spec_id is a docver reference (docver:<set>/<path>[@<rev>][#<section>]) and metadata.docver_sha the design version it was planned against.
   Call resolve_ref(ref=spec_id, sha=docver_sha).
3. Read the spec: read_doc(set, path, section=<section from resolve_ref>). Use the resolved path and section: the file or heading may have been renamed (moved_from).
   - section_found is false: the section is gone. Stop and tell the user; the bead may need to be dropped.
   - changed_since is true: the design moved since the bead was planned. Look at section_diff(set, path, section, base=docver_sha) and decide whether the bead still fits.
     If it does, say so and carry on. If it doesn't, stop and tell the user what changed; don't rewrite the bead's meaning on your own.
4. Do the work. New work found on the way: ` + "`bd create <title> --deps discovered-from:<id> --spec-id docver:<set>/<path>#<section>`" + `.
   Don't copy spec text into beads: they point, the document explains.
5. A question about the spec: comment_on_doc on that section, naming the bead. A spec that is plainly wrong in a set edited in place: fix it with write_docs and name the bead in the commit message.
6. Done: ` + "`bd close <id> --reason <why>`" + `. If that was the last open bead of a change document, say so: the change can move to done (set_change_status) and its spec updates are due.

Without bd (no access to the Dolt server, e.g. a cloud agent), do the same through docver: beads_ready(set) for 1, bead_claim, bead_show for 2,
bead_create (deps [{id, type: discovered-from}], spec_id) for 4 and bead_close for 6. They run bd as you.`

func (t *Tools) Register(s *mcp.Server) {
	s.AddPrompt(&mcp.Prompt{Name: "bead_workflow", Title: "Work a bead against its docver spec",
		Description: "How to work a bead (bd) whose spec_id points into docver: claim, resolve the reference, read the section, check it hasn't changed, work, close.",
		Arguments:   []*mcp.PromptArgument{{Name: "bead", Description: "the bead's id, e.g. dv-a1b (optional)"}}},
		func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			text := BeadWorkflow
			if id := strings.TrimSpace(req.Params.Arguments["bead"]); id != "" {
				text += "\n\nStart with bead " + id + "."
			}
			return &mcp.GetPromptResult{Description: "Work a bead against its docver spec",
				Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: text}}}}, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "search", Annotations: ro("Search the library"),
		Description: "Find documents across all doc sets (main) by words, kind (spec, design, change, qa, research, note...), set, status (draft, curated) or a change's stage (proposed, ready, in-progress, done, dropped). Returns set, path, kind, title, status, a one-line summary, a change's stage and a QA document's last run."}, t.Search)
	mcp.AddTool(s, &mcp.Tool{Name: "backlinks", Annotations: ro("Documents linking here"),
		Description: "The documents (in any set) whose [[links]] point at this one, with the section each link is in."}, t.Backlinks)
	mcp.AddTool(s, &mcp.Tool{Name: "set_change_status", Annotations: w("Set a change's status"),
		Description: "A change document (changes/<name>.md, in a set edited in place) moves through proposed, ready, in-progress, done or dropped: its frontmatter status, committed to main. " +
			"When a change is done, update the spec documents it affects (its Affects and Spec updates sections) so spec/ stays the definitive description. Needs docs-write."}, t.SetChangeStage)
	mcp.AddTool(s, &mcp.Tool{Name: "record_qa_run", Annotations: w("Record a QA run"),
		Description: "After following a QA procedure (qa/<name>.md), record the run: a dated line under its Runs heading with the result and a note, committed to main. Needs docs-write."}, t.RecordRun)
	mcp.AddTool(s, &mcp.Tool{Name: "qa_coverage", Annotations: ro("QA coverage of the spec"),
		Description: "Each spec document of a set with the QA documents that link to it ([[links]]) and their last runs; an empty covered_by is untested."}, t.Coverage)
	mcp.AddTool(s, &mcp.Tool{Name: "list_comments", Annotations: ro("List comments on documents"),
		Description: "Comment threads on documents (anchored to quoted text), with replies: of one document, a set, or all; open ones only if asked. Guest comments come from share links."}, t.ListComments)
	mcp.AddTool(s, &mcp.Tool{Name: "comment_on_doc", Annotations: w("Comment on a document"),
		Description: "Start a comment thread on a document, on a quoted passage (exact text as it reads formatted) or the whole document."}, t.CommentDoc)
	mcp.AddTool(s, &mcp.Tool{Name: "reply_comment", Annotations: w("Reply to a comment"),
		Description: "Reply in a comment thread; a resolved thread reopens."}, t.ReplyComment)
	mcp.AddTool(s, &mcp.Tool{Name: "resolve_comment", Annotations: w("Resolve a comment thread"),
		Description: "Mark a thread resolved (e.g. after editing the document to address it), or reopen it."}, t.ResolveComment)
	mcp.AddTool(s, &mcp.Tool{Name: "find_doc_sets", Annotations: ro("Find doc sets"),
		Description: "Search doc sets by text, kind, stage, design # or dev log #. A number nobody carries returns no sets and a hint for create_doc_set: ask the user before creating one."}, t.Find)
	mcp.AddTool(s, &mcp.Tool{Name: "get_doc_set", Annotations: ro("Get a doc set"),
		Description: "A doc set's IDs, stage, open changes, lifecycle timeline and branches."}, t.GetSet)
	mcp.AddTool(s, &mcp.Tool{Name: "list_docs", Annotations: ro("List documents"),
		Description: "The files of a doc set at a branch, tag or commit (default main)."}, t.ListDocs)
	mcp.AddTool(s, &mcp.Tool{Name: "read_doc", Annotations: ro("Read a document"),
		Description: "A document's Markdown at a branch, tag (accepted/7, final/1) or commit (default main); with section, only that heading and what is under it."}, t.ReadDoc)
	mcp.AddTool(s, &mcp.Tool{Name: "resolve_ref", Annotations: ro("Resolve a docver reference"),
		Description: "What a reference (docver:<set>/<path>[@<rev>][#<section>], as a bead's spec_id holds it) points at now: the file after renames, the section after a heading rename " +
			"(moved_from says so; section_found false when it's gone), its heading path, commit and web URL. With sha (a bead's metadata.docver_sha): changed_since, " +
			"whether that section changed since, and a compare link. Read the section with read_doc(section=...)."}, t.ResolveRef)
	mcp.AddTool(s, &mcp.Tool{Name: "section_diff", Annotations: ro("How a section changed"),
		Description: "One section of a document at two refs (following file and heading renames): both texts, the diff, and its list items matched by text " +
			"(kept, edited, added, removed). Use it to see what changed under a bead since its docver_sha."}, t.SectionDiff)
	mcp.AddTool(s, &mcp.Tool{Name: "beads_for_doc", Annotations: ro("Beads pointing at a document"),
		Description: "The beads (bd issues) whose spec_id or metadata.docver_refs point into a document or set, read from the Dolt server every 15 s: status, ready, the section they point at now, " +
			"their role (spec, source: planned from an item or comment, related) and drift since their docver_sha: current, behind (the document changed, not this section), moved, changed (the section or item did), " +
			"orphaned (it's gone: a reference to a missing section). Filters: status, type, label, assignee, ready, drift, epic, q; linked=no lists the set's beads that point nowhere (unplanned work). " +
			"sources says how fresh the cache is and each database's bead id prefix; stale means Dolt couldn't be read and the beads are as of read_at."}, t.BeadsForDoc)
	mcp.AddTool(s, &mcp.Tool{Name: "bead_graph", Annotations: ro("Dependency graph of beads"),
		Description: "The beads of a document or set as a dependency graph, with the same filters as beads_for_doc: nodes (one per bead, its references in refs) and edges " +
			"(from depends on to; for blocks, to blocks from; also parent-child, discovered-from, related, ...). Beads outside the filter that a node is blocked by " +
			"are included with outside: true. Use it to see what blocks what and the order work can go in."}, t.BeadGraph)
	gw := " A thin gateway to bd for agents that can't reach the Dolt server (with bd, use bd itself); output is bd's JSON."
	mcp.AddTool(s, &mcp.Tool{Name: "beads_ready", Annotations: ro("Ready beads"),
		Description: "bd ready on each beads database of a doc set: open beads with nothing blocking them, by priority." + gw}, t.BeadsReady)
	mcp.AddTool(s, &mcp.Tool{Name: "bead_show", Annotations: ro("Show a bead"),
		Description: "bd show of one bead, with its comments: description, acceptance, notes, metadata (docver_sha, docver_item), spec_id." + gw}, t.BeadShow)
	mcp.AddTool(s, &mcp.Tool{Name: "bead_history", Annotations: ro("A bead's history"),
		Description: "bd history --events of one bead: who created, claimed, changed and closed it, and when, newest first." + gw}, t.BeadHistory)
	mcp.AddTool(s, &mcp.Tool{Name: "bead_claim", Annotations: w("Claim a bead"),
		Description: "bd update --claim: the bead is assigned to you and in progress; refused if someone else holds it. Needs docs-write." + gw}, t.BeadClaim)
	mcp.AddTool(s, &mcp.Tool{Name: "bead_create", Annotations: w("Create a bead"),
		Description: "bd create, as you. spec_id (a docver reference) is checked and its commit recorded as metadata.docver_sha. Use for new work found on the way " +
			"(deps [{id, type: discovered-from}]) or beads planned from a document after the user said yes. Never copy spec text into the bead. Needs docs-write." + gw}, t.BeadCreate)
	mcp.AddTool(s, &mcp.Tool{Name: "bead_update", Annotations: w("Update a bead"),
		Description: "bd update, as you: status, priority, assignee, title, notes, labels, spec_id, metadata keys; and dependencies added or removed (bd dep). Returns bd show. Needs docs-write." + gw}, t.BeadUpdate)
	mcp.AddTool(s, &mcp.Tool{Name: "bead_close", Annotations: w("Close a bead"),
		Description: "bd close with a reason, as you. Needs docs-write." + gw}, t.BeadClose)
	mcp.AddTool(s, &mcp.Tool{Name: "compare", Annotations: ro("Compare two refs"),
		Description: "Unified diff between two refs of a doc set, e.g. review/7.1 and review/7.2, or final/1 and main."}, t.Compare)
	mcp.AddTool(s, &mcp.Tool{Name: "get_change", Annotations: ro("Get a change"),
		Description: "A change (pull request into main): state, head, review rounds, reviews, and the gates that decide whether it can be accepted."}, t.GetChange)
	mcp.AddTool(s, &mcp.Tool{Name: "list_changes", Annotations: ro("List changes"),
		Description: "Changes in one doc set or across all; open ones unless a state is given; mine=true for the ones I opened."}, t.ListChanges)
	mcp.AddTool(s, &mcp.Tool{Name: "query", Annotations: ro("Query the docs database"),
		Description: fmt.Sprintf("One read-only SQL SELECT over the docs tables, at most %d rows.", queryRowCap)}, t.Query)
	mcp.AddTool(s, &mcp.Tool{Name: "create_doc_set", Annotations: w("Create a doc set"),
		Description: "Create a doc set (a repo from the kind's templates, with change 1 for the initial draft). Only after the user asked for it or confirmed. Needs docs-write."}, t.Create)
	mcp.AddTool(s, &mcp.Tool{Name: "link_id", Annotations: w("Link a design # or dev log #"),
		Description: "Add a design # or dev log # to a doc set (a set can carry many; a number can be on several sets). Needs docs-write."}, t.Link)
	mcp.AddTool(s, &mcp.Tool{Name: "start_branch", Annotations: w("Start a branch"),
		Description: "Start feature/<slug> or fix/<slug> (from main by default) and open a draft change for it. Needs docs-write."}, t.StartBranch)
	mcp.AddTool(s, &mcp.Tool{Name: "write_docs", Annotations: w("Write documents"),
		Description: "Commit changes to one or more files on a branch, as one commit. Never main. base_commit is the head you read from: " +
			"if a file you touch changed since, you get a conflict with the current head; re-read and try again. Returns the new head. Needs docs-write."}, t.WriteDocs)
	mcp.AddTool(s, &mcp.Tool{Name: "submit_round", Annotations: w("Submit a review round"),
		Description: "Submit the change's current head for review (tags review/N.k). Needs new commits since the last round. Needs docs-write."}, t.SubmitRound)
	mcp.AddTool(s, &mcp.Tool{Name: "upload_image", Annotations: w("Upload an image"),
		Description: "Store an image and get its fixed public URL and a Markdown line to put in a document with write_docs. " +
			"The URL is public to anyone who has it. The same image gives the same URL. Needs docs-write."}, t.UploadImage)
	mcp.AddTool(s, &mcp.Tool{Name: "comment", Annotations: w("Comment on a line"),
		Description: "A line comment on a change, as the user. Comments only: approving and requesting changes are done by people in the web app. Needs docs-write."}, t.Comment)
}
