package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/bjerre-io/docver/internal/assets"
	"github.com/bjerre-io/docver/internal/beads"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

// TestDevServer is a backend for working on the web app, not a test: with
// DOCVER_DEVSERVER=<file> it starts Postgres, Forgejo and docver, makes the set "demo",
// writes the API's URL and tokens (an hour) to the file, and runs until the file is
// removed or two hours pass.
//
//	DOCVER_DEVSERVER=/tmp/docver-dev.json go test ./cmd/docver -run TestDevServer -timeout 3h
func TestDevServer(t *testing.T) {
	out := os.Getenv("DOCVER_DEVSERVER")
	if out == "" {
		t.Skip("set DOCVER_DEVSERVER=<file> to run a development backend")
	}
	e := setupEnv(t)
	backend := s3mem.New()
	s3 := httptest.NewServer(gofakes3.New(backend).Server())
	t.Cleanup(s3.Close)
	if err := backend.CreateBucket("docver-assets"); err != nil {
		t.Fatal(err)
	}
	st, err := assets.NewS3(s3.URL, "docver-assets", "key", "secret")
	if err != nil {
		t.Fatal(err)
	}
	e.s.Assets = st
	e.s.Cfg.AssetBase = "http://localhost:5173/a/"

	dan := e.token(audience, "dan@example.com", "docs", "docs-write", "docs-accept")
	e.want(e.call("POST", "/sets", dan, map[string]any{"editing": "reviewed", "kind": "project", "title": "Demo project", "slug": "demo", "design": []int{142}}), 201)
	// The demo set as the editor's tests expect it (docver-web e2e/editor.spec.ts):
	// change 1 accepted (accepted/1, from the template), then a branch feature/caching
	// with change 2 open on it. Eve writes, Dan reviews and accepts.
	eve := e.token(audience, "eve@example.com", "docs", "docs-write")
	{
		const set = "/sets/demo"
		c := e.want(e.call("GET", set+"/changes/1", dan, nil), 200)
		f := e.want(e.call("GET", set+"/files/spec/overview.md?ref=feature/initial", eve, nil), 200)
		r := e.want(e.call("POST", set+"/commits", eve, map[string]any{"branch": "feature/initial", "base_commit": c.body["head_sha"], "message": "Overview",
			"changes": []map[string]any{{"op": "put", "path": "spec/overview.md", "content": f.body["content"].(string) + "\nThe demo project, for working on the web app.\n", "blob_sha": f.body["blob_sha"]}}}), 201)
		head := r.body["commit"]
		e.want(e.call("POST", set+"/changes/1/rounds", eve, map[string]any{"note": "First look"}), 201)
		e.want(e.call("POST", set+"/changes/1/reviews", dan, map[string]any{"verdict": "approve", "head_sha": head}), 201)
		e.want(e.call("POST", set+"/changes/1/accept", dan, map[string]any{"head_sha": head, "message": "First baseline"}), 200)
		e.want(e.call("POST", set+"/branches", dan, map[string]any{"type": "feature", "slug": "caching", "title": "Caching"}), 201)
	}
	// A set edited in place (direct): main is the document.
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Library", "slug": "library"}), 201)

	// Beads pointing into the library set, as docver caches them from Dolt (the dev
	// backend has no Dolt): spec/design.md's Checkout section and the whole document,
	// and one of the same database pointing nowhere (the set scope lists it).
	ctx := context.Background()
	for _, q := range []string{
		`insert into bead_source (database, head, read_at, checked_at, prefix) values ('docver', 'devhead', now(), now(), 'dv')`,
		`insert into bead (database, id, title, status, priority, issue_type, assignee, ready, updated_at, seen_head) values
			('docver', 'dv-pay', 'Take payments', 'in_progress', 1, 'task', 'dan', false, now(), 'devhead'),
			('docver', 'dv-ref', 'Refunds', 'open', 2, 'task', '', true, now(), 'devhead'),
			('docver', 'dv-card', 'Card form', 'closed', 2, 'task', '', false, now(), 'devhead'),
			('docver', 'dv-doc', 'Write the library design', 'closed', 2, 'task', '', false, now(), 'devhead'),
			('docver', 'dv-loose', 'Tidy the build', 'open', 3, 'chore', '', true, now(), 'devhead'),
			('docver', 'dv-epic', 'Payments', 'open', 1, 'epic', '', false, now(), 'devhead')`,
		`update bead set parent = 'dv-epic' where id in ('dv-pay', 'dv-ref', 'dv-card')`,
		`insert into bead_dep (database, from_id, to_id, type) values ('docver', 'dv-pay', 'dv-epic', 'parent-child'),
			('docver', 'dv-ref', 'dv-epic', 'parent-child'), ('docver', 'dv-card', 'dv-epic', 'parent-child')`,
		`insert into bead_dep (database, from_id, to_id, type) values ('docver', 'dv-ref', 'dv-pay', 'blocks'), ('docver', 'dv-pay', 'dv-loose', 'blocks')`,
		`update bead set description = 'Refund a payment, whole or in part.', labels = '{payments}' where id = 'dv-ref'`,
		`insert into bead_ref (database, bead_id, doc_set_id, ref, path, section, heading, item, docver_sha, role, drift)
			select 'docver', b.id, d.id, 'docver:library/spec/design.md' || b.sec, 'spec/design.md', b.slug, b.heading, b.item, 'abc', b.role, b.drift
			from doc_set d, (values ('dv-pay', '#checkout', 'checkout', 'Checkout', '', 'spec', 'current'),
				('dv-ref', '#checkout', 'checkout', 'Checkout', '', 'spec', 'changed'),
				('dv-card', '#checkout', 'checkout', 'Checkout', 'card form', 'source', 'current'),
				('dv-doc', '', '', '', '', 'spec', 'current')) as b(id, sec, slug, heading, item, role, drift)
			where d.slug = 'library'`,
	} {
		if _, err := e.s.DB.Exec(ctx, q); err != nil {
			t.Fatalf("seed beads: %v", err)
		}
	}

	// Real beads for the bead gateway (docver-web's board writing tests), when dolt
	// and bd are on PATH: the set "tracker", whose docver.yaml names the Dolt database
	// tracker_beads, with three beads dan made with bd. The library set's beads above
	// stay as seeded: their database isn't on this Dolt server.
	_, errDolt := exec.LookPath("dolt")
	_, errBd := exec.LookPath("bd")
	if errDolt == nil && errBd == nil {
		port, _ := startDolt(t, "tracker_beads")
		e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Tracker", "slug": "tracker"}), 201)
		mb, err := e.bot.Branch(ctx, "design", "tracker", "main")
		if err != nil {
			t.Fatal(err)
		}
		base := mb.Commit.ID
		planned := e.want(e.call("POST", "/sets/tracker/commits", dan, map[string]any{"branch": "main", "base_commit": base, "message": "Plan and beads",
			"changes": []map[string]any{
				{"op": "put", "path": "spec/plan.md", "content": "---\ndoc_type: spec\ntitle: Plan\n---\n# Plan\n\n## Parser\nRead the input.\n\n## Release\nShip it.\n"},
				{"op": "put", "path": "docver.yaml", "content": "beads:\n  - database: tracker_beads\n    prefix: tr\n"}}}), 201)
		var pc struct{ Commit string }
		json.Unmarshal([]byte(planned.raw), &pc)
		ws := t.TempDir()
		bd := func(args ...string) {
			t.Helper()
			cmd := exec.Command("bd", args...)
			cmd.Dir, cmd.Env = ws, append(os.Environ(), "HOME="+ws, "BEADS_DOLT_PASSWORD=danpw", "BEADS_ACTOR=dan")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("bd %v: %v\n%s", args, err, out)
			}
		}
		bd("init", "--server", "--external", "--server-host", "127.0.0.1", "--server-port", fmt.Sprint(port),
			"--server-user", "dan", "--database", "tracker_beads", "--prefix", "tr", "--quiet", "--skip-agents", "--skip-hooks")
		bd("create", "--id", "tr-parse", "Parse the input", "--spec-id", "docver:tracker/spec/plan.md#parser")
		bd("create", "--id", "tr-docs", "Write the docs", "-p", "3", "--spec-id", "docver:tracker/spec/plan.md")
		// tr-ship explains itself on the board (board v2, 4): a description in Markdown
		// (with a tag that must stay text), acceptance as a list, labels, and its base.
		bd("create", "--id", "tr-ship", "Ship it", "-p", "1", "--spec-id", "docver:tracker/spec/plan.md#release",
			"-d", "Tag and publish **v1**, then announce it. <b>not bold</b>\n\nMore detail.",
			"--acceptance", "- The tag is pushed\n- The release notes are out", "-l", "area:release,docs,ui,later",
			"--metadata", `{"docver_sha":"`+pc.Commit+`"}`)
		bd("dep", "add", "tr-ship", "tr-parse")
		bc, err := beads.New(beads.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: port, User: "docver", Password: "docverpw"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(bc.Close)
		e.s.Beads = bc
		var dbs string
		eventually(t, "tracker_beads from docver.yaml", func() bool {
			dbs = fmt.Sprint(e.s.BeadDatabases(ctx))
			return dbs == "[tracker_beads]"
		}, &dbs)
		if _, err := e.s.SyncBeads(ctx, "tracker_beads", true); err != nil {
			t.Fatalf("sync tracker_beads: %v", err)
		}
		// An agent session that claimed tr-ship (agent runs, Phase 1), with a transcript.
		if err := backend.CreateBucket("docver-transcripts"); err != nil {
			t.Fatal(err)
		}
		tr, err := assets.NewS3(s3.URL, "docver-transcripts", "key", "secret")
		if err != nil {
			t.Fatal(err)
		}
		e.s.Transcripts = tr
		t0 := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
		at := func(m int) string { return t0.Add(time.Duration(m) * time.Minute).Format(time.RFC3339) }
		e.want(e.call("POST", "/sessions", dan, map[string]any{
			"id": "dev-session-1", "agent": "claude-code", "repo": "tracker", "started_at": at(0), "ended_at": at(42), "turns": 3,
			"messages": []any{
				map[string]any{"at": at(5), "model": "claude-opus-5-5", "input": 200000, "output": 20000},
				map[string]any{"at": at(30), "model": "claude-opus-5-5", "cache_read": 1000000, "output": 10000},
			},
			"beads":    []any{map[string]any{"bead_id": "tr-ship", "how": "claim", "from_at": at(1)}},
			"mentions": []string{"tr-parse"},
		}), 200)
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		zw.Write([]byte(`{"type":"user","timestamp":"` + at(1) + `","message":{"role":"user","content":"Ship tr-ship: tag and publish v1."}}` + "\n" +
			`{"type":"assistant","timestamp":"` + at(2) + `","message":{"role":"assistant","content":[{"type":"text","text":"Tagging the release now."},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"git tag v1"}}]}}` + "\n" +
			`{"type":"user","timestamp":"` + at(3) + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"done"}]}}` + "\n"))
		zw.Close()
		req, _ := http.NewRequest("PUT", e.base+"/sessions/dev-session-1/transcript", &gz)
		req.Header.Set("Authorization", "Bearer "+dan)
		if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != 204 {
			t.Fatalf("dev transcript: %v %v", r, err)
		}
	} else {
		t.Log("no dolt or bd on PATH: the dev backend has no real beads (set tracker)")
	}

	info := map[string]string{
		"api":   e.srv.URL + "/docver/api",
		"s3":    s3.URL,
		"dan":   dan,
		"eve":   eve,
		"rita":  e.token(audience, "rita@example.com", "docs"),
		"forge": e.fj.URL,
	}
	b, _ := json.MarshalIndent(info, "", "  ")
	if err := os.WriteFile(out, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("docver dev backend: %s", info["api"])
	deadline := time.Now().Add(2 * time.Hour)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(out); err != nil {
			return
		}
		time.Sleep(time.Second)
	}
}
