package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestComments covers comment threads: anchored to quoted text, replies, resolving
// (writers, or the thread's own author), listing by document and open ones, and the
// MCP tools.
func TestComments(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept")
	rita := e.token(audience, "rita@example.com", "docs")
	sam := e.token(audience, "sam@example.com", "docs")
	nobody := e.token(audience, "nora@example.com")
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Shop", "slug": "shop"}), 201)

	type thread struct {
		ID                          int64
		Author, Body, Quote, Path   string
		Prefix, Suffix, Commit, Set string
		Line                        *int
		ResolvedAt                  *string `json:"resolved_at"`
		ResolvedBy                  string  `json:"resolved_by"`
		Replies                     []struct{ Author, Body string }
	}
	parse := func(raw string) thread {
		var th thread
		if err := json.Unmarshal([]byte(raw), &th); err != nil {
			t.Fatal(err)
		}
		return th
	}
	list := func(q string) []thread {
		t.Helper()
		var out struct{ Threads []thread }
		json.Unmarshal([]byte(e.want(e.call("GET", "/comments"+q, rita, nil), 200).raw), &out)
		return out.Threads
	}

	line := 7
	th := parse(e.want(e.call("POST", "/sets/shop/comments", rita, map[string]any{
		"path": "spec/design.md", "quote": "  ships them  ", "prefix": strings.Repeat("x", 100) + "takes orders and ",
		"suffix": ".", "line": line, "commit": "abc123", "body": "Ships how?",
	}), 201).raw)
	if th.Author != "rita" || th.Quote != "ships them" || len([]rune(th.Prefix)) != 64 || !strings.HasSuffix(th.Prefix, "takes orders and ") ||
		th.Line == nil || *th.Line != 7 || th.Commit != "abc123" || th.Set != "shop" || len(th.Replies) != 0 {
		t.Fatalf("thread: %+v", th)
	}
	whole := parse(e.want(e.call("POST", "/sets/shop/comments", sam, map[string]any{"path": "spec/overview.md", "body": "Looks good overall."}), 201).raw)

	t.Run("checks", func(t *testing.T) {
		e.want(e.call("POST", "/sets/shop/comments", nobody, map[string]any{"path": "spec/design.md", "body": "hi"}), 403)
		e.want(e.call("POST", "/sets/shop/comments", rita, map[string]any{"path": "spec/design.md", "body": "  "}), 400)
		e.want(e.call("POST", "/sets/shop/comments", rita, map[string]any{"path": "../x.md", "body": "hi"}), 400)
		e.want(e.call("POST", "/sets/nope/comments", rita, map[string]any{"path": "spec/design.md", "body": "hi"}), 404)
		e.want(e.call("POST", "/comments/999999/replies", rita, map[string]any{"body": "hi"}), 404)
	})

	t.Run("reply and resolve", func(t *testing.T) {
		r := parse(e.want(e.call("POST", fmt.Sprintf("/comments/%d/replies", th.ID), dan, map[string]any{"body": "By courier; added a section."}), 201).raw)
		if len(r.Replies) != 1 || r.Replies[0].Author != "dan" {
			t.Fatalf("reply: %+v", r)
		}
		// sam may not resolve rita's thread; rita (its author) and dan (a writer) may.
		e.want(e.call("POST", fmt.Sprintf("/comments/%d/resolve", th.ID), sam, map[string]any{}), 403)
		r = parse(e.want(e.call("POST", fmt.Sprintf("/comments/%d/resolve", th.ID), rita, map[string]any{}), 200).raw)
		if r.ResolvedAt == nil || r.ResolvedBy != "rita" {
			t.Fatalf("resolve: %+v", r)
		}
		if open := list("?open=true"); len(open) != 1 || open[0].ID != whole.ID {
			t.Fatalf("open: %+v", open)
		}
		// A reply reopens the thread.
		r = parse(e.want(e.call("POST", fmt.Sprintf("/comments/%d/replies", th.ID), sam, map[string]any{"body": "Which courier?"}), 201).raw)
		if r.ResolvedAt != nil || len(r.Replies) != 2 {
			t.Fatalf("reopened: %+v", r)
		}
		r = parse(e.want(e.call("POST", fmt.Sprintf("/comments/%d/resolve", whole.ID), dan, map[string]any{}), 200).raw)
		r = parse(e.want(e.call("POST", fmt.Sprintf("/comments/%d/resolve", whole.ID), dan, map[string]any{"resolved": false}), 200).raw)
		if r.ResolvedAt != nil {
			t.Fatalf("reopen: %+v", r)
		}
	})

	t.Run("lists", func(t *testing.T) {
		if ts := list("?set=shop&path=spec/design.md"); len(ts) != 1 || ts[0].ID != th.ID || len(ts[0].Replies) != 2 {
			t.Fatalf("by doc: %+v", ts)
		}
		if ts := list(""); len(ts) != 2 || ts[0].ID != whole.ID {
			t.Fatalf("all, newest first: %+v", ts)
		}
	})

	t.Run("MCP", func(t *testing.T) {
		c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp/docs",
			HTTPClient: &http.Client{Transport: bearer(e.token(public, "dan@example.com", "docs-write"))}}, nil)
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
		out, isErr := text(s.CallTool(ctx, &mcp.CallToolParams{Name: "list_comments", Arguments: map[string]any{"set": "shop", "open": true}}))
		if isErr || !strings.Contains(out, "Which courier?") {
			t.Fatalf("list: %s", out)
		}
		out, isErr = text(s.CallTool(ctx, &mcp.CallToolParams{Name: "comment_on_doc", Arguments: map[string]any{"set": "shop", "path": "spec/design.md", "quote": "Checkout", "body": "Needs a QA doc."}}))
		if isErr || !strings.Contains(out, `"via": "mcp"`) {
			t.Fatalf("comment: %s", out)
		}
		out, isErr = text(s.CallTool(ctx, &mcp.CallToolParams{Name: "reply_comment", Arguments: map[string]any{"thread": th.ID, "body": "Courier: any."}}))
		if isErr {
			t.Fatalf("reply: %s", out)
		}
		out, isErr = text(s.CallTool(ctx, &mcp.CallToolParams{Name: "resolve_comment", Arguments: map[string]any{"thread": th.ID}}))
		if isErr || !strings.Contains(out, `"resolved_by": "dan"`) {
			t.Fatalf("resolve: %s", out)
		}
	})
}
