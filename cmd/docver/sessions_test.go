package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bjerre-io/docver/internal/assets"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

// TestSessions: agent sessions (changes/agent-runs.md, Phase 1). Personal tokens,
// upload of a session's index and transcript, cost per message and per bead, links by
// claim and mention, redaction, and who may read what.
func TestSessions(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	backend := s3mem.New()
	s3 := httptest.NewServer(gofakes3.New(backend).Server())
	t.Cleanup(s3.Close)
	if err := backend.CreateBucket("docver-transcripts"); err != nil {
		t.Fatal(err)
	}
	st, err := assets.NewS3(s3.URL, "docver-transcripts", "key", "secret")
	if err != nil {
		t.Fatal(err)
	}
	e.s.Transcripts = st
	// Two beads docver knows (as the bead poll caches them).
	for _, q := range []string{
		`insert into bead_source (database) values ('tracker')`,
		`insert into bead (database, id, title, status, updated_at, seen_head) values ('tracker', 'tr-a', 'Parse', 'closed', now(), ''), ('tracker', 'tr-b', 'Ship', 'open', now(), '')`,
	} {
		if _, err := e.s.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	dan := e.token(audience, "dan@example.com", "docs", "docs-write")
	rita := e.token(audience, "rita@example.com", "docs")

	// Tokens: made signed in, shown once, listed without their value.
	tk := e.want(e.call("POST", "/tokens", dan, map[string]any{"name": "laptop"}), 201)
	pt, _ := tk.body["token"].(string)
	if !strings.HasPrefix(pt, "dvp_") || len(pt) < 40 {
		t.Fatalf("token: %s", tk.raw)
	}
	ls := e.want(e.call("GET", "/tokens", dan, nil), 200)
	if strings.Contains(ls.raw, pt) || !strings.Contains(ls.raw, `"laptop"`) {
		t.Fatalf("token list: %s", ls.raw)
	}
	// A personal token works on /sessions only, and can't make tokens.
	e.want(e.call("GET", "/sets", pt, nil), 401)
	e.want(e.call("GET", "/sessions", "dvp_nonsense", nil), 401)
	e.want(e.call("GET", "/sessions", "", nil), 401)

	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	at := func(min int) string { return t0.Add(time.Duration(min) * time.Minute).Format(time.RFC3339) }
	msg := func(min int, model string, in, out, cr int) map[string]any {
		return map[string]any{"at": at(min), "model": model, "input": in, "output": out, "cache_read": cr}
	}
	session := map[string]any{
		"id": "s-1", "agent": "claude-code", "repo": "docver", "started_at": at(0), "ended_at": at(60), "turns": 4,
		"messages": []any{
			msg(5, "claude-opus-5-5", 1_000_000, 0, 0),           // $4.00: tr-a alone
			msg(20, "claude-opus-5-5-20261101", 0, 100_000, 0),   // $2.00: tr-a and tr-b split
			msg(50, "claude-sonnet-5-5", 0, 0, 10_000_000),       // $1.00: tr-b alone
			map[string]any{"at": at(55), "model": "<synthetic>"}, // no tokens: free
		},
		"beads": []any{
			map[string]any{"bead_id": "tr-a", "how": "claim", "from_at": at(0), "to_at": at(30)},
			map[string]any{"bead_id": "tr-b", "how": "claim", "from_at": at(15)},
			map[string]any{"bead_id": "tr-zz", "how": "claim", "from_at": at(15)}, // unknown: dropped
		},
		"mentions": []string{"tr-a", "tr-b", "docver-web", "e2e-run"},
	}
	up := e.want(e.call("POST", "/sessions", pt, session), 200)
	if c := up.body["cost_usd"].(float64); math.Abs(c-7) > 1e-9 {
		t.Fatalf("session cost %v: %s", c, up.raw)
	}
	beadCost := map[string]float64{}
	for _, b := range up.body["beads"].([]any) {
		m := b.(map[string]any)
		if m["how"] != "claim" {
			t.Fatalf("a claimed bead is linked as %v: %s", m["how"], up.raw)
		}
		beadCost[m["bead_id"].(string)] = m["cost_usd"].(float64)
	}
	if len(beadCost) != 2 || math.Abs(beadCost["tr-a"]-5) > 1e-9 || math.Abs(beadCost["tr-b"]-2) > 1e-9 {
		t.Fatalf("bead costs %v", beadCost)
	}
	if fmt.Sprint(up.body["models"]) != "[claude-opus-5-5 claude-sonnet-5-5]" {
		t.Fatalf("models: %v", up.body["models"])
	}

	t.Run("unpriced model", func(t *testing.T) {
		r := e.want(e.call("POST", "/sessions", pt, map[string]any{"id": "s-x", "agent": "codex", "started_at": at(0),
			"messages": []any{msg(1, "gpt-9", 10, 10, 0)}, "mentions": []string{"tr-b"}}), 200)
		if _, has := r.body["cost_usd"]; has || fmt.Sprint(r.body["unpriced"]) != "[gpt-9]" {
			t.Fatalf("unpriced: %s", r.raw)
		}
		if b := r.body["beads"].([]any)[0].(map[string]any); b["how"] != "mention" || b["cost_usd"] != nil {
			t.Fatalf("a mention owns no cost: %v", b)
		}
	})
	t.Run("another user can't take the id", func(t *testing.T) {
		rt := e.want(e.call("POST", "/tokens", rita, map[string]any{"name": "rita's"}), 201).body["token"].(string)
		e.want(e.call("POST", "/sessions", rt, session), 409)
		// Rita's token sees only her sessions; signed in, she sees the index.
		if r := e.want(e.call("GET", "/sessions", rt, nil), 200); strings.Contains(r.raw, "s-1") {
			t.Fatalf("rita's token lists dan's sessions: %s", r.raw)
		}
		e.want(e.call("GET", "/sessions/s-1", rt, nil), 404)
		e.want(e.call("GET", "/sessions/s-1", rita, nil), 200)
	})

	// The transcript: redacted, searchable, read back as plain items by its owner only.
	jsonl := strings.Join([]string{
		`{"type":"user","timestamp":"2026-12-20T10:01:00Z","message":{"role":"user","content":"work tr-a, the ping is https://hc-ping.com/1234-abcd-5678"}}`,
		`{"type":"assistant","timestamp":"2026-12-20T10:02:00Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"Claiming the parser bead."},{"type":"tool_use","name":"Bash","input":{"command":"bd update tr-a --claim"}}]}}`,
		`{"type":"user","timestamp":"2026-12-20T10:02:05Z","message":{"role":"user","content":[{"type":"tool_result","content":"key AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ"}]}}`,
		`{"type":"api-request-blob","data":"ignored"}`,
	}, "\n")
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(jsonl))
	zw.Close()
	put := func(tok, id string, body []byte) int {
		req, _ := http.NewRequest("PUT", e.base+"/sessions/"+id+"/transcript", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/gzip")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		return r.StatusCode
	}
	if s := put(pt, "s-1", gz.Bytes()); s != 204 {
		t.Fatalf("transcript upload: %d", s)
	}
	if s := put(pt, "s-1", []byte("not gzip")); s != 400 {
		t.Fatalf("a body that isn't gzip: %d", s)
	}
	obj, err := backend.GetObject("docver-transcripts", strings.TrimPrefix(transcriptKeyOf(t, e, "s-1"), "/"), nil)
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := io.ReadAll(obj.Contents)
	zr, _ := gzip.NewReader(bytes.NewReader(stored))
	plain, _ := io.ReadAll(zr)
	if bytes.Contains(plain, []byte("1234-abcd")) || bytes.Contains(plain, []byte("AGE-SECRET-KEY-1Q")) || !bytes.Contains(plain, []byte("[redacted]")) {
		t.Fatalf("stored transcript isn't redacted: %s", plain)
	}
	tr := e.want(e.call("GET", "/sessions/s-1/transcript", pt, nil), 200)
	items := tr.body["items"].([]any)
	kinds := []string{}
	for _, it := range items {
		kinds = append(kinds, it.(map[string]any)["kind"].(string))
	}
	if fmt.Sprint(kinds) != "[text text tool_use tool_result]" || strings.Contains(tr.raw, "hmm") {
		t.Fatalf("transcript items %v: %s", kinds, tr.raw)
	}
	e.want(e.call("GET", "/sessions/s-1/transcript", rita, nil), 404) // not hers
	e.want(e.call("GET", "/sessions/s-1/transcript", dan, nil), 200)  // signed in, his

	t.Run("search, by bead, costs", func(t *testing.T) {
		if r := e.want(e.call("GET", "/sessions?q=parser", dan, nil), 200); !strings.Contains(r.raw, `"s-1"`) {
			t.Fatalf("search: %s", r.raw)
		}
		if r := e.want(e.call("GET", "/sessions?q=nothinglikethis", dan, nil), 200); strings.Contains(r.raw, `"s-1"`) {
			t.Fatalf("search matched: %s", r.raw)
		}
		r := e.want(e.call("GET", "/sessions?database=tracker&bead=tr-b", dan, nil), 200)
		ss := r.body["sessions"].([]any)
		if len(ss) != 2 { // s-1 (claim) and s-x (mention)
			t.Fatalf("tr-b's sessions: %s", r.raw)
		}
		c := e.want(e.call("GET", "/sessions/costs?database=tracker", dan, nil), 200)
		if !strings.Contains(c.raw, `{"bead_id":"tr-a","cost_usd":5,"sessions":1`) || !strings.Contains(c.raw, `{"bead_id":"tr-b","cost_usd":2,"sessions":2`) {
			t.Fatalf("costs: %s", c.raw)
		}
		e.want(e.call("GET", "/sessions/costs?database=tracker", pt, nil), 403)
	})

	t.Run("index-only", func(t *testing.T) {
		io := map[string]any{"id": "s-io", "agent": "claude-code", "repo": "app_deploy", "index_only": true, "started_at": at(0),
			"messages": []any{msg(1, "claude-opus-5-5", 1000, 1000, 0)}}
		e.want(e.call("POST", "/sessions", pt, io), 200)
		if s := put(pt, "s-io", gz.Bytes()); s != 409 {
			t.Fatalf("an index-only session took a transcript: %d", s)
		}
		e.want(e.call("GET", "/sessions/s-io/transcript", pt, nil), 404)
	})

	t.Run("revoked", func(t *testing.T) {
		id := int64(tk.body["id"].(float64))
		e.want(e.call("POST", fmt.Sprintf("/tokens/%d/revoke", id), dan, nil), 204)
		e.want(e.call("GET", "/sessions", pt, nil), 401)
	})

	t.Run("a year on", func(t *testing.T) {
		if _, err := e.s.DB.Exec(ctx, `update agent_session set started_at = now() - interval '400 days' where id = 's-1'`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.Housekeep(ctx); err != nil {
			t.Fatal(err)
		}
		r := e.want(e.call("GET", "/sessions/s-1", dan, nil), 200)
		if r.body["has_transcript"] != false || r.body["cost_usd"].(float64) != 7 || len(r.body["beads"].([]any)) != 2 {
			t.Fatalf("after a year: %s", r.raw)
		}
		e.want(e.call("GET", "/sessions/s-1/transcript", dan, nil), 404)
	})
}

func transcriptKeyOf(t *testing.T, e *testEnv, id string) string {
	var k string
	if err := e.s.DB.QueryRow(context.Background(), `select r2_key from agent_session where id = $1`, id).Scan(&k); err != nil {
		t.Fatal(err)
	}
	return k
}
