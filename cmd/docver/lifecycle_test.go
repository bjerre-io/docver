package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestLifecycle runs changes from branch to acceptance against a real Forgejo:
// commits with conflict checks, lint, review rounds, reviews (independent and the
// author's own), the acceptance gates, the squash merge and tag, updating a branch,
// abandoning, stage tags, and the MCP write tools.
func TestLifecycle(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept") // accepter
	eve := e.token(audience, "eve@example.com", "docs-write")                // writer only
	set := "/sets/billing"

	e.want(e.call("POST", "/sets", eve, map[string]any{"editing": "reviewed", "kind": "project", "title": "Billing", "slug": "billing"}), 201)

	change := func(n string) resp {
		t.Helper()
		return e.want(e.call("GET", set+"/changes/"+n, dan, nil), 200)
	}
	gate := func(r resp, name string) map[string]any {
		t.Helper()
		for _, g := range r.body["gates"].([]any) {
			if g := g.(map[string]any); g["gate"] == name {
				return g
			}
		}
		t.Fatalf("no gate %s: %s", name, r.raw)
		return nil
	}
	head := func(r resp) string { return r.body["head_sha"].(string) }
	blob := func(ref, path string) string {
		t.Helper()
		f := e.want(e.call("GET", set+"/files/"+path+"?ref="+ref, eve, nil), 200)
		return f.body["blob_sha"].(string)
	}

	t.Run("change 1 starts blocked on approvals and rounds", func(t *testing.T) {
		c := change("1")
		if c.body["acceptable"] != false || gate(c, "approvals")["ok"] != false || gate(c, "rounds")["ok"] != false {
			t.Fatalf("gates: %s", c.raw)
		}
		if gate(c, "mergeable")["ok"] != true || gate(c, "lint")["ok"] != true {
			t.Fatalf("template should be mergeable and lint-clean: %s", c.raw)
		}
	})

	var h1 string
	t.Run("commits: conflicts are detected, main is refused", func(t *testing.T) {
		base := head(change("1"))
		ov := "---\ndoc_type: overview\ntitle: Billing\n---\n# Billing\n\nSee [[design]] and [[requirements]].\n"
		r := e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "feature/initial", "base_commit": base, "message": "Overview text",
			"changes": []map[string]any{{"op": "put", "path": "spec/overview.md", "content": ov, "blob_sha": blob("feature/initial", "spec/overview.md")}}}), 201)
		if r.body["change"] != float64(1) {
			t.Fatalf("commit: %s", r.raw)
		}
		h1 = r.body["commit"].(string)
		// From the old base, touching another file: fine (spec/overview.md isn't touched).
		e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "feature/initial", "base_commit": base, "message": "Notes",
			"changes": []map[string]any{{"op": "put", "path": "notes/meeting.md", "content": "Plain notes, not a document.\n"}}}), 201)
		// From the old base, touching spec/overview.md: conflict, with the head and the path.
		r = e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "feature/initial", "base_commit": base, "message": "Stale",
			"changes": []map[string]any{{"op": "put", "path": "spec/overview.md", "content": "x"}}}), 409)
		if r.body["conflict"] != "file-changed" || !strings.Contains(r.raw, "spec/overview.md") || r.body["head"] == base {
			t.Fatalf("conflict: %s", r.raw)
		}
		// A blob the branch no longer has: conflict too.
		cur := head(change("1"))
		r = e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "feature/initial", "base_commit": cur, "message": "Stale blob",
			"changes": []map[string]any{{"op": "put", "path": "spec/overview.md", "content": "x", "blob_sha": "0000000000000000000000000000000000000000"}}}), 409)
		r = e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "main", "base_commit": cur, "message": "No",
			"changes": []map[string]any{{"op": "put", "path": "x.md", "content": "x"}}}), 409)
		if r.body["conflict"] != "main" {
			t.Fatalf("main: %s", r.raw)
		}
		e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "feature/initial", "base_commit": cur, "message": "Bad op",
			"changes": []map[string]any{{"op": "chmod", "path": "x.md"}}}), 400)
		e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "feature/initial", "base_commit": cur, "message": "Escape",
			"changes": []map[string]any{{"op": "put", "path": "../x.md", "content": "x"}}}), 400)
	})

	t.Run("lint finds broken links and duplicate doc types", func(t *testing.T) {
		cur := head(change("1"))
		bad := "---\ndoc_type: design\ntitle: Second design\n---\nSee [[nowhere]]. Write `[[example]]` for a link.\n\n```mermaid\nflowchart LR\n  a[[subroutine]] --> b\n```\n"
		e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "feature/initial", "base_commit": cur, "message": "Bad doc",
			"changes": []map[string]any{{"op": "put", "path": "design-2.md", "content": bad},
				{"op": "put", "path": "design-3.md", "content": "---\ndoc_type: design\ntitle: Third\n---\n"},
				// In a space, several designs are fine.
				{"op": "put", "path": "spec/design-4.md", "content": "---\ndoc_type: design\ntitle: Fourth\n---\n"}}}), 201)
		l := gate(change("1"), "lint")
		d := l["detail"].(string)
		if l["ok"] != false || !strings.Contains(d, "[[nowhere]]") || !strings.Contains(d, `doc_type "design" is also design-2.md`) || strings.Contains(d, "design-4") || strings.Contains(d, "subroutine") || strings.Contains(d, "example") {
			t.Fatalf("lint: %v", l)
		}
		e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "feature/initial", "base_commit": head(change("1")), "message": "Drop it",
			"changes": []map[string]any{{"op": "delete", "path": "design-2.md"}, {"op": "delete", "path": "design-3.md"}, {"op": "delete", "path": "spec/design-4.md"}}}), 201)
		if l := gate(change("1"), "lint"); l["ok"] != true {
			t.Fatalf("lint after the fix: %v", l)
		}
	})

	t.Run("review rounds", func(t *testing.T) {
		r := e.want(e.call("POST", set+"/changes/1/rounds", eve, map[string]any{"note": "First look"}), 201)
		if r.body["state"] != "in_review" || len(r.body["round_list"].([]any)) != 1 {
			t.Fatalf("round: %s", r.raw)
		}
		rd := r.body["round_list"].([]any)[0].(map[string]any)
		if rd["tag"] != "review/1.1" || rd["submitted_by"] != "eve" {
			t.Fatalf("round 1: %v", rd)
		}
		r = e.want(e.call("POST", set+"/changes/1/rounds", eve, map[string]any{}), 409)
		if r.body["conflict"] != "no-new-commits" {
			t.Fatalf("second round without commits: %s", r.raw)
		}
		tags, _ := e.bot.Tags(ctx, "design", "billing")
		if len(tags) != 1 || tags[0].Name != "review/1.1" || !strings.Contains(tags[0].Message, "Submitted-by: eve") {
			t.Fatalf("tags: %+v", tags)
		}
	})

	t.Run("comments and reviews", func(t *testing.T) {
		c := change("1")
		e.want(e.call("POST", set+"/changes/1/comments", eve, map[string]any{"path": "spec/overview.md", "line": 7, "body": "Link the test plan too?"}), 201)
		r := e.want(e.call("POST", set+"/changes/1/reviews", eve, map[string]any{"verdict": "approve", "head_sha": head(c)}), 403)
		if r.body["gate"] != "docs-accept" {
			t.Fatalf("writer approving: %s", r.raw)
		}
		r = e.want(e.call("POST", set+"/changes/1/reviews", dan, map[string]any{"verdict": "approve", "head_sha": h1}), 409)
		if r.body["conflict"] != "stale-head" {
			t.Fatalf("approving an old head: %s", r.raw)
		}
		r = e.want(e.call("POST", set+"/changes/1/reviews", dan, map[string]any{"verdict": "request_changes", "body": "Fill in the requirements", "head_sha": head(c)}), 201)
		if r.body["state"] != "changes_requested" || !strings.Contains(gate(r, "approvals")["detail"].(string), "changes requested by dan") {
			t.Fatalf("request changes: %s", r.raw)
		}
		r = e.want(e.call("POST", set+"/changes/1/reviews", dan, map[string]any{"verdict": "approve", "body": "Good", "head_sha": head(c)}), 201)
		if r.body["state"] != "approved" || r.body["acceptable"] != true {
			t.Fatalf("approve: %s", r.raw)
		}
		// dan isn't the author: Forgejo has a real approval.
		var reviews []map[string]any
		if err := e.bot.Raw(ctx, "GET", "/repos/design/billing/pulls/1/reviews", nil, &reviews); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(reviews, func(r map[string]any) bool { return r["state"] == "APPROVED" }) {
			t.Fatalf("Forgejo reviews: %v", reviews)
		}
	})

	t.Run("accept: caller, head, then merge and tag", func(t *testing.T) {
		c := change("1")
		r := e.want(e.call("POST", set+"/changes/1/accept", eve, map[string]any{"head_sha": head(c)}), 403)
		if r.body["gate"] != "docs-accept" {
			t.Fatalf("writer accepting: %s", r.raw)
		}
		r = e.want(e.call("POST", set+"/changes/1/accept", dan, map[string]any{"head_sha": h1}), 409)
		if r.body["conflict"] != "stale-head" {
			t.Fatalf("accept with an old head: %s", r.raw)
		}
		r = e.want(e.call("POST", set+"/changes/1/accept", dan, map[string]any{"head_sha": head(c), "message": "First baseline"}, "Idempotency-Key", "acc1"), 200)
		if r.body["tag"] != "accepted/1" || r.body["self_accepted"] != false || r.body["stage"] != "baseline" || r.body["accepted_by"] != "dan" {
			t.Fatalf("accept: %s", r.raw)
		}
		merge := r.body["merge_commit"].(string)
		cs, err := e.bot.Commits(ctx, "design", "billing", "main", "", 1)
		if err != nil || cs[0].SHA != merge || !strings.Contains(cs[0].Message, "Accepted-by: dan") || !strings.Contains(cs[0].Message, "Reviewed-by: dan") {
			t.Fatalf("main head: %+v %v", cs, err)
		}
		if _, err := e.bot.Branch(ctx, "design", "billing", "feature/initial"); err == nil {
			t.Fatal("feature/initial is still there")
		}
		mt := e.want(e.call("GET", set+"/tree", eve, nil), 200)
		if len(mt.body["files"].([]any)) < 5 {
			t.Fatalf("main after acceptance: %s", mt.raw)
		}
		e.want(e.call("POST", set+"/changes/1/accept", dan, map[string]any{"head_sha": head(c)}), 409) // closed now
		// The tag's webhook arrives after docver recorded it; dan stays the actor.
		var last string
		eventually(t, "accepted/1 in the timeline", func() bool {
			tl := e.call("GET", set+"/timeline", eve, nil)
			last = tl.raw
			return strings.Contains(tl.raw, `"tag":"accepted/1"`) && strings.Contains(tl.raw, `"actor":"dan"`)
		}, &last)
	})

	t.Run("self-review, stale approvals and the rounds gate", func(t *testing.T) {
		r := e.want(e.call("POST", set+"/branches", dan, map[string]any{"type": "feature", "slug": "retry-limits"}), 201)
		ch := r.body["change"].(map[string]any)
		if ch["number"] != float64(2) || ch["title"] != "Retry limits" || ch["state"] != "draft" {
			t.Fatalf("start branch: %s", r.raw)
		}
		e.want(e.call("POST", set+"/branches", dan, map[string]any{"type": "feature", "slug": "retry-limits"}), 409)
		e.want(e.call("POST", set+"/branches", dan, map[string]any{"type": "hotfix", "slug": "x"}), 400)
		// A branch for later, started from main before change 2 is accepted.
		e.want(e.call("POST", set+"/branches", eve, map[string]any{"type": "fix", "slug": "typo", "title": "Typo"}), 201)

		base := r.body["branch"].(map[string]any)["head"].(string)
		req := "---\ndoc_type: requirements\ntitle: Requirements\n---\n# Requirements\n\n- Retry at most 3 times.\n"
		e.want(e.call("POST", set+"/commits", dan, map[string]any{"branch": "feature/retry-limits", "base_commit": base, "message": "Retry limit",
			"changes": []map[string]any{{"op": "put", "path": "spec/requirements.md", "content": req, "blob_sha": blob("main", "spec/requirements.md")}}}), 201)
		c := change("2")
		r = e.want(e.call("POST", set+"/changes/2/reviews", dan, map[string]any{"verdict": "approve", "head_sha": head(c)}), 201)
		if r.body["state"] != "approved" {
			t.Fatalf("self-approval: %s", r.raw)
		}
		// Forgejo refuses an author's approval; docver posts it as a comment.
		var reviews []map[string]any
		e.bot.Raw(ctx, "GET", "/repos/design/billing/pulls/2/reviews", nil, &reviews)
		if len(reviews) != 1 || reviews[0]["state"] != "COMMENT" || !strings.Contains(reviews[0]["body"].(string), "the author's own verdict") {
			t.Fatalf("Forgejo review of the author's approval: %v", reviews)
		}
		// New commits make the approval stale.
		e.want(e.call("POST", set+"/commits", dan, map[string]any{"branch": "feature/retry-limits", "base_commit": head(c), "message": "Backoff",
			"changes": []map[string]any{{"op": "put", "path": "spec/requirements.md", "content": req + "- Back off exponentially.\n"}}}), 201)
		c = change("2")
		if c.body["state"] != "in_review" || !strings.Contains(gate(c, "approvals")["detail"].(string), "stale") {
			t.Fatalf("after a new commit: %s", c.raw)
		}
		e.want(e.call("POST", set+"/changes/2/reviews", dan, map[string]any{"verdict": "approve", "head_sha": head(c)}), 201)
		r = e.want(e.call("POST", set+"/changes/2/accept", dan, map[string]any{"head_sha": head(c)}), 409)
		if r.body["gate"] != "rounds" {
			t.Fatalf("accept without a round: %s", r.raw)
		}
		e.want(e.call("POST", set+"/changes/2/rounds", dan, map[string]any{}), 201)
		r = e.want(e.call("POST", set+"/changes/2/accept", dan, map[string]any{"head_sha": head(c)}), 200)
		if r.body["self_accepted"] != true || r.body["tag"] != "accepted/2" {
			t.Fatalf("self-accept: %s", r.raw)
		}
	})

	t.Run("update a branch from main, then abandon it", func(t *testing.T) {
		r := e.want(e.call("POST", set+"/branches/fix/typo/update", eve, nil), 200)
		f := e.want(e.call("GET", set+"/files/spec/requirements.md?ref=fix/typo", eve, nil), 200)
		if !strings.Contains(f.body["content"].(string), "Back off") {
			t.Fatalf("fix/typo doesn't have main's change: %s", r.raw)
		}
		e.want(e.call("POST", set+"/branches/fix/nope/update", eve, nil), 409)
		e.want(e.call("POST", set+"/changes/3/abandon", eve, map[string]any{}), 400)
		r = e.want(e.call("POST", set+"/changes/3/abandon", eve, map[string]any{"reason": "Not needed"}), 200)
		if r.body["state"] != "abandoned" {
			t.Fatalf("abandon: %s", r.raw)
		}
		pr, err := e.bot.Pull(ctx, "design", "billing", 3)
		if err != nil || pr.State != "closed" {
			t.Fatalf("PR 3: %+v %v", pr, err)
		}
		if _, err := e.bot.Branch(ctx, "design", "billing", "fix/typo"); err != nil {
			t.Fatalf("the abandoned branch should stay: %v", err)
		}
	})

	t.Run("stages", func(t *testing.T) {
		mainHead, err := e.bot.ResolveRef(ctx, "design", "billing", "main")
		if err != nil {
			t.Fatal(err)
		}
		e.want(e.call("POST", set+"/stages", eve, map[string]any{"stage": "pqa", "commit": mainHead}), 403)
		r := e.want(e.call("POST", set+"/stages", dan, map[string]any{"stage": "final", "commit": mainHead}), 409)
		if r.body["gate"] != "not-pqa" {
			t.Fatalf("final before pqa: %s", r.raw)
		}
		r = e.want(e.call("POST", set+"/stages", dan, map[string]any{"stage": "pqa", "commit": h1}), 409)
		if r.body["conflict"] != "stale-head" {
			t.Fatalf("pqa on an old commit: %s", r.raw)
		}
		r = e.want(e.call("POST", set+"/stages", dan, map[string]any{"stage": "pqa", "commit": mainHead, "note": "Ready for PQA"}), 201)
		if r.body["stage"] != "pqa" || r.body["latest_tags"].(map[string]any)["pqa"] != "pqa/1" {
			t.Fatalf("pqa: %s", r.raw)
		}
		r = e.want(e.call("POST", set+"/stages", dan, map[string]any{"stage": "final", "commit": mainHead}), 201)
		if r.body["stage"] != "final" || r.body["latest_tags"].(map[string]any)["final"] != "final/1" {
			t.Fatalf("final: %s", r.raw)
		}
	})

	t.Run("mcp write tools", func(t *testing.T) {
		c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp/docs",
			HTTPClient: &http.Client{Transport: bearer(e.token(public, "eve@example.com", "docs-write"))}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		call := func(name string, args map[string]any) (string, bool) {
			t.Helper()
			r, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
			if err != nil {
				t.Fatal(err)
			}
			return r.Content[0].(*mcp.TextContent).Text, r.IsError
		}
		out, isErr := call("start_branch", map[string]any{"set": "billing", "type": "feature", "slug": "reopen"})
		if isErr || !strings.Contains(out, `"number": 4`) {
			t.Fatalf("start_branch: %s", out)
		}
		base := head(change("4"))
		out, isErr = call("write_docs", map[string]any{"set": "billing", "branch": "feature/reopen", "base_commit": base, "message": "Test plan",
			"changes": []map[string]any{{"op": "put", "path": "qa/test-plan.md", "content": "---\ndoc_type: test-plan\ntitle: Test plan\n---\n# Test plan\n\n1. Retry three times.\n"}}})
		if isErr || !strings.Contains(out, `"change": 4`) {
			t.Fatalf("write_docs: %s", out)
		}
		cs, _ := e.bot.Commits(ctx, "design", "billing", "feature/reopen", "", 1)
		if len(cs) == 0 || cs[0].Login != "eve" || !strings.Contains(cs[0].Message, "Via: mcp (test-client)") {
			t.Fatalf("MCP commit: %+v", cs)
		}
		out, isErr = call("write_docs", map[string]any{"set": "billing", "branch": "main", "base_commit": base, "message": "x",
			"changes": []map[string]any{{"op": "put", "path": "x.md", "content": "x"}}})
		if !isErr || !strings.Contains(out, "main") {
			t.Fatalf("write_docs to main: %s", out)
		}
		out, isErr = call("submit_round", map[string]any{"set": "billing", "number": 4, "note": "Please check"})
		if isErr || !strings.Contains(out, "review/4.1") {
			t.Fatalf("submit_round: %s", out)
		}
		out, isErr = call("comment", map[string]any{"set": "billing", "number": 4, "path": "qa/test-plan.md", "line": 6, "body": "Add a timeout case"})
		if isErr {
			t.Fatalf("comment: %s", out)
		}
		// Accepting a change reopens the set from final to baseline.
		c4 := change("4")
		e.want(e.call("POST", set+"/changes/4/reviews", dan, map[string]any{"verdict": "approve", "head_sha": head(c4)}), 201)
		r := e.want(e.call("POST", set+"/changes/4/accept", dan, map[string]any{"head_sha": head(c4)}), 200)
		if r.body["stage"] != "baseline" {
			t.Fatalf("reopened: %s", r.raw)
		}
	})
}
