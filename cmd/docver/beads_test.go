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
	"strings"
	"testing"
	"time"

	"github.com/bjerre-io/docver/internal/beads"
	"github.com/go-sql-driver/mysql"
)

// startDolt runs `dolt sql-server` on a free loopback port with a database and two
// accounts: dan (writes beads with bd) and docver (reads them). Needs dolt and bd on
// PATH (nix shell .#beads nixpkgs#dolt); skipped otherwise.
func startDolt(t *testing.T, database string) (port int, stop func()) {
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
	for _, q := range []string{
		"create database " + database,
		"create user 'dan'@'%' identified by 'danpw'",
		"create user 'docver'@'%' identified by 'docverpw'",
		"grant all privileges on " + database + ".* to 'dan'@'%'",
		"grant all privileges on " + database + ".* to 'docver'@'%'",
	} {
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
	port, stopDolt := startDolt(t, "shop_beads")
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
	create("Unrelated", "-t", "bug")
	create("Elsewhere", "--spec-id", "docver:nosuchset/a.md")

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
		return out, d.Sources[0]
	}
	bs, src := docBeads("spec/caching.md")
	if len(bs) != 4 || bs[expiry+" spec"].Section != "expiry" || bs[expiry+" spec"].Drift != "current" || bs[expiry+" spec"].Parent != epic ||
		!bs[expiry+" spec"].Ready || bs[copyRef+" source"].Section != "plan" || bs[related+" related"].Role != "related" || src["stale"] != false {
		t.Fatalf("beads of the document: %+v %v", bs, src)
	}
	// The set-wide list counts per document.
	set := e.want(e.call("GET", "/sets/shop/beads", dan, nil), 200).body
	if c := set["docs"].(map[string]any)["spec/caching.md"].(map[string]any); c["total"] != float64(4) || c["drifted"] != float64(0) {
		t.Fatalf("counts: %v", set["docs"])
	}

	// The design moves on: Expiry's text changes, Renames is renamed (same text), the
	// item "copy as reference" goes, Keys stays as it was. Drift follows at reindex.
	v2 := strings.Replace(v1, "Entries expire after an hour.", "Entries expire after a day.", 1)
	v2 = strings.Replace(v2, "### Renames\n", "### File renames\n", 1)
	v2 = strings.Replace(v2, "* [ ] copy as reference\n", "", 1)
	commit("Move on", put("spec/caching.md", v2))
	want := map[string]string{expiry + " spec": "changed", copyRef + " source": "orphaned", related + " related": "moved", keys + " spec": "behind"}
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

	// A bead closed by dan shows at the next poll.
	bd("close", expiry, "--reason", "done")
	if read, err := e.s.SyncBeads(ctx, "shop_beads", false); err != nil || !read {
		t.Fatalf("sync after a close: %v %v", read, err)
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
	if len(bs) != 4 || src["stale"] != true || src["read_at"] == nil {
		t.Fatalf("stale cache: %+v %v", bs, src)
	}
}
