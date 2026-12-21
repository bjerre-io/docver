package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestLibrary covers the library index: kinds, titles and summaries of the documents
// on main, links (by path, by file name, to a heading, across sets, not in code),
// backlinks, search, and the index following edits and deletions.
func TestLibrary(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept")
	reader := e.token(audience, "rita@example.com", "docs")
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Shop", "slug": "shop"}), 201)
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Fleet", "slug": "fleet"}), 201)
	head := func(set string) string {
		t.Helper()
		b, err := e.bot.Branch(ctx, "design", set, "main")
		if err != nil {
			t.Fatal(err)
		}
		return b.Commit.ID
	}
	blob := func(set, p string) string {
		return e.want(e.call("GET", "/sets/"+set+"/files/"+p, dan, nil), 200).body["blob_sha"].(string)
	}
	type doc struct {
		Set, Path, Kind, Title, Status, Summary, Heading string
		TargetHeading                                    string `json:"target_heading"`
	}
	docs := func(query string) []doc {
		t.Helper()
		var out struct{ Docs []doc }
		json.Unmarshal([]byte(e.want(e.call("GET", "/docs"+query, reader, nil), 200).raw), &out)
		return out.Docs
	}
	backlinks := func(set, p string) []doc {
		t.Helper()
		var out struct{ Backlinks []doc }
		json.Unmarshal([]byte(e.want(e.call("GET", "/sets/"+set+"/backlinks?path="+p, reader, nil), 200).raw), &out)
		return out.Backlinks
	}
	find := func(ds []doc, set, p string) *doc {
		for i := range ds {
			if ds[i].Set == set && ds[i].Path == p {
				return &ds[i]
			}
		}
		return nil
	}

	design := "---\ndoc_type: design\ntitle: Shop design\nstatus: curated\n---\n# Design\n\nHow the **shop** takes [orders](https://example.com) and\nships them.\n\n## Checkout\n\nPays through [[research/payments]].\n"
	qa := "# Checkout QA\n\nSteps to verify [[design#Checkout]] end to end.\n\n| # | Action | Expected |\n| --- | --- | --- |\n| 1 | Pay | Paid |\n"
	research := "---\ntitle: Payment providers\n---\n## Question\n\nWhich provider?\n\nWrite `[[nowhere]]` to link.\n\n```\n[[not-a-link]]\n```\n"
	e.want(e.call("POST", "/sets/shop/commits", dan, map[string]any{"branch": "main", "base_commit": head("shop"), "message": "Library",
		"changes": []map[string]any{
			{"op": "put", "path": "spec/design.md", "content": design, "blob_sha": blob("shop", "spec/design.md")},
			{"op": "put", "path": "qa/checkout.md", "content": qa},
			{"op": "put", "path": "research/payments.md", "content": research},
		}}), 201)
	e.want(e.call("POST", "/sets/fleet/commits", dan, map[string]any{"branch": "main", "base_commit": head("fleet"), "message": "Cross-set link",
		"changes": []map[string]any{{"op": "put", "path": "notes/shop.md", "content": "# Shop notes\n\nSee [[shop:design#Checkout|the shop]].\n"}}}), 201)

	t.Run("documents, kinds and summaries", func(t *testing.T) {
		all := docs("?set=shop")
		d := find(all, "shop", "spec/design.md")
		if d == nil || d.Kind != "design" || d.Title != "Shop design" || d.Status != "curated" || d.Summary != "How the shop takes orders and ships them." {
			t.Fatalf("spec/design.md: %+v", d)
		}
		q := find(all, "shop", "qa/checkout.md")
		if q == nil || q.Kind != "qa" || q.Title != "Checkout QA" || q.Status != "draft" || !strings.HasPrefix(q.Summary, "Steps to verify design end to end") {
			t.Fatalf("qa: %+v", q)
		}
		r := find(all, "shop", "research/payments.md")
		if r == nil || r.Kind != "research" || r.Title != "Payment providers" || r.Summary != "Which provider?" {
			t.Fatalf("research: %+v", r)
		}
		if find(all, "shop", "README.md") != nil {
			t.Fatal("README.md is in the library")
		}
		if n := len(docs("?kind=qa")); n != 1 {
			t.Fatalf("kind filter: %d", n)
		}
		if ds := docs("?q=provider"); len(ds) != 1 || ds[0].Path != "research/payments.md" {
			t.Fatalf("search: %+v", ds)
		}
		if n := len(docs("?status=curated")); n != 1 {
			t.Fatalf("status filter: %d", n)
		}
	})

	t.Run("backlinks", func(t *testing.T) {
		// spec/overview.md (from the template) links to design too.
		bl := backlinks("shop", "spec/design.md")
		if len(bl) != 3 || find(bl, "shop", "spec/overview.md") == nil {
			t.Fatalf("backlinks of spec/design.md: %+v", bl)
		}
		q, f := find(bl, "shop", "qa/checkout.md"), find(bl, "fleet", "notes/shop.md")
		if q == nil || q.TargetHeading != "Checkout" || q.Heading != "Checkout QA" || f == nil || f.TargetHeading != "Checkout" {
			t.Fatalf("backlinks: %+v", bl)
		}
		if bl := backlinks("shop", "research/payments.md"); len(bl) != 1 || bl[0].Path != "spec/design.md" || bl[0].Heading != "Checkout" {
			t.Fatalf("backlinks of payments: %+v", bl)
		}
		var n int
		e.s.DB.QueryRow(ctx, `select count(*) from doc_link where target in ('nowhere', 'not-a-link')`).Scan(&n)
		if n != 0 {
			t.Fatalf("%d links from code", n)
		}
	})

	t.Run("the index follows main", func(t *testing.T) {
		e.want(e.call("POST", "/sets/shop/commits", dan, map[string]any{"branch": "main", "base_commit": head("shop"), "message": "Drop QA",
			"changes": []map[string]any{{"op": "delete", "path": "qa/checkout.md"}}}), 201)
		if find(docs("?set=shop"), "shop", "qa/checkout.md") != nil {
			t.Fatal("deleted document still indexed")
		}
		if bl := backlinks("shop", "spec/design.md"); len(bl) != 2 || find(bl, "shop", "qa/checkout.md") != nil {
			t.Fatalf("backlinks after delete: %+v", bl)
		}
		// Rebuilt from scratch, the index is the same.
		e.s.DB.Exec(ctx, `delete from doc_index`)
		e.s.DB.Exec(ctx, `delete from doc`)
		if _, err := e.s.Resync(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if n := len(docs("")); n != 10 {
			t.Fatalf("after resync: %d documents", n)
		}
	})

	t.Run("MCP search and backlinks", func(t *testing.T) {
		c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp/docs",
			HTTPClient: &http.Client{Transport: bearer(e.token(public, "rita@example.com", "docs"))}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		text := func(r *mcp.CallToolResult, err error) (string, bool) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			return r.Content[0].(*mcp.TextContent).Text, r.IsError
		}
		out, isErr := text(s.CallTool(ctx, &mcp.CallToolParams{Name: "search", Arguments: map[string]any{"q": "provider"}}))
		if isErr || !strings.Contains(out, "research/payments.md") {
			t.Fatalf("search: %s", out)
		}
		out, isErr = text(s.CallTool(ctx, &mcp.CallToolParams{Name: "backlinks", Arguments: map[string]any{"set": "shop", "path": "spec/design.md"}}))
		if isErr || !strings.Contains(out, "notes/shop.md") {
			t.Fatalf("backlinks: %s", out)
		}
	})
}
