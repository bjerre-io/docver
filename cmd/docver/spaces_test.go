package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

// TestSpaces covers the four spaces: new sets start in them, and an older set's
// documents are organized into them (plan, refusals, apply), with links still working.
func TestSpaces(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept")
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Old", "slug": "old"}), 201)
	head := func() string {
		t.Helper()
		b, err := e.bot.Branch(ctx, "design", "old", "main")
		if err != nil {
			t.Fatal(err)
		}
		return b.Commit.ID
	}
	paths := func() []string {
		t.Helper()
		var out []string
		for _, f := range e.want(e.call("GET", "/sets/old/tree?ref=main", dan, nil), 200).body["files"].([]any) {
			out = append(out, f.(map[string]any)["path"].(string))
		}
		return out
	}
	if ps := paths(); !slices.Contains(ps, "spec/overview.md") || !slices.Contains(ps, "qa/test-plan.md") {
		t.Fatalf("a new set starts in the spaces: %v", ps)
	}

	// Documents laid out the old way: at the top, and in other folders.
	put := func(p, c string) map[string]any { return map[string]any{"op": "put", "path": p, "content": c} }
	e.want(e.call("POST", "/sets/old/commits", dan, map[string]any{"branch": "main", "base_commit": head(), "message": "The old layout",
		"changes": []map[string]any{
			put("api-design.md", "---\ndoc_type: design\ntitle: API\n---\n# API\n\nSee [[platform/hosting]].\n"),
			put("platform/hosting.md", "# Hosting\n"),
			put("test-steps.md", "---\ndoc_type: qa\ntitle: Steps\n---\n# Steps\n"),
			put("caching.md", "---\ndoc_type: research\ntitle: Caching\n---\n# Caching\n"),
			put("spec/hosting.md", "# Taken\n"), // a move onto it is left out
			put("hosting.md", "# Top hosting\n"),
		}}), 201)

	var plan struct {
		Commit string
		Moves  []struct{ From, To string }
	}
	json.Unmarshal([]byte(e.want(e.call("GET", "/sets/old/organize", dan, nil), 200).raw), &plan)
	got := map[string]string{}
	for _, m := range plan.Moves {
		got[m.From] = m.To
	}
	want := map[string]string{"api-design.md": "spec/api-design.md", "platform/hosting.md": "spec/platform/hosting.md",
		"test-steps.md": "qa/test-steps.md", "caching.md": "research/caching.md"}
	for f, to := range want {
		if got[f] != to {
			t.Fatalf("plan %s → %q, want %q: %+v", f, got[f], to, plan.Moves)
		}
	}
	if _, ok := got["hosting.md"]; ok || len(got) != len(want) {
		t.Fatalf("plan: %+v", plan.Moves)
	}

	// Refused: uncommitted edits to a file it moves; a stale plan; a reviewed set.
	e.want(e.call("PUT", "/sets/old/drafts/file?branch=main&path=caching.md", dan, map[string]any{"content": "# Caching!\n", "base_commit": plan.Commit}), 200)
	if r := e.want(e.call("POST", "/sets/old/organize", dan, map[string]any{"commit": plan.Commit}), 409); r.body["conflict"] != "drafts" {
		t.Fatalf("drafts: %s", r.raw)
	}
	e.want(e.call("DELETE", "/sets/old/drafts/file?branch=main&path=caching.md", dan, nil), 204)
	e.want(e.call("POST", "/sets/old/organize", dan, map[string]any{"commit": "0000000"}), 409)
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Reviewed", "slug": "rev", "editing": "reviewed"}), 201)
	e.want(e.call("GET", "/sets/rev/organize", dan, nil), 409)

	e.want(e.call("POST", "/sets/old/organize", dan, map[string]any{"commit": plan.Commit}), 201)
	ps := paths()
	for _, to := range want {
		if !slices.Contains(ps, to) {
			t.Fatalf("%s missing after organize: %v", to, ps)
		}
	}
	// [[platform/hosting]] still finds spec/platform/hosting.md.
	var bl struct{ Backlinks []struct{ Path string } }
	json.Unmarshal([]byte(e.want(e.call("GET", "/sets/old/backlinks?path=spec/platform/hosting.md", dan, nil), 200).raw), &bl)
	if len(bl.Backlinks) != 1 || bl.Backlinks[0].Path != "spec/api-design.md" {
		t.Fatalf("backlinks after organize: %+v", bl)
	}
}
