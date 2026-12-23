package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bjerre-io/docver/internal/fjtest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestEvents covers the change signal (changes/live-updates.md, 1 and 2): commits
// through the API and the MCP and a git push to a branch, comments and drafts each
// give events; no cursor starts from now; a cursor past what is kept, or more than 200
// events, resets.
func TestEvents(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept")
	eve := e.token(audience, "eve@example.com", "docs-write")
	rita := e.token(audience, "rita@example.com", "docs")
	nobody := e.token(audience, "nora@example.com")
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Shop", "slug": "shop"}), 201)

	type event struct {
		ID                         int64
		Kind, Branch, Head, Author string
		Via, Database, At          string
		Paths                      []string
	}
	type list struct {
		Cursor int64
		Events []event
		Reset  bool
	}
	get := func(q string) list {
		t.Helper()
		var l list
		r := e.want(e.call("GET", "/sets/shop/events"+q, rita, nil), 200)
		if err := json.Unmarshal([]byte(r.raw), &l); err != nil {
			t.Fatal(err)
		}
		if l.Events == nil {
			t.Fatalf("events is always a list: %s", r.raw)
		}
		return l
	}
	head := func() string {
		t.Helper()
		b, err := e.bot.Branch(ctx, "design", "shop", "main")
		if err != nil {
			t.Fatal(err)
		}
		return b.Commit.ID
	}
	// since waits until the events after cursor have n of kind, and returns them.
	since := func(cursor int64, kind string, n int) []event {
		t.Helper()
		var got []event
		var last string
		eventually(t, fmt.Sprintf("%d %s events", n, kind), func() bool {
			got = nil
			for _, ev := range get(fmt.Sprintf("?after=%d", cursor)).Events {
				if ev.Kind == kind {
					got = append(got, ev)
				}
			}
			last = fmt.Sprintf("%+v", got)
			return len(got) == n
		}, &last)
		return got
	}

	start := get("")
	if len(start.Events) != 0 || start.Reset {
		t.Fatalf("no cursor: %+v", start)
	}
	e.want(e.call("GET", "/sets/shop/events", nobody, nil), 403)
	e.want(e.call("GET", "/sets/nope/events", rita, nil), 404)
	e.want(e.call("GET", "/sets/shop/events?after=x", rita, nil), 400)

	t.Run("a commit through the API", func(t *testing.T) {
		c := e.want(e.call("POST", "/sets/shop/commits", eve, map[string]any{"branch": "main", "base_commit": head(), "message": "Notes",
			"changes": []map[string]any{{"op": "put", "path": "research/notes.md", "content": "# Notes\n"}, {"op": "put", "path": "img/a.txt", "content": "a"}}}), 201)
		sha := c.body["commit"].(string)
		// The webhook and reindex see the same commit; it stays one event, docver's.
		evs := since(start.Cursor, "commit", 1)
		ev := evs[0]
		if ev.Branch != "main" || ev.Head != sha || ev.Author != "eve" || ev.Via != "web" ||
			!slices.Equal(ev.Paths, []string{"img/a.txt", "research/notes.md"}) || ev.At == "" {
			t.Fatalf("commit event: %+v", ev)
		}
		next := get(fmt.Sprintf("?after=%d", ev.ID))
		if next.Cursor < ev.ID {
			t.Fatalf("cursor after the event: %+v", next)
		}
	})

	t.Run("a commit through the MCP", func(t *testing.T) {
		from := get("").Cursor
		c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp/docs",
			HTTPClient: &http.Client{Transport: bearer(e.token(public, "dan@example.com", "docs-write"))}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "write_docs", Arguments: map[string]any{"set": "shop", "branch": "main",
			"base_commit": head(), "message": "From Claude",
			"changes": []map[string]any{{"op": "put", "path": "research/claude.md", "content": "# Claude\n"}}}})
		if err != nil || res.IsError {
			t.Fatalf("write_docs: %v %+v", err, res)
		}
		ev := since(from, "commit", 1)[0]
		if ev.Head != head() || ev.Author != "dan" || ev.Via != "mcp" || !slices.Equal(ev.Paths, []string{"research/claude.md"}) {
			t.Fatalf("MCP commit event: %+v", ev)
		}
	})

	t.Run("a git push to a branch", func(t *testing.T) {
		e.want(e.call("POST", "/sets/shop/branches", dan, map[string]any{"type": "feature", "slug": "caching", "open_change": false}), 201)
		from := get("").Cursor
		dir := t.TempDir()
		u := strings.Replace(e.fj.URL, "http://", "http://dan:"+e.fj.UserToken(t, "dan")+"@", 1) + "/design/shop.git"
		fjtest.Git(t, dir, "clone", "-q", "-b", "feature/caching", u, "r")
		r := dir + "/r"
		if err := os.WriteFile(r+"/caching.md", []byte("# Caching\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		fjtest.Git(t, r, "add", "caching.md")
		fjtest.Git(t, r, "-c", "user.name=Dan", "-c", "user.email=dan@example.com", "commit", "-q", "-m", "By hand")
		fjtest.Git(t, r, "push", "-q", "origin", "feature/caching")
		ev := since(from, "commit", 1)[0]
		if ev.Branch != "feature/caching" || ev.Via != "git" || ev.Author != "dan" || !slices.Equal(ev.Paths, []string{"caching.md"}) {
			t.Fatalf("push event: %+v", ev)
		}
	})

	t.Run("comments", func(t *testing.T) {
		from := get("").Cursor
		r := e.want(e.call("POST", "/sets/shop/comments", rita, map[string]any{"path": "spec/design.md", "body": "Why?"}), 201)
		id := int64(r.body["id"].(float64))
		e.want(e.call("POST", fmt.Sprintf("/comments/%d/replies", id), dan, map[string]any{"body": "Because."}), 201)
		e.want(e.call("POST", fmt.Sprintf("/comments/%d/resolve", id), dan, map[string]any{}), 200)
		evs := since(from, "comments", 3)
		if evs[0].Author != "rita" || evs[1].Author != "dan" || !slices.Equal(evs[2].Paths, []string{"spec/design.md"}) || evs[0].Via != "web" {
			t.Fatalf("comment events: %+v", evs)
		}
	})

	t.Run("drafts", func(t *testing.T) {
		from := get("").Cursor
		file := "/sets/shop/drafts/file?" + url.Values{"branch": {"main"}, "path": {"spec/design.md"}}.Encode()
		blob := e.want(e.call("GET", "/sets/shop/files/spec/design.md?ref=main", dan, nil), 200).body["blob_sha"].(string)
		d := e.want(e.call("PUT", file, dan, map[string]any{"content": "# Design\n\nOne.\n", "base_commit": head(), "base_blob_sha": blob}), 200)
		// Saved again at once: no second event (a save is throttled; creating isn't).
		e.want(e.call("PUT", file, dan, map[string]any{"content": "# Design\n\nTwo.\n", "base_commit": head(), "base_blob_sha": blob}, "If-Match", d.header.Get("ETag")), 200)
		e.want(e.call("DELETE", file, dan, nil), 204)
		evs := since(from, "drafts", 2)
		for _, ev := range evs {
			if ev.Author != "dan" || ev.Branch != "main" || !slices.Equal(ev.Paths, []string{"spec/design.md"}) {
				t.Fatalf("draft events: %+v", evs)
			}
		}
	})

	t.Run("reset", func(t *testing.T) {
		now := get("")
		if l := get(fmt.Sprintf("?after=%d", now.Cursor+5)); !l.Reset || l.Cursor != now.Cursor {
			t.Fatalf("a cursor from the future: %+v", l)
		}
		// Everything up to the API commit is over 24 h old and deleted by housekeeping:
		// the start cursor is past what is kept.
		if _, err := e.s.DB.Exec(ctx, `update set_event set at = now() - interval '25 hours' where id <= (select min(id) from set_event where doc_set_id = (select id from doc_set where slug = 'shop'))`); err != nil {
			t.Fatal(err)
		}
		if n, err := e.s.Housekeep(ctx); err != nil || n == 0 {
			t.Fatalf("housekeeping: %d %v", n, err)
		}
		if l := get(fmt.Sprintf("?after=%d", start.Cursor)); !l.Reset || l.Cursor != now.Cursor || len(l.Events) != 0 {
			t.Fatalf("a cursor past what is kept: %+v", l)
		}
		if l := get(fmt.Sprintf("?after=%d", now.Cursor)); l.Reset || len(l.Events) != 0 {
			t.Fatalf("a current cursor: %+v", l)
		}
		// More than 200 events since the cursor.
		if _, err := e.s.DB.Exec(ctx, `insert into set_event (doc_set_id, kind, author)
			select (select id from doc_set where slug = 'shop'), 'comments', 'bot' from generate_series(1, 201)`); err != nil {
			t.Fatal(err)
		}
		var first, top int64
		if err := e.s.DB.QueryRow(ctx, `select min(id), max(id) from set_event where author = 'bot'`).Scan(&first, &top); err != nil {
			t.Fatal(err)
		}
		l := get(fmt.Sprintf("?after=%d", first-1))
		if !l.Reset || l.Cursor != top || len(l.Events) != 0 {
			t.Fatalf("over 200 events: cursor %d reset %v (%d events)", l.Cursor, l.Reset, len(l.Events))
		}
		if l := get(fmt.Sprintf("?after=%d", first)); l.Reset || len(l.Events) != 200 || l.Cursor != top || l.Events[0].ID <= first {
			t.Fatalf("200 events: reset %v, %d events", l.Reset, len(l.Events))
		}
	})
}
