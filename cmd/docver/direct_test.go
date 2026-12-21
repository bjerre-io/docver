package main

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bjerre-io/docver/internal/fjtest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestDirectEditing covers sets edited in place: the templates land on main, commits
// and drafts go to main through the bot with the person as author, autosave works on
// main, nobody pushes to main around docver, and a reviewed set still refuses main.
func TestDirectEditing(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept")
	eve := e.token(audience, "eve@example.com", "docs-write")
	set := "/sets/library"
	head := func() string {
		t.Helper()
		b, err := e.bot.Branch(ctx, "design", "library", "main")
		if err != nil {
			t.Fatal(err)
		}
		return b.Commit.ID
	}
	blob := func(p string) string {
		t.Helper()
		return e.want(e.call("GET", set+"/files/"+p+"?ref=main", dan, nil), 200).body["blob_sha"].(string)
	}
	last := func() (login, msg string) {
		t.Helper()
		cs, err := e.bot.Commits(ctx, "design", "library", "main", "", 1)
		if err != nil {
			t.Fatal(err)
		}
		return cs[0].Login, cs[0].Message
	}

	t.Run("a new set is edited in place", func(t *testing.T) {
		r := e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Library", "slug": "library"}), 201)
		if open, _ := r.body["open_changes"].([]any); len(open) != 0 {
			t.Fatalf("a direct set opened a change: %s", r.raw)
		}
		tree := e.want(e.call("GET", set+"/tree", dan, nil), 200)
		if n := len(tree.body["files"].([]any)); n != 5 {
			t.Fatalf("main has %d files: %s", n, tree.raw)
		}
		if login, msg := last(); login != "dan" || !strings.HasPrefix(msg, "Create from template") {
			t.Fatalf("template commit: %s %q", login, msg)
		}
		if _, err := e.bot.Branch(ctx, "design", "library", "feature/initial"); err == nil {
			t.Fatal("a direct set has feature/initial")
		}
	})

	t.Run("commit to main as the author", func(t *testing.T) {
		h := head()
		ov := "---\ndoc_type: overview\ntitle: Library\n---\n# Library\n\nSee [[design]].\n"
		e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "main", "base_commit": h, "message": "Overview",
			"changes": []map[string]any{{"op": "put", "path": "spec/overview.md", "content": ov, "blob_sha": blob("spec/overview.md")}}}), 201)
		if login, msg := last(); login != "eve" || !strings.HasPrefix(msg, "Overview") {
			t.Fatalf("commit on main: %s %q", login, msg)
		}
		// A stale blob is still a conflict on main.
		r := e.want(e.call("POST", set+"/commits", dan, map[string]any{"branch": "main", "base_commit": h, "message": "Stale",
			"changes": []map[string]any{{"op": "put", "path": "spec/overview.md", "content": "x", "blob_sha": "0000000000000000000000000000000000000000"}}}), 409)
		if r.body["conflict"] != "file-changed" {
			t.Fatalf("stale: %s", r.raw)
		}
	})

	t.Run("drafts and autosave on main", func(t *testing.T) {
		file := set + "/drafts/file?" + url.Values{"branch": {"main"}, "path": {"spec/design.md"}}.Encode()
		text := "---\ndoc_type: design\ntitle: Library\n---\n# Design\n\nTyped in place.\n"
		e.want(e.call("PUT", file, dan, map[string]any{"content": text, "base_commit": head(), "base_blob_sha": blob("spec/design.md")}), 200)
		if _, err := e.s.DB.Exec(ctx, `update draft set updated_at = now() - interval '11 minutes'`); err != nil {
			t.Fatal(err)
		}
		if n, err := e.s.Autosave(ctx); err != nil || n != 1 {
			t.Fatalf("autosave: %d %v", n, err)
		}
		if login, msg := last(); login != "dan" || !strings.HasPrefix(msg, "Autosave: spec/design.md") {
			t.Fatalf("autosave on main: %s %q", login, msg)
		}
		f := e.want(e.call("GET", set+"/files/spec/design.md?ref=main", dan, nil), 200)
		if f.body["content"] != text {
			t.Fatalf("spec/design.md on main: %s", f.raw)
		}
	})

	t.Run("MCP writes main", func(t *testing.T) {
		c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp/docs",
			HTTPClient: &http.Client{Transport: bearer(e.token(public, "dan@example.com", "docs-write"))}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "write_docs", Arguments: map[string]any{"set": "library", "branch": "main",
			"base_commit": head(), "message": "Notes from Claude",
			"changes": []map[string]any{{"op": "put", "path": "research/caching.md", "content": "# Caching\n\nFindings.\n"}}}})
		if err != nil || res.IsError {
			t.Fatalf("write_docs: %v %+v", err, res)
		}
		if login, msg := last(); login != "dan" || !strings.Contains(msg, "Via: mcp (test-client)") {
			t.Fatalf("MCP commit: %s %q", login, msg)
		}
	})

	t.Run("nobody pushes to main around docver", func(t *testing.T) {
		dir := t.TempDir()
		tok := e.fj.UserToken(t, "dan")
		u := strings.Replace(e.fj.URL, "http://", "http://dan:"+tok+"@", 1) + "/design/library.git"
		fjtest.Git(t, dir, "clone", "-q", u, "r")
		r := dir + "/r"
		fjtest.Git(t, r, "commit", "-q", "--allow-empty", "-m", "sneak")
		out := fjtest.GitFails(t, r, "push", "-q", "origin", "main")
		if !strings.Contains(strings.ToLower(out), "protected") {
			t.Fatalf("push to main: %s", out)
		}
	})

	t.Run("a reviewed set refuses main", func(t *testing.T) {
		e.want(e.call("POST", "/sets", dan, map[string]any{"editing": "reviewed", "kind": "fix", "title": "Signed off", "slug": "signed"}), 201)
		b, err := e.bot.Branch(ctx, "design", "signed", "main")
		if err != nil {
			t.Fatal(err)
		}
		r := e.want(e.call("POST", "/sets/signed/commits", dan, map[string]any{"branch": "main", "base_commit": b.Commit.ID, "message": "No",
			"changes": []map[string]any{{"op": "put", "path": "x.md", "content": "x"}}}), 409)
		if r.body["conflict"] != "main" {
			t.Fatalf("reviewed main: %s", r.raw)
		}
		e.want(e.call("PUT", "/sets/signed/drafts/file?branch=main&path=x.md", dan, map[string]any{"content": "x", "base_commit": b.Commit.ID}), 409)
	})

	t.Run("setup again keeps the protection", func(t *testing.T) {
		if err := e.s.Setup(ctx); err != nil {
			t.Fatal(err)
		}
		e.want(e.call("POST", set+"/commits", dan, map[string]any{"branch": "main", "base_commit": head(), "message": "After setup",
			"changes": []map[string]any{{"op": "put", "path": "notes/after.md", "content": "ok\n"}}}), 201)
	})

	t.Run("setup adopts a direct set's open first change into main", func(t *testing.T) {
		// A set made before editing in place: its documents are on feature/initial.
		if _, err := e.s.DB.Exec(ctx, `update doc_set set policy = '{}' where slug = 'signed'`); err != nil {
			t.Fatal(err)
		}
		e.want(e.call("GET", "/sets/signed/files/problem.md?ref=main", dan, nil), 404)
		if err := e.s.Setup(ctx); err != nil {
			t.Fatal(err)
		}
		e.want(e.call("GET", "/sets/signed/files/problem.md?ref=main", dan, nil), 200)
		if r := e.want(e.call("GET", "/sets/signed/changes/1", dan, nil), 200); r.body["state"] != "accepted" {
			t.Fatalf("change 1: %s", r.raw)
		}
		// Once is enough: setup again changes nothing.
		if err := e.s.Setup(ctx); err != nil {
			t.Fatal(err)
		}
	})
}
