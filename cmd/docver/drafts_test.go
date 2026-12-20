package main

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestDrafts covers persistent edits: saving with If-Match versions, status against the
// branch, committing (with silent rebase and conflicts), drafts committed before a
// review round, the unsaved-drafts warning, and server-side autosave.
func TestDrafts(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept")
	eve := e.token(audience, "eve@example.com", "docs-write")
	set := "/sets/notes"
	e.want(e.call("POST", "/sets", dan, map[string]any{"editing": "reviewed", "kind": "fix", "title": "Notes", "slug": "notes"}), 201)
	br := "feature/initial"
	file := func(p string) string {
		return set + "/drafts/file?" + url.Values{"branch": {br}, "path": {p}}.Encode()
	}
	headOf := func() string {
		t.Helper()
		b, err := e.bot.Branch(ctx, "design", "notes", br)
		if err != nil {
			t.Fatal(err)
		}
		return b.Commit.ID
	}
	blobOf := func(p string) string {
		t.Helper()
		f := e.want(e.call("GET", set+"/files/"+p+"?ref="+br, dan, nil), 200)
		return f.body["blob_sha"].(string)
	}

	h0 := headOf()
	problemBlob := blobOf("problem.md")
	text := "---\ndoc_type: problem\ntitle: Notes\n---\n# Problem\n\nDraft one.\n"

	t.Run("save, version, reload", func(t *testing.T) {
		e.want(e.call("GET", file("problem.md"), dan, nil), 404)
		r := e.want(e.call("PUT", file("problem.md"), dan, map[string]any{"content": text, "base_commit": h0, "base_blob_sha": problemBlob}), 200)
		if r.header.Get("ETag") != `"1"` || r.body["version"] != float64(1) {
			t.Fatalf("first save: %v %s", r.header, r.raw)
		}
		// A second tab that never loaded the draft can't overwrite it.
		r = e.want(e.call("PUT", file("problem.md"), dan, map[string]any{"content": "other tab", "base_commit": h0, "base_blob_sha": problemBlob}), 412)
		if r.body["conflict"] != "draft-version" || r.body["version"] != float64(1) {
			t.Fatalf("second tab: %s", r.raw)
		}
		text += "More.\n"
		e.want(e.call("PUT", file("problem.md"), dan, map[string]any{"content": text, "base_commit": h0, "base_blob_sha": problemBlob}, "If-Match", `"1"`), 200)
		e.want(e.call("PUT", file("problem.md"), dan, map[string]any{"content": "stale tab", "base_commit": h0, "base_blob_sha": problemBlob}, "If-Match", `"1"`), 412)
		g := e.want(e.call("GET", file("problem.md"), dan, nil), 200)
		if g.body["content"] != text || g.body["version"] != float64(2) || g.body["status"] != "clean" || g.header.Get("ETag") != `"2"` {
			t.Fatalf("read back: %s", g.raw)
		}
		// Drafts are per person; never on main.
		e.want(e.call("GET", file("problem.md"), eve, nil), 404)
		e.want(e.call("PUT", set+"/drafts/file?branch=main&path=x.md", dan, map[string]any{"content": "x", "base_commit": h0}), 409)
		e.want(e.call("PUT", file("../x.md"), dan, map[string]any{"content": "x", "base_commit": h0}), 400)
		// A new file and a deletion.
		e.want(e.call("PUT", file("notes/new.md"), dan, map[string]any{"content": "New notes.\n", "base_commit": h0}), 200)
		e.want(e.call("PUT", file("verification.md"), dan, map[string]any{"content": nil, "base_commit": h0, "base_blob_sha": blobOf("verification.md")}), 200)
		l := e.want(e.call("GET", set+"/drafts?branch="+br, eve, nil), 200)
		others := l.body["others"].([]any)
		if len(l.body["mine"].([]any)) != 0 || len(others) != 1 || len(others[0].(map[string]any)["paths"].([]any)) != 3 {
			t.Fatalf("eve's view: %s", l.raw)
		}
		c := e.want(e.call("GET", set+"/changes/1", dan, nil), 200)
		if !strings.Contains(c.raw, `"unsaved_drafts":[{"username":"dan"`) {
			t.Fatalf("unsaved drafts warning: %s", c.raw)
		}
	})

	t.Run("commit drafts: a moved branch rebases untouched files, conflicts on touched ones", func(t *testing.T) {
		// eve commits to fix.md (not in dan's drafts): dan's drafts rebase silently.
		e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": br, "base_commit": headOf(), "message": "Eve's fix",
			"changes": []map[string]any{{"op": "put", "path": "fix.md", "content": "---\ndoc_type: fix\ntitle: Fix\n---\n# Fix\n\nEve.\n", "blob_sha": blobOf("fix.md")}}}), 201)
		r := e.want(e.call("POST", set+"/drafts/commit", dan, map[string]any{"branch": br, "message": "My edits", "paths": []string{"problem.md", "notes/new.md"}}), 201)
		if len(r.body["committed"].([]any)) != 2 {
			t.Fatalf("commit drafts: %s", r.raw)
		}
		cs, _ := e.bot.Commits(ctx, "design", "notes", br, "", 1)
		if cs[0].Login != "dan" || !strings.HasPrefix(cs[0].Message, "My edits") {
			t.Fatalf("commit: %+v", cs[0])
		}
		l := e.want(e.call("GET", set+"/drafts?branch="+br, dan, nil), 200)
		if mine := l.body["mine"].([]any); len(mine) != 1 || mine[0].(map[string]any)["path"] != "verification.md" {
			t.Fatalf("left over: %s", l.raw)
		}
		// eve edits root-cause.md while dan has a draft of it: dan's draft conflicts.
		e.want(e.call("PUT", file("root-cause.md"), dan, map[string]any{"content": "---\ndoc_type: root-cause\ntitle: RC\n---\nDan's\n", "base_commit": headOf(), "base_blob_sha": blobOf("root-cause.md")}), 200)
		e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": br, "base_commit": headOf(), "message": "Eve's RC",
			"changes": []map[string]any{{"op": "put", "path": "root-cause.md", "content": "---\ndoc_type: root-cause\ntitle: RC\n---\nEve's\n"}}}), 201)
		g := e.want(e.call("GET", file("root-cause.md"), dan, nil), 200)
		if g.body["status"] != "conflict" {
			t.Fatalf("status: %s", g.raw)
		}
		r = e.want(e.call("POST", set+"/drafts/commit", dan, map[string]any{"branch": br}), 409)
		if !strings.Contains(r.raw, "root-cause.md") {
			t.Fatalf("conflict: %s", r.raw)
		}
		// dan merges: saves the draft on top of eve's version; then it commits.
		e.want(e.call("PUT", file("root-cause.md"), dan, map[string]any{"content": "---\ndoc_type: root-cause\ntitle: RC\n---\nEve's and Dan's\n", "base_commit": headOf(), "base_blob_sha": blobOf("root-cause.md")}, "If-Match", `"1"`), 200)
		r = e.want(e.call("POST", set+"/drafts/commit", dan, map[string]any{"branch": br, "paths": []string{"root-cause.md"}}), 201)
		f := e.want(e.call("GET", set+"/files/root-cause.md?ref="+br, dan, nil), 200)
		if !strings.Contains(f.body["content"].(string), "Eve's and Dan's") {
			t.Fatalf("merged: %s", f.raw)
		}
	})

	t.Run("a review round commits the submitter's drafts first", func(t *testing.T) {
		r := e.want(e.call("POST", set+"/changes/1/rounds", dan, map[string]any{}), 201)
		if !strings.Contains(r.raw, "review/1.1") {
			t.Fatalf("round: %s", r.raw)
		}
		if _, err := e.bot.File(ctx, "design", "notes", "verification.md", br); err == nil {
			t.Fatal("the deletion draft wasn't committed before the round")
		}
		l := e.want(e.call("GET", set+"/drafts?branch="+br, dan, nil), 200)
		if len(l.body["mine"].([]any)) != 0 {
			t.Fatalf("drafts left: %s", l.raw)
		}
	})

	t.Run("autosave commits idle drafts as their owner", func(t *testing.T) {
		e.want(e.call("PUT", file("problem.md"), eve, map[string]any{"content": text + "Eve was here.\n", "base_commit": headOf(), "base_blob_sha": blobOf("problem.md")}), 200)
		if n, err := e.s.Autosave(ctx); err != nil || n != 0 {
			t.Fatalf("autosave of a fresh draft: %d %v", n, err)
		}
		if _, err := e.s.DB.Exec(ctx, `update draft set updated_at = now() - interval '11 minutes'`); err != nil {
			t.Fatal(err)
		}
		if n, err := e.s.Autosave(ctx); err != nil || n != 1 {
			t.Fatalf("autosave: %d %v", n, err)
		}
		cs, _ := e.bot.Commits(ctx, "design", "notes", br, "", 1)
		if cs[0].Login != "eve" || !strings.HasPrefix(cs[0].Message, "Autosave: problem.md") {
			t.Fatalf("autosave commit: %+v", cs[0])
		}
		var left int
		e.s.DB.QueryRow(ctx, `select count(*) from draft`).Scan(&left)
		if left != 0 {
			t.Fatalf("%d drafts left after autosave", left)
		}
	})

	t.Run("MCP read_doc can return my draft", func(t *testing.T) {
		e.want(e.call("PUT", file("fix.md"), dan, map[string]any{"content": "my unsaved words\n", "base_commit": headOf(), "base_blob_sha": blobOf("fix.md")}), 200)
		c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp/docs",
			HTTPClient: &http.Client{Transport: bearer(e.token(public, "dan@example.com", "docs-write"))}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		read := func(args map[string]any) string {
			r, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "read_doc", Arguments: args})
			if err != nil || r.IsError {
				t.Fatalf("read_doc: %v %v", err, r)
			}
			return r.Content[0].(*mcp.TextContent).Text
		}
		if out := read(map[string]any{"set": "notes", "path": "fix.md", "ref": br, "include_my_draft": true}); !strings.Contains(out, "my unsaved words") || !strings.Contains(out, "my draft") {
			t.Fatalf("with draft: %s", out)
		}
		if out := read(map[string]any{"set": "notes", "path": "fix.md", "ref": br}); strings.Contains(out, "my unsaved words") {
			t.Fatalf("without draft: %s", out)
		}
		if out := read(map[string]any{"set": "notes", "path": "problem.md", "ref": br, "include_my_draft": true}); !strings.Contains(out, "Eve was here") {
			t.Fatalf("no draft falls back to the branch: %s", out)
		}
	})
}
