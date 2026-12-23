package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/bjerre-io/docver/internal/assets"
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
