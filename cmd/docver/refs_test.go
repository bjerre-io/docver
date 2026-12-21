package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestRefs covers references into docver (docver:<set>/<path>[@<rev>][#<section>]):
// reading one section, resolving after a heading rename and a file move, changed_since,
// and section diffs with item matching, over the API and MCP.
func TestRefs(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	dan := e.token(audience, "dan@example.com", "docs-write")
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Shop", "slug": "shop"}), 201)
	head := func() string {
		t.Helper()
		b, err := e.bot.Branch(ctx, "design", "shop", "main")
		if err != nil {
			t.Fatal(err)
		}
		return b.Commit.ID
	}
	put := func(p, c string) map[string]any { return map[string]any{"op": "put", "path": p, "content": c} }
	del := func(p string) map[string]any { return map[string]any{"op": "delete", "path": p} }
	commit := func(msg string, changes ...map[string]any) string {
		t.Helper()
		e.want(e.call("POST", "/sets/shop/commits", dan, map[string]any{"branch": "main", "base_commit": head(), "message": msg, "changes": changes}), 201)
		return head()
	}
	resolve := func(ref, sha string) map[string]any {
		t.Helper()
		q := url.Values{"ref": {ref}}
		if sha != "" {
			q.Set("sha", sha)
		}
		return e.want(e.call("GET", "/resolve?"+q.Encode(), dan, nil), 200).body
	}

	v1 := "---\ndoc_type: note\ntitle: Caching\n---\n# Caching\n\n## Design\n\n### Renames\nFiles renamed in git are recorded at reindex and old paths resolve in references.\n\n" +
		"### Expiry\nEntries expire after an hour.\n\n## Plan\n\n* [ ] read_doc with section\n* [ ] resolve_ref with changed_since\n* [ ] copy as reference\n"
	sha1 := commit("Caching", put("spec/caching.md", v1))

	// One section, with its heading path.
	sec := e.want(e.call("GET", "/sets/shop/files/spec/caching.md?section=renames", dan, nil), 200).body
	if sec["heading"] != "Renames" || sec["content"] != "### Renames\nFiles renamed in git are recorded at reindex and old paths resolve in references.\n" ||
		strings.Join(toStrings(sec["heading_path"]), " > ") != "Caching > Design > Renames" {
		t.Fatalf("section: %v", sec)
	}
	if r := e.want(e.call("GET", "/sets/shop/files/spec/caching.md?section=nope", dan, nil), 404); !strings.Contains(r.raw, "expiry") {
		t.Fatalf("missing section lists the slugs: %s", r.raw)
	}

	r := resolve("docver:shop/spec/caching.md#renames", "")
	if r["section_found"] != true || r["section"] != "renames" || r["moved_from"] != nil ||
		r["url"] != "https://design.example/s/shop/view/spec/caching.md#renames" || r["commit"] != sha1 {
		t.Fatalf("resolve: %v", r)
	}

	// The heading is renamed and its text touched; Expiry is untouched; the plan changes.
	v2 := strings.Replace(v1, "### Renames\nFiles renamed in git are recorded at reindex and old paths",
		"### File renames\nFiles renamed in git are recorded at reindex, and old paths", 1)
	v2 = strings.Replace(v2, "* [ ] resolve_ref with changed_since\n* [ ] copy as reference\n",
		"* [x] resolve_ref with changed_since and heading re-anchoring\n* [ ] explicit anchors\n", 1)
	commit("Rename a heading", put("spec/caching.md", v2))
	r = resolve("docver:shop/spec/caching.md#renames", sha1)
	if r["section_found"] != true || r["section"] != "file-renames" || r["current"] != "docver:shop/spec/caching.md#file-renames" ||
		r["moved_from"].(map[string]any)["section"] != "renames" || r["changed_since"] != true {
		t.Fatalf("heading renamed: %v", r)
	}
	if r := resolve("docver:shop/spec/caching.md#expiry", sha1); r["changed_since"] != false || !strings.Contains(r["compare_url"].(string), "base="+sha1) {
		t.Fatalf("untouched section: %v", r)
	}
	// Without a base, the heading is found where it was last seen in the history.
	if r := resolve("docver:shop/spec/caching.md#renames", ""); r["section"] != "file-renames" {
		t.Fatalf("heading renamed, no base: %v", r)
	}
	if r := resolve("docver:shop/spec/caching.md#never-there", ""); r["section_found"] != false {
		t.Fatalf("missing heading: %v", r)
	}

	// The file moves: old references and diffs follow it.
	commit("Move", del("spec/caching.md"), put("spec/cache.md", v2))
	r = resolve("docver:shop/spec/caching.md#expiry", sha1)
	if r["path"] != "spec/cache.md" || r["moved_from"].(map[string]any)["path"] != "spec/caching.md" || r["changed_since"] != false ||
		r["current"] != "docver:shop/spec/cache.md#expiry" {
		t.Fatalf("file moved: %v", r)
	}
	if r := resolve("docver:shop/spec/caching.md@"+sha1+"#renames", ""); r["path"] != "spec/caching.md" || r["section"] != "renames" {
		t.Fatalf("pinned to the old commit: %v", r)
	}

	var d struct {
		Path, Diff, Found string
		BasePath          string `json:"base_path"`
		Changed           bool
		Items             []struct {
			Change     string
			Base, Head *struct{ Text string }
		}
	}
	raw := e.want(e.call("GET", "/sets/shop/section-diff?path=spec/caching.md&section=plan&base="+sha1, dan, nil), 200).raw
	json.Unmarshal([]byte(raw), &d)
	got := []string{}
	for _, it := range d.Items {
		switch {
		case it.Base != nil && it.Head != nil:
			got = append(got, it.Change+":"+it.Base.Text)
		case it.Base != nil:
			got = append(got, it.Change+":"+it.Base.Text)
		default:
			got = append(got, it.Change+":"+it.Head.Text)
		}
	}
	if d.Path != "spec/cache.md" || d.BasePath != "spec/caching.md" || !d.Changed || d.Found != "both" ||
		strings.Join(got, "|") != "kept:read_doc with section|edited:resolve_ref with changed_since|removed:copy as reference|added:explicit anchors" {
		t.Fatalf("section diff: %s", raw)
	}

	// Bad references.
	e.want(e.call("GET", "/resolve?ref="+url.QueryEscape("shop/spec/cache.md"), dan, nil), 400)
	e.want(e.call("GET", "/resolve?ref="+url.QueryEscape("docver:nope/spec/cache.md"), dan, nil), 404)
	e.want(e.call("GET", "/resolve?ref="+url.QueryEscape("docver:shop/spec/never.md"), dan, nil), 404)

	t.Run("MCP", func(t *testing.T) {
		c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp/docs",
			HTTPClient: &http.Client{Transport: bearer(e.token(public, "dan@example.com", "docs"))}}, nil)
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
		if out := call("read_doc", map[string]any{"set": "shop", "path": "spec/cache.md", "section": "expiry"}); !strings.Contains(out, "Caching > Design > Expiry") ||
			!strings.HasSuffix(out, "### Expiry\nEntries expire after an hour.\n") {
			t.Fatalf("read_doc section: %s", out)
		}
		if out := call("resolve_ref", map[string]any{"ref": "docver:shop/spec/caching.md#renames", "sha": sha1}); !strings.Contains(out, `"section": "file-renames"`) ||
			!strings.Contains(out, `"changed_since": true`) {
			t.Fatalf("resolve_ref: %s", out)
		}
		if out := call("section_diff", map[string]any{"set": "shop", "path": "spec/cache.md", "section": "renames", "base": sha1}); !strings.Contains(out, `"head_section": "file-renames"`) ||
			!strings.Contains(out, "+### File renames") {
			t.Fatalf("section_diff: %s", out)
		}
		p, err := s.GetPrompt(ctx, &mcp.GetPromptParams{Name: "bead_workflow", Arguments: map[string]string{"bead": "dv-a1b"}})
		if err != nil {
			t.Fatal(err)
		}
		if txt := p.Messages[0].Content.(*mcp.TextContent).Text; !strings.Contains(txt, "resolve_ref(ref=spec_id, sha=docver_sha)") || !strings.HasSuffix(txt, "Start with bead dv-a1b.") {
			t.Fatalf("prompt: %s", txt)
		}
	})
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}
