package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestWork covers where work stands: a change's stage, QA runs, and which spec
// documents QA covers, over the API and MCP.
func TestWork(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept")
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Shop", "slug": "shop"}), 201)
	head := func() string {
		t.Helper()
		b, err := e.bot.Branch(ctx, "design", "shop", "main")
		if err != nil {
			t.Fatal(err)
		}
		return b.Commit.ID
	}
	file := func(p string) string {
		t.Helper()
		return e.want(e.call("GET", "/sets/shop/files/"+p+"?ref=main", dan, nil), 200).body["content"].(string)
	}
	type doc struct {
		Path, Stage string
		LastResult  string  `json:"last_result"`
		LastRun     *string `json:"last_run"`
	}
	docs := func(q string) map[string]doc {
		t.Helper()
		var out struct{ Docs []doc }
		json.Unmarshal([]byte(e.want(e.call("GET", "/docs?set=shop"+q, dan, nil), 200).raw), &out)
		m := map[string]doc{}
		for _, d := range out.Docs {
			m[d.Path] = d
		}
		return m
	}
	put := func(p, c string) map[string]any { return map[string]any{"op": "put", "path": p, "content": c} }
	e.want(e.call("POST", "/sets/shop/commits", dan, map[string]any{"branch": "main", "base_commit": head(), "message": "Work",
		"changes": []map[string]any{
			put("changes/add-search.md", "---\nstatus: proposed\n---\n\n# Add search\n\n## Affects\n\n[[design]]\n"),
			put("changes/old.md", "# Old change\n"),
			put("qa/checkout.md", "# Checkout QA\n\n## Covers\n\n[[spec/design]]\n\n## Runs\n\n- 2026-12-01 · fail · dan — card declined\n"),
		}}), 201)

	// The index has the stages (no status: proposed) and the last run.
	ds := docs("")
	if ds["changes/add-search.md"].Stage != "proposed" || ds["changes/old.md"].Stage != "proposed" || ds["spec/design.md"].Stage != "" {
		t.Fatalf("stages: %+v", ds)
	}
	if q := ds["qa/checkout.md"]; q.LastResult != "fail" || q.LastRun == nil || !strings.HasPrefix(*q.LastRun, "2026-12-01") {
		t.Fatalf("last run: %+v", q)
	}

	// Moving a change: the frontmatter changes on main; bad stages and paths refused.
	e.want(e.call("POST", "/sets/shop/change-stage", dan, map[string]any{"path": "changes/add-search.md", "stage": "in progress"}), 201)
	if c := file("changes/add-search.md"); !strings.HasPrefix(c, "---\nstatus: in-progress\n---\n") {
		t.Fatalf("stage in file: %q", c)
	}
	e.want(e.call("POST", "/sets/shop/change-stage", dan, map[string]any{"path": "changes/add-search.md", "stage": "shipped"}), 400)
	e.want(e.call("POST", "/sets/shop/change-stage", dan, map[string]any{"path": "spec/design.md", "stage": "done"}), 400)
	if ds := docs("&stage=in-progress"); len(ds) != 1 || ds["changes/add-search.md"].Stage != "in-progress" {
		t.Fatalf("by stage: %+v", ds)
	}
	// Refused while someone has uncommitted edits to it.
	e.want(e.call("PUT", "/sets/shop/drafts/file?branch=main&path=changes/old.md", dan, map[string]any{"content": "# Old!\n", "base_commit": head()}), 200)
	if r := e.want(e.call("POST", "/sets/shop/change-stage", dan, map[string]any{"path": "changes/old.md", "stage": "dropped"}), 409); r.body["conflict"] != "drafts" {
		t.Fatalf("drafts: %s", r.raw)
	}
	e.want(e.call("DELETE", "/sets/shop/drafts/file?branch=main&path=changes/old.md", dan, nil), 204)

	// A QA run is a line under Runs.
	e.want(e.call("POST", "/sets/shop/runs", dan, map[string]any{"path": "qa/checkout.md", "result": "pass", "note": "build 42\nall green"}), 201)
	c := file("qa/checkout.md")
	if !strings.Contains(c, "- 2026-12-01 · fail · dan — card declined\n- ") || !strings.HasSuffix(c, " · pass · dan — build 42 all green\n") {
		t.Fatalf("run in file: %q", c)
	}
	if q := docs("")["qa/checkout.md"]; q.LastResult != "pass" {
		t.Fatalf("last run after recording: %+v", q)
	}
	e.want(e.call("POST", "/sets/shop/runs", dan, map[string]any{"path": "qa/checkout.md", "result": "great"}), 400)

	// Coverage: design is covered by the checkout QA; the template test plan covers requirements.
	var cov struct {
		Spec []struct {
			Path      string
			CoveredBy []struct {
				Path       string
				LastResult string `json:"last_result"`
			} `json:"covered_by"`
		}
	}
	json.Unmarshal([]byte(e.want(e.call("GET", "/sets/shop/coverage", dan, nil), 200).raw), &cov)
	by := map[string][]string{}
	for _, s := range cov.Spec {
		for _, q := range s.CoveredBy {
			by[s.Path] = append(by[s.Path], q.Path+":"+q.LastResult)
		}
		if _, ok := by[s.Path]; !ok {
			by[s.Path] = nil
		}
	}
	if strings.Join(by["spec/design.md"], ",") != "qa/checkout.md:pass" || strings.Join(by["spec/requirements.md"], ",") != "qa/test-plan.md:" ||
		len(by["spec/overview.md"]) != 0 || len(by) != 3 {
		t.Fatalf("coverage: %+v", by)
	}

	// Not on a reviewed set's main.
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Reviewed", "slug": "rev", "editing": "reviewed"}), 201)
	e.want(e.call("POST", "/sets/rev/runs", dan, map[string]any{"path": "qa/test-plan.md", "result": "pass"}), 409)

	t.Run("MCP", func(t *testing.T) {
		c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp/docs",
			HTTPClient: &http.Client{Transport: bearer(e.token(public, "dan@example.com", "docs-write"))}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		call := func(name string, args map[string]any) string {
			t.Helper()
			r, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
			if err != nil {
				t.Fatal(err)
			}
			out := r.Content[0].(*mcp.TextContent).Text
			if r.IsError {
				t.Fatalf("%s: %s", name, out)
			}
			return out
		}
		call("set_change_status", map[string]any{"set": "shop", "path": "changes/add-search.md", "stage": "done"})
		call("record_qa_run", map[string]any{"set": "shop", "path": "qa/test-plan.md", "result": "partial", "note": "T-1 only"})
		if out := call("search", map[string]any{"set": "shop", "stage": "done"}); !strings.Contains(out, "changes/add-search.md") {
			t.Fatalf("search by stage: %s", out)
		}
		if out := call("qa_coverage", map[string]any{"set": "shop"}); !strings.Contains(out, `"last_result": "partial"`) {
			t.Fatalf("coverage: %s", out)
		}
	})
}
