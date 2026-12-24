package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bjerre-io/docver/internal/beads"
	"github.com/go-sql-driver/mysql"
)

// startDolt runs `dolt sql-server` on a free loopback port with a database and two
// accounts: dan (writes beads with bd) and docver (reads them). Needs dolt and bd on
// PATH (nix shell .#beads nixpkgs#dolt); skipped otherwise.
func startDolt(t *testing.T, database string, more ...string) (port int, stop func()) {
	t.Helper()
	for _, b := range []string{"dolt", "bd"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not on PATH", b)
		}
	}
	dir := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port = l.Addr().(*net.TCPAddr).Port
	l.Close()
	home := filepath.Join(dir, "home")
	os.MkdirAll(filepath.Join(home, ".dolt"), 0o700)
	os.WriteFile(filepath.Join(home, ".dolt", "config_global.json"),
		[]byte(`{"user.name":"test","user.email":"test@example.com","metrics.disabled":"true"}`), 0o600)
	data := filepath.Join(dir, "data")
	os.MkdirAll(data, 0o700)
	cfg := fmt.Sprintf("log_level: warning\nlistener:\n  host: 127.0.0.1\n  port: %d\ndata_dir: %s\ncfg_dir: %s/.doltcfg\n", port, data, data)
	os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o600)
	cmd := exec.Command("dolt", "sql-server", "--config", filepath.Join(dir, "config.yaml"))
	cmd.Dir, cmd.Env = data, append(os.Environ(), "HOME="+home, "DOLT_DISABLE_EVENT_FLUSH=1")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			cmd.Process.Kill()
			cmd.Wait()
		}
	}
	t.Cleanup(stop)

	mc := mysql.NewConfig()
	mc.User, mc.Net, mc.Addr = "root", "tcp", fmt.Sprintf("127.0.0.1:%d", port)
	conn, _ := mysql.NewConnector(mc)
	root := sql.OpenDB(conn)
	defer root.Close()
	deadline := time.Now().Add(30 * time.Second)
	for root.Ping() != nil {
		if time.Now().After(deadline) {
			t.Fatal("dolt sql-server didn't start")
		}
		time.Sleep(200 * time.Millisecond)
	}
	qs := []string{
		"create database " + database,
		"create user 'dan'@'%' identified by 'danpw'",
		"create user 'docver'@'%' identified by 'docverpw'",
		"grant all privileges on " + database + ".* to 'dan'@'%'",
		"grant all privileges on " + database + ".* to 'docver'@'%'",
	}
	for _, db := range more {
		qs = append(qs, "create database "+db, "grant all privileges on "+db+".* to 'docver'@'%'")
	}
	for _, q := range qs {
		if _, err := root.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return port, stop
}

// TestBeads covers reading beads into docver: the beads with docver references (and
// their parents) are cached with their references, a poll with no change reads
// nothing, drift follows document edits, a bead id finds its documents, and the
// cache stays, marked stale, when Dolt is down.
func TestBeads(t *testing.T) {
	port, stopDolt := startDolt(t, "shop_beads", "empty_beads")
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
	commit := func(msg string, changes ...map[string]any) string {
		t.Helper()
		e.want(e.call("POST", "/sets/shop/commits", dan, map[string]any{"branch": "main", "base_commit": head(), "message": msg, "changes": changes}), 201)
		return head()
	}
	v1 := "---\ndoc_type: note\ntitle: Caching\n---\n# Caching\n\n## Design\n\n### Renames\nFiles renamed in git are recorded at reindex.\n\n" +
		"### Expiry\nEntries expire after an hour.\n\n### Keys\nKeys are paths.\n\n## Plan\n\n* [ ] read_doc with section\n* [ ] copy as reference\n"
	sha1 := commit("Caching", put("spec/caching.md", v1))
	commit("Notes", put("spec/notes.md", "# Notes\n\nNothing yet.\n"))

	// Beads, written by dan with bd as on the laptop.
	ws := t.TempDir()
	bd := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("bd", args...)
		cmd.Dir = ws
		cmd.Env = append(os.Environ(), "HOME="+ws, "BEADS_DOLT_PASSWORD=danpw")
		cmd.Stdin = nil
		out, err := cmd.Output()
		if err != nil {
			msg := ""
			if ee, ok := err.(*exec.ExitError); ok {
				msg = string(ee.Stderr)
			}
			t.Fatalf("bd %v: %v\n%s", args, err, msg)
		}
		return string(out)
	}
	bd("init", "--server", "--external", "--server-host", "127.0.0.1", "--server-port", fmt.Sprint(port),
		"--server-user", "dan", "--database", "shop_beads", "--prefix", "sh", "--quiet", "--skip-agents", "--skip-hooks")
	create := func(args ...string) string {
		t.Helper()
		var i struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(bd(append([]string{"create", "--json"}, args...)...)), &i); err != nil || i.ID == "" {
			t.Fatalf("bd create %v: %v", args, err)
		}
		return i.ID
	}
	meta := func(m map[string]any) string { b, _ := json.Marshal(m); return string(b) }
	epic := create("Caching", "-t", "epic")
	expiry := create("Expire entries", "--parent", epic, "--spec-id", "docver:shop/spec/caching.md#expiry", "--metadata", meta(map[string]any{"docver_sha": sha1}))
	copyRef := create("Copy as reference", "--parent", epic, "--spec-id", "docver:shop/spec/caching.md#plan",
		"--metadata", meta(map[string]any{"docver_sha": sha1, "docver_item": "copy as reference"}))
	related := create("Rename tracking", "--metadata", meta(map[string]any{"docver_refs": []string{"docver:shop/spec/caching.md#renames"}}))
	keys := create("Key format", "--spec-id", "docver:shop/spec/caching.md#keys", "--metadata", meta(map[string]any{"docver_sha": sha1}))
	unrelated := create("Unrelated", "-t", "bug", "-l", "infra,later", "-d", strings.Repeat("long text ", 500))
	create("Elsewhere", "--spec-id", "docver:nosuchset/a.md")
	cleanup := create("Key cleanup", "--deps", "blocked-by:"+keys, "--spec-id", "docver:shop/spec/caching.md#keys", "--metadata", meta(map[string]any{"docver_sha": sha1}))
	gone := create("Short-lived")
	bd("comments", "add", keys, "first comment")
	bd("comments", "add", keys, "second comment")

	// docver reads as its own user, from its own workspace.
	// No databases configured: docver reads those the sets' docver.yaml name.
	bc, err := beads.New(beads.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: port, User: "docver", Password: "docverpw"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bc.Close)
	e.s.Beads = bc
	if dbs := e.s.BeadDatabases(ctx); len(dbs) != 0 {
		t.Fatalf("no set names a database yet: %v", dbs)
	}
	commit("Link", put("docver.yaml", "repo: ssh://git@example.com/shop.git\nbeads:\n  - database: shop_beads\n    prefix: sh\n  - database: ghost\n"))
	var dbs string
	eventually(t, "databases from docver.yaml", func() bool {
		dbs = fmt.Sprint(e.s.BeadDatabases(ctx))
		return dbs == "[shop_beads]" // ghost isn't on the server
	}, &dbs)
	if st := e.want(e.call("GET", "/sets/shop", dan, nil), 200).raw; !strings.Contains(st, `"repos":["ssh://git@example.com/shop.git"]`) ||
		!strings.Contains(st, `{"database":"shop_beads","prefix":"sh"}`) {
		t.Fatalf("the set shows its links: %s", st)
	}
	if read, err := e.s.SyncBeads(ctx, "shop_beads", false); err != nil || !read {
		t.Fatalf("first sync: %v %v", read, err)
	}
	if read, err := e.s.SyncBeads(ctx, "shop_beads", false); err != nil || read {
		t.Fatalf("a sync with no change reads nothing: %v %v", read, err)
	}
	// A database bd hasn't initialized is left alone: docver never runs bd init on
	// it, which would give it docver's placeholder prefix.
	if read, err := e.s.SyncBeads(ctx, "empty_beads", false); err != nil || read {
		t.Fatalf("an empty database: %v %v", read, err)
	}
	if ok, err := bc.Initialized(ctx, "empty_beads"); err != nil || ok {
		t.Fatalf("docver initialized an empty database: %v %v", ok, err)
	}
	// Prefixes come from bd: docver's own workspace keeps the database's.
	if p := e.want(e.call("GET", "/beads/prefixes", dan, nil), 200).raw; !strings.Contains(p, `{"database":"shop_beads","prefix":"sh"}`) {
		t.Fatalf("prefixes: %s", p)
	}

	type bead struct {
		ID, Title, Status, Section, Role, Drift, Parent string
		Ready                                           bool
	}
	docBeads := func(path string) (map[string]bead, map[string]any) {
		t.Helper()
		body := e.want(e.call("GET", "/sets/shop/beads?path="+path, dan, nil), 200).raw
		var d struct {
			Beads   []bead           `json:"beads"`
			Sources []map[string]any `json:"sources"`
		}
		if err := json.Unmarshal([]byte(body), &d); err != nil {
			t.Fatal(err)
		}
		out := map[string]bead{}
		for _, b := range d.Beads {
			out[b.ID+" "+b.Role] = b
		}
		for _, src := range d.Sources {
			if src["database"] == "shop_beads" {
				return out, src
			}
		}
		t.Fatalf("no source shop_beads: %v", d.Sources)
		return nil, nil
	}
	bs, src := docBeads("spec/caching.md")
	delete(bs, cleanup+" spec")
	if len(bs) != 4 || bs[expiry+" spec"].Section != "expiry" || bs[expiry+" spec"].Drift != "current" || bs[expiry+" spec"].Parent != epic ||
		!bs[expiry+" spec"].Ready || bs[copyRef+" source"].Section != "plan" || bs[related+" related"].Role != "related" || src["stale"] != false {
		t.Fatalf("beads of the document: %+v %v", bs, src)
	}
	// The set-wide list counts per document.
	set := e.want(e.call("GET", "/sets/shop/beads", dan, nil), 200).body
	if c := set["docs"].(map[string]any)["spec/caching.md"].(map[string]any); c["total"] != float64(5) || c["drifted"] != float64(0) {
		t.Fatalf("counts: %v", set["docs"])
	}

	// Every bead is cached: the unlinked ones (linked=no) with their labels; the
	// epic, which points nowhere itself, is among them.
	ids := func(q string) string {
		t.Helper()
		var d struct {
			Beads []struct{ ID string } `json:"beads"`
		}
		if err := json.Unmarshal([]byte(e.want(e.call("GET", "/sets/shop/beads?"+q, dan, nil), 200).raw), &d); err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		var out []string
		for _, b := range d.Beads {
			if !seen[b.ID] {
				seen[b.ID] = true
				out = append(out, b.ID)
			}
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	sorted := func(xs ...string) string { sort.Strings(xs); return strings.Join(xs, " ") }
	if got := ids("linked=no&label=infra"); got != unrelated {
		t.Fatalf("unlinked with a label: %q", got)
	}
	if got := ids("linked=no&type=epic"); got != epic {
		t.Fatalf("the epic is cached: %q", got)
	}
	// Filters: under the epic; ready (cleanup waits for keys); text; drift.
	if got, want := ids("epic="+epic), sorted(expiry, copyRef); got != want {
		t.Fatalf("epic filter: %q, want %q", got, want)
	}
	if got, want := ids("linked=any&epic="+epic), sorted(epic, expiry, copyRef); got != want {
		t.Fatalf("epic filter with the epic: %q, want %q", got, want)
	}
	if got := ids("ready=false"); got != cleanup {
		t.Fatalf("not ready: %q", got)
	}
	if got := ids("q=KEY"); got != sorted(keys, cleanup) {
		t.Fatalf("text: %q", got)
	}
	if got := ids("drift=needs"); got != "" {
		t.Fatalf("nothing has drifted yet: %q", got)
	}
	e.want(e.call("GET", "/sets/shop/beads?drift=sideways", dan, nil), 400)
	e.want(e.call("GET", "/sets/shop/beads?linked=maybe", dan, nil), 400)

	// One bead in detail: edges both ways, references, and from bd show its whole
	// text and comments, newest first.
	type edge struct{ ID, Type, Title, Status string }
	type detail struct {
		ID, Description string
		Labels          []string
		Refs            []struct{ Set, Path, Section, Role, Drift string }
		DependsOn       []edge `json:"depends_on"`
		Dependents      []edge
		Comments        []struct{ Text string }
		Live            bool
		Source          struct{ Prefix string }
	}
	getDetail := func(id string) detail {
		t.Helper()
		var d detail
		if err := json.Unmarshal([]byte(e.want(e.call("GET", "/beads/shop_beads/"+id, dan, nil), 200).raw), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	kd := getDetail(keys)
	if !kd.Live || len(kd.Refs) != 1 || kd.Refs[0].Section != "keys" || len(kd.Dependents) != 1 || kd.Dependents[0] != (edge{cleanup, "blocks", "Key cleanup", "open"}) ||
		len(kd.Comments) != 2 || kd.Comments[0].Text != "second comment" || kd.Source.Prefix != "sh" {
		t.Fatalf("detail of keys: %+v", kd)
	}
	if cd := getDetail(cleanup); len(cd.DependsOn) != 1 || cd.DependsOn[0].ID != keys || cd.DependsOn[0].Type != "blocks" {
		t.Fatalf("detail of cleanup: %+v", cd)
	}
	ed := getDetail(expiry)
	if len(ed.DependsOn) != 1 || ed.DependsOn[0] != (edge{epic, "parent-child", "Caching", "open"}) {
		t.Fatalf("detail of expiry: %+v", ed)
	}
	if ud := getDetail(unrelated); len(ud.Description) != 5000 || fmt.Sprint(ud.Labels) != "[infra later]" || len(ud.Refs) != 0 {
		t.Fatalf("detail of unrelated: %d %v %v", len(ud.Description), ud.Labels, ud.Refs)
	}
	e.want(e.call("GET", "/beads/shop_beads/sh-nope", dan, nil), 404)

	// The graph: one node per bead with its references, the edges between them, and
	// what a node is blocked by when the filter leaves it out (outside).
	type gnode struct {
		ID      string
		Outside bool
		Refs    []struct{ Section string }
	}
	type graph struct {
		Nodes []gnode
		Edges []struct{ From, To, Type string }
	}
	getGraph := func(q string) graph {
		t.Helper()
		var g graph
		if err := json.Unmarshal([]byte(e.want(e.call("GET", "/sets/shop/beads/graph?"+q, dan, nil), 200).raw), &g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := getGraph("path=spec/caching.md")
	gids := []string{}
	for _, n := range g.Nodes {
		if n.Outside || len(n.Refs) == 0 {
			t.Fatalf("a node of the document: %+v", n)
		}
		gids = append(gids, n.ID)
	}
	sort.Strings(gids)
	if got, want := strings.Join(gids, " "), sorted(expiry, copyRef, related, keys, cleanup); got != want {
		t.Fatalf("graph nodes: %s, want %s", got, want)
	}
	if len(g.Edges) != 1 || g.Edges[0].From != cleanup || g.Edges[0].To != keys || g.Edges[0].Type != "blocks" {
		t.Fatalf("graph edges (the parent epic isn't a node): %+v", g.Edges)
	}
	g = getGraph("path=spec/caching.md&q=cleanup")
	if len(g.Nodes) != 2 || g.Nodes[0].ID != cleanup || g.Nodes[0].Outside || g.Nodes[1].ID != keys || !g.Nodes[1].Outside ||
		len(g.Nodes[1].Refs) != 1 || g.Nodes[1].Refs[0].Section != "keys" || len(g.Edges) != 1 {
		t.Fatalf("an outside blocker: %+v", g)
	}
	if g = getGraph("q=nothing-matches"); len(g.Nodes) != 0 || g.Edges == nil {
		t.Fatalf("an empty graph: %+v", g)
	}
	e.want(e.call("GET", "/sets/shop/beads/graph?linked=maybe", dan, nil), 400)

	// A bead deleted in Dolt is gone at the next poll, with its edges.
	bd("delete", gone, "--force")
	if read, err := e.s.SyncBeads(ctx, "shop_beads", false); err != nil || !read {
		t.Fatalf("sync after a delete: %v %v", read, err)
	}
	e.want(e.call("GET", "/beads/shop_beads/"+gone, dan, nil), 404)

	// The design moves on: Expiry's text changes, Renames is renamed (same text), the
	// item "copy as reference" goes, Keys stays as it was. Drift follows at reindex.
	v2 := strings.Replace(v1, "Entries expire after an hour.", "Entries expire after a day.", 1)
	v2 = strings.Replace(v2, "### Renames\n", "### File renames\n", 1)
	v2 = strings.Replace(v2, "* [ ] copy as reference\n", "", 1)
	commit("Move on", put("spec/caching.md", v2))
	want := map[string]string{expiry + " spec": "changed", copyRef + " source": "orphaned", related + " related": "moved", keys + " spec": "behind", cleanup + " spec": "behind"}
	var last string
	eventually(t, "drift after the edit", func() bool {
		bs, _ = docBeads("spec/caching.md")
		got := map[string]string{}
		for k, b := range bs {
			got[k] = b.Drift
		}
		last = fmt.Sprint(got)
		return last == fmt.Sprint(want)
	}, &last)
	if bs[related+" related"].Section != "file-renames" {
		t.Fatalf("the related reference follows the renamed heading: %+v", bs[related+" related"])
	}

	// A bead id finds where it points.
	found := e.want(e.call("GET", "/beads/"+expiry, dan, nil), 200).raw
	if !strings.Contains(found, `"set":"shop"`) || !strings.Contains(found, `"path":"spec/caching.md"`) {
		t.Fatalf("bead docs: %s", found)
	}
	e.want(e.call("GET", "/beads/sh-nope", dan, nil), 404)

	// A bead closed by dan shows at the next poll, and the set naming the database
	// gets a beads event (changes/live-updates.md, 1).
	cursor := e.want(e.call("GET", "/sets/shop/events", dan, nil), 200).body["cursor"].(float64)
	bd("close", expiry, "--reason", "done")
	if read, err := e.s.SyncBeads(ctx, "shop_beads", false); err != nil || !read {
		t.Fatalf("sync after a close: %v %v", read, err)
	}
	var evs struct {
		Events []struct{ Kind, Database, Head string }
	}
	json.Unmarshal([]byte(e.want(e.call("GET", fmt.Sprintf("/sets/shop/events?after=%d", int64(cursor)), dan, nil), 200).raw), &evs)
	if n := len(evs.Events); n == 0 || evs.Events[n-1].Kind != "beads" || evs.Events[n-1].Database != "shop_beads" || evs.Events[n-1].Head == "" {
		t.Fatalf("beads event: %+v", evs.Events)
	}
	if bs, _ = docBeads("spec/caching.md"); bs[expiry+" spec"].Status != "closed" {
		t.Fatalf("closed: %+v", bs[expiry+" spec"])
	}

	// Dolt down: the cache stays, marked stale.
	stopDolt()
	if _, err := e.s.SyncBeads(ctx, "shop_beads", false); err == nil {
		t.Fatal("sync with Dolt down should fail")
	}
	bs, src = docBeads("spec/caching.md")
	if len(bs) != 5 || src["stale"] != true || src["read_at"] == nil {
		t.Fatalf("stale cache: %+v %v", bs, src)
	}
	// The detail view still has the cached bead, without bd show's part.
	if kd := getDetail(keys); kd.Live || kd.ID != keys || len(kd.Dependents) != 1 {
		t.Fatalf("detail with Dolt down: %+v", kd)
	}
}

// TestBeadGateway covers bd run by docver for the caller: reads need docs, writes
// docs-write; writes run as the Dolt user docver with --actor <username>; spec_id is
// checked and docver_sha filled in; values can't become flags; the cache has a write
// at once.
func TestBeadGateway(t *testing.T) {
	port, _ := startDolt(t, "shop_beads", "other_beads")
	e := setupEnv(t)
	ctx := context.Background()
	dan := e.token(audience, "dan@example.com", "docs-write")
	rita := e.token(audience, "rita@example.com", "docs")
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
	e.want(e.call("POST", "/sets/shop/commits", dan, map[string]any{"branch": "main", "base_commit": head(), "message": "Caching",
		"changes": []any{put("spec/caching.md", "# Caching\n\n## Expiry\nAn hour.\n\n## Keys\nPaths.\n"),
			put("docver.yaml", "beads:\n  - database: shop_beads\n    prefix: sh\n")}}), 201)
	sha := head()

	// bd init by dan, as on the laptop; docver never initializes a database.
	ws := t.TempDir()
	cmd := exec.Command("bd", "init", "--server", "--external", "--server-host", "127.0.0.1", "--server-port", fmt.Sprint(port),
		"--server-user", "dan", "--database", "shop_beads", "--prefix", "sh", "--quiet", "--skip-agents", "--skip-hooks")
	cmd.Dir, cmd.Env = ws, append(os.Environ(), "HOME="+ws, "BEADS_DOLT_PASSWORD=danpw")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bd init: %v\n%s", err, out)
	}
	bc, err := beads.New(beads.Config{Dir: t.TempDir(), Host: "127.0.0.1", Port: port, User: "docver", Password: "docverpw"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bc.Close)
	e.s.Beads = bc
	var dbs string
	eventually(t, "databases from docver.yaml", func() bool {
		dbs = fmt.Sprint(e.s.BeadDatabases(ctx))
		return dbs == "[shop_beads]"
	}, &dbs)

	type shown struct {
		ID string `json:"id"`
	}
	one := func(raw string) shown {
		t.Helper()
		var x shown
		if err := json.Unmarshal([]byte(raw), &x); err != nil {
			var xs []shown
			if err := json.Unmarshal([]byte(raw), &xs); err != nil || len(xs) == 0 {
				t.Fatalf("bd json: %v %s", err, raw)
			}
			x = xs[0]
		}
		return x
	}
	show := func(id string) map[string]any {
		t.Helper()
		var xs []map[string]any
		if err := json.Unmarshal([]byte(e.want(e.call("GET", "/beads/shop_beads/"+id+"/bd", rita, nil), 200).raw), &xs); err != nil || len(xs) == 0 {
			t.Fatalf("bd show %s: %v", id, err)
		}
		return xs[0]
	}

	// Writes need docs-write.
	e.want(e.call("POST", "/beads/shop_beads", rita, map[string]any{"title": "Nope"}), 403)
	e.want(e.call("POST", "/beads/other_beads", dan, map[string]any{"title": "Not a set's database"}), 404)
	e.want(e.call("POST", "/beads/shop_beads", dan, map[string]any{"title": "Bad ref", "spec_id": "docver:shop/spec/caching.md#nowhere"}), 400)
	e.want(e.call("POST", "/beads/shop_beads", dan, map[string]any{"title": "Bad type", "type": "--force"}), 400)

	// Create: spec_id checked, docver_sha filled in from main, created as dan.
	exp := one(e.want(e.call("POST", "/beads/shop_beads", dan, map[string]any{"title": "Expire entries", "priority": 1,
		"spec_id": "docver:shop/spec/caching.md#expiry", "docver_item": "An hour."}), 201).raw)
	if exp.ID == "" {
		t.Fatalf("created: %+v", exp)
	}
	s := show(exp.ID)
	if s["created_by"] != "dan" || s["spec_id"] != "docver:shop/spec/caching.md#expiry" || s["priority"] != float64(1) {
		t.Fatalf("created bead: %v", s)
	}
	if m, _ := s["metadata"].(map[string]any); m["docver_sha"] != sha || m["docver_item"] != "An hour." {
		t.Fatalf("metadata: %v", s["metadata"])
	}
	// Values are values: a title that looks like a flag stays the title.
	odd := one(e.want(e.call("POST", "/beads/shop_beads", dan, map[string]any{"title": "--help", "description": "--force", "labels": []string{"--json"}}), 201).raw)
	if s := show(odd.ID); s["title"] != "--help" || s["description"] != "--force" {
		t.Fatalf("flag-like values: %v", s)
	}
	e.want(e.call("POST", "/beads/shop_beads/-x/claim", dan, nil), 400)
	e.want(e.call("PATCH", "/beads/shop_beads/"+exp.ID, dan, map[string]any{"add_deps": []any{map[string]any{"id": "--force"}}}), 400)

	// The cache has a write at once, without a poll.
	e.want(e.call("GET", "/beads/shop_beads/"+exp.ID, rita, nil), 200)

	// Ready, then claim as dan; rita can read but not claim.
	ready := e.want(e.call("GET", "/sets/shop/beads/ready", rita, nil), 200).raw
	if !strings.Contains(ready, exp.ID) {
		t.Fatalf("ready: %s", ready)
	}
	e.want(e.call("POST", "/beads/shop_beads/"+exp.ID+"/claim", rita, nil), 403)
	e.want(e.call("POST", "/beads/shop_beads/"+exp.ID+"/claim", dan, nil), 200)
	if s := show(exp.ID); s["assignee"] != "dan" || s["status"] != "in_progress" {
		t.Fatalf("claimed: %v", s)
	}

	// Update: priority, assignee, status, a metadata key merged, a dependency.
	keys := one(e.want(e.call("POST", "/beads/shop_beads", dan, map[string]any{"title": "Key format", "spec_id": "docver:shop/spec/caching.md#keys"}), 201).raw)
	e.want(e.call("PATCH", "/beads/shop_beads/"+keys.ID, rita, map[string]any{"priority": 0}), 403)
	e.want(e.call("PATCH", "/beads/shop_beads/"+keys.ID, dan, map[string]any{"status": "closed"}), 400)
	e.want(e.call("PATCH", "/beads/shop_beads/"+keys.ID, dan, map[string]any{}), 400)
	e.want(e.call("PATCH", "/beads/shop_beads/"+keys.ID, dan, map[string]any{"priority": 0, "assignee": "rita", "status": "blocked",
		"metadata": map[string]any{"docver_item": "Paths."}, "add_deps": []any{map[string]any{"id": exp.ID}}}), 200)
	s = show(keys.ID)
	if m, _ := s["metadata"].(map[string]any); s["priority"] != float64(0) || s["assignee"] != "rita" || s["status"] != "blocked" ||
		m["docver_sha"] != sha || m["docver_item"] != "Paths." {
		t.Fatalf("updated: %v", s)
	}
	type edge struct{ ID, Type string }
	deps := func(id string) []edge {
		t.Helper()
		var d struct {
			DependsOn []edge `json:"depends_on"`
		}
		json.Unmarshal([]byte(e.want(e.call("GET", "/beads/shop_beads/"+id, rita, nil), 200).raw), &d)
		return d.DependsOn
	}
	if d := deps(keys.ID); len(d) != 1 || d[0] != (edge{exp.ID, "blocks"}) {
		t.Fatalf("the cache has the new edge: %v", d)
	}
	// Board v2 (changes/board-v2.md 5): open blockers and the open beads waiting.
	type blocking struct {
		BlockedBy []string `json:"blocked_by"`
		Unblocks  int      `json:"unblocks"`
	}
	blk := func(id string) blocking {
		t.Helper()
		var b blocking
		json.Unmarshal([]byte(e.want(e.call("GET", "/beads/shop_beads/"+id, rita, nil), 200).raw), &b)
		return b
	}
	if b := blk(keys.ID); len(b.BlockedBy) != 1 || b.BlockedBy[0] != exp.ID || b.Unblocks != 0 {
		t.Fatalf("keys waits for exp: %+v", b)
	}
	if b := blk(exp.ID); len(b.BlockedBy) != 0 || b.Unblocks != 1 {
		t.Fatalf("exp unblocks keys: %+v", b)
	}
	var list struct {
		Beads []struct {
			ID        string   `json:"id"`
			BlockedBy []string `json:"blocked_by"`
		} `json:"beads"`
	}
	json.Unmarshal([]byte(e.want(e.call("GET", "/sets/shop/beads?q="+keys.ID, rita, nil), 200).raw), &list)
	if len(list.Beads) == 0 || len(list.Beads[0].BlockedBy) != 1 {
		t.Fatalf("set beads carry blocked_by: %+v", list)
	}
	// Cards get the description's first line (board v2, 4).
	sum := one(e.want(e.call("POST", "/beads/shop_beads", dan, map[string]any{"title": "Summaries", "spec_id": "docver:shop/spec/caching.md#keys",
		"description": "\n## Why the cache keys change\nMore text.\nAnd more."}), 201).raw)
	var sl struct {
		Beads []struct{ Summary string } `json:"beads"`
	}
	json.Unmarshal([]byte(e.want(e.call("GET", "/sets/shop/beads?q="+sum.ID, rita, nil), 200).raw), &sl)
	if len(sl.Beads) == 0 || sl.Beads[0].Summary != "Why the cache keys change" {
		t.Fatalf("summary: %+v", sl)
	}
	e.want(e.call("PATCH", "/beads/shop_beads/"+keys.ID, dan, map[string]any{"remove_deps": []string{exp.ID}, "assignee": ""}), 200)
	if d := deps(keys.ID); len(d) != 0 {
		t.Fatalf("edge removed: %v", d)
	}
	if s := show(keys.ID); s["assignee"] != nil && s["assignee"] != "" {
		t.Fatalf("unassigned: %v", s["assignee"])
	}

	// Close needs a reason; the cache shows it closed.
	e.want(e.call("POST", "/beads/shop_beads/"+exp.ID+"/close", dan, map[string]any{"reason": ""}), 400)
	e.want(e.call("POST", "/beads/shop_beads/"+exp.ID+"/close", rita, map[string]any{"reason": "done"}), 403)
	e.want(e.call("POST", "/beads/shop_beads/"+exp.ID+"/close", dan, map[string]any{"reason": "done"}), 200)
	var d struct{ Status string }
	json.Unmarshal([]byte(e.want(e.call("GET", "/beads/shop_beads/"+exp.ID, rita, nil), 200).raw), &d)
	if d.Status != "closed" {
		t.Fatalf("closed in the cache: %+v", d)
	}
	// History: bd's events, readable with docs; the claim and the close by dan.
	var hist []struct {
		EventType string `json:"event_type"`
		Actor     string `json:"actor"`
	}
	json.Unmarshal([]byte(e.want(e.call("GET", "/beads/shop_beads/"+exp.ID+"/history", rita, nil), 200).raw), &hist)
	kinds := map[string]string{}
	for _, h := range hist {
		kinds[h.EventType] = h.Actor
	}
	if kinds["closed"] != "dan" || kinds["claimed"] != "dan" {
		t.Fatalf("history: %+v", hist)
	}
	e.want(e.call("GET", "/beads/other_beads/"+exp.ID+"/history", rita, nil), 404)
	// bd's refusal is a 409 with its message.
	e.want(e.call("POST", "/beads/shop_beads/sh-nope/claim", dan, nil), 409)
}
