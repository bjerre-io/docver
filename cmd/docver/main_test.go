package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bjerre-io/docver/internal/api"
	"github.com/bjerre-io/docver/internal/fjtest"
	"github.com/bjerre-io/docver/internal/forgejo"
	"github.com/bjerre-io/docver/internal/pgtest"
	"github.com/bjerre-io/docver/internal/service"
	"github.com/bjerre-io/docver/internal/store"
	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	issuer   = "https://auth.example/auth/v1/"
	public   = "https://api.example/mcp/docs"
	audience = "docver-web"
)

type testEnv struct {
	t    *testing.T
	fj   *fjtest.Forgejo
	s    *service.Service
	srv  *httptest.Server
	key  *rsa.PrivateKey
	bot  *forgejo.Client
	base string // srv.URL + /docver/api/v1
}

func setupEnv(t *testing.T) *testEnv {
	t.Helper()
	dsn := pgtest.Start(t)
	fj := fjtest.Start(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)

	// The hook listener on loopback, where Forgejo may deliver (ALLOWED_HOST_LIST).
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bot := forgejo.New(fj.URL, fj.Token)
	s := service.New(db, bot, log, service.Config{
		Org: "design", Bot: "docver", PublicForgejo: fj.URL, Version: "test", WebBase: "https://design.example",
		HookURL: "http://" + l.Addr().String() + "/hook",
	})
	hook := &httptest.Server{Listener: l, Config: &http.Server{Handler: api.Hook(s, log, verifier(s))}}
	hook.Start()
	t.Cleanup(hook.Close)
	if err := s.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	// A second start keeps one org webhook and changes its secret.
	if err := s.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	hooks, err := bot.OrgHooks(ctx, "design")
	if err != nil || len(hooks) != 1 {
		t.Fatalf("org hooks after two setups: %v %v", hooks, err)
	}

	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	mux, err := newMux(ctx, log, s, config{
		public: public, issuer: issuer, jwksURL: "unused",
		read: []string{"docs"}, write: []string{"docs-write"}, accept: []string{"docs-accept"},
		apiPrefix: "/docver/api", apiAudience: audience,
	}, func(*jwt.Token) (any, error) { return &key.PublicKey, nil })
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &testEnv{t: t, fj: fj, s: s, srv: srv, key: key, bot: bot, base: srv.URL + "/docver/api/v1"}
}

func (e *testEnv) token(aud, email string, groups ...string) string {
	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": issuer, "aud": aud, "sub": "sub-" + email, "typ": "Bearer", "azp": "test-client",
		"email": email, "groups": groups, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	s, err := tok.SignedString(e.key)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

type resp struct {
	status int
	header http.Header
	body   map[string]any
	raw    string
}

func (e *testEnv) call(method, path, token string, body any, hdr ...string) resp {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.base+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	out := resp{status: r.StatusCode, header: r.Header, raw: string(b)}
	json.Unmarshal(b, &out.body)
	return out
}

func (e *testEnv) want(r resp, status int) resp {
	e.t.Helper()
	if r.status != status {
		e.t.Fatalf("status %d, want %d: %s", r.status, status, r.raw)
	}
	return r
}

// eventually polls f (webhook deliveries are asynchronous).
func eventually(t *testing.T, what string, f func() bool, last ...*string) {
	t.Helper()
	for i := 0; i < 150; i++ {
		if f() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(last) > 0 {
		t.Fatalf("timed out waiting for %s; last answer: %s", what, *last[0])
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestDocver(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	reader := e.token(audience, "rita@example.com", "docs")
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept")
	eve := e.token(audience, "eve@example.com", "docs-write")
	ghost := e.token(audience, "ghost@example.com", "docs-write")

	t.Run("tokens", func(t *testing.T) {
		e.want(e.call("GET", "/sets", "", nil), 401)
		e.want(e.call("GET", "/sets", "garbage", nil), 401)
		e.want(e.call("GET", "/sets", e.token(public, "dan@example.com", "docs"), nil), 401) // MCP audience on the API
		e.want(e.call("GET", "/sets", e.token(audience, "x@example.com", "sxsw"), nil), 403)
		e.want(e.call("GET", "/sets", reader, nil), 200)
		r, _ := http.Get(e.srv.URL + "/docver/api/health")
		if r.StatusCode != 200 {
			t.Fatalf("health %d", r.StatusCode)
		}
	})

	newSet := map[string]any{"editing": "reviewed", "kind": "project", "title": "Payments: retry", "slug": "payments-retry", "design_id": 142, "devlog": []int{881}}

	t.Run("create needs docs-write and a Forgejo account", func(t *testing.T) {
		r := e.want(e.call("POST", "/sets", reader, newSet), 403)
		if r.body["gate"] != "docs-write" {
			t.Fatalf("gate: %s", r.raw)
		}
		r = e.want(e.call("POST", "/sets", ghost, newSet), 409)
		if r.body["gate"] != "forgejo-account" {
			t.Fatalf("gate: %s", r.raw)
		}
		e.want(e.call("POST", "/sets", dan, map[string]any{"editing": "reviewed", "kind": "essay", "title": "x", "slug": "xx"}), 400)
		e.want(e.call("POST", "/sets", dan, map[string]any{"editing": "reviewed", "kind": "fix", "title": "x", "slug": "Bad Slug"}), 400)
	})

	t.Run("create a set", func(t *testing.T) {
		r := e.want(e.call("POST", "/sets", dan, newSet, "Idempotency-Key", "k1"), 201)
		if r.body["slug"] != "payments-retry" || r.body["stage"] != "drafting" {
			t.Fatalf("set: %s", r.raw)
		}
		// The same key replays the answer instead of failing on the existing slug.
		again := e.want(e.call("POST", "/sets", dan, newSet, "Idempotency-Key", "k1"), 201)
		if again.header.Get("Idempotent-Replayed") != "true" || again.raw != r.raw {
			t.Fatalf("replay: %v %s", again.header, again.raw)
		}
		e.want(e.call("POST", "/sets", dan, newSet, "Idempotency-Key", "k2"), 409)

		open := r.body["open_changes"].([]any)
		if len(open) != 1 || open[0].(map[string]any)["branch"] != "feature/initial" || open[0].(map[string]any)["state"] != "draft" {
			t.Fatalf("change 1: %v", open)
		}
		repo, err := e.bot.Repo(ctx, "design", "payments-retry")
		if err != nil || repo.DefaultBranch != "main" {
			t.Fatalf("repo: %+v %v", repo, err)
		}
		tree := e.want(e.call("GET", "/sets/payments-retry/tree?ref=feature/initial", reader, nil), 200)
		var paths []string
		for _, f := range tree.body["files"].([]any) {
			paths = append(paths, f.(map[string]any)["path"].(string))
		}
		for _, p := range []string{"README.md", "spec/design.md", "spec/overview.md", "spec/requirements.md", "qa/test-plan.md"} {
			if !slices.Contains(paths, p) {
				t.Fatalf("feature/initial lacks %s: %v", p, paths)
			}
		}
		f := e.want(e.call("GET", "/sets/payments-retry/files/spec/overview.md?ref=feature/initial", reader, nil), 200)
		content := f.body["content"].(string)
		if !strings.Contains(content, `title: "Payments: retry"`) || !strings.Contains(content, "devlog: [881]") || !strings.Contains(content, "design_id: [142]") {
			t.Fatalf("spec/overview.md:\n%s", content)
		}
		// main has only the README until change 1 is accepted.
		mt := e.want(e.call("GET", "/sets/payments-retry/tree", reader, nil), 200)
		if n := len(mt.body["files"].([]any)); n != 1 {
			t.Fatalf("main has %d files", n)
		}
		// The template commit is dan's (sudo), not the bot's.
		h := e.want(e.call("GET", "/sets/payments-retry/history?ref=feature/initial&limit=1", reader, nil), 200)
		c := h.body["commits"].([]any)[0].(map[string]any)
		if c["login"] != "dan" || !strings.HasPrefix(c["message"].(string), "Create from template project@test") {
			t.Fatalf("template commit: %v", c)
		}
		cmp := e.want(e.call("GET", "/sets/payments-retry/compare/main...feature/initial", reader, nil), 200)
		if n := len(cmp.body["files"].([]any)); n != 4 {
			t.Fatalf("compare: %d files: %s", n, cmp.raw)
		}
		// An unchanged read answers 304 to its ETag.
		g := e.want(e.call("GET", "/sets/payments-retry", reader, nil), 200)
		e.want(e.call("GET", "/sets/payments-retry", reader, nil, "If-None-Match", g.header.Get("ETag")), 304)
	})

	t.Run("main and lifecycle tags are protected", func(t *testing.T) {
		dir := t.TempDir()
		tok := e.fj.UserToken(t, "dan")
		u := strings.Replace(e.fj.URL, "http://", "http://dan:"+tok+"@", 1) + "/design/payments-retry.git"
		fjtest.Git(t, dir, "clone", "-q", u, "r")
		r := dir + "/r"
		fjtest.Git(t, r, "commit", "-q", "--allow-empty", "-m", "sneak")
		out := fjtest.GitFails(t, r, "push", "-q", "origin", "main")
		if !strings.Contains(strings.ToLower(out), "protected") {
			t.Fatalf("push to main: %s", out)
		}
		fjtest.Git(t, r, "tag", "accepted/9", "HEAD~1")
		fjtest.GitFails(t, r, "push", "-q", "origin", "accepted/9")
		// Feature branches take pushes.
		fjtest.Git(t, r, "checkout", "-q", "-b", "feature/extra")
		fjtest.Git(t, r, "push", "-q", "origin", "feature/extra")
	})

	t.Run("lookup by number", func(t *testing.T) {
		r := e.want(e.call("GET", "/lookup?devlog=881", reader, nil), 200)
		if n := len(r.body["sets"].([]any)); n != 1 {
			t.Fatalf("lookup: %s", r.raw)
		}
		r = e.want(e.call("GET", "/lookup?devlog=999", reader, nil), 404)
		hint, _ := r.body["create"].(map[string]any)
		if hint["kind"] != "fix" || fmt.Sprint(hint["devlog"]) != "[999]" {
			t.Fatalf("create hint: %s", r.raw)
		}
		// eve isn't in the writers team yet; her first write adds her. A dev log # can
		// be on several sets.
		e.want(e.call("POST", "/sets", eve, map[string]any{"editing": "reviewed", "kind": "fix", "title": "Retry storm", "slug": "retry-storm", "devlog": []int{881, 903}}), 201)
		r = e.want(e.call("GET", "/lookup?devlog=881", reader, nil), 200)
		if n := len(r.body["sets"].([]any)); n != 2 {
			t.Fatalf("two sets for 881: %s", r.raw)
		}
		r = e.want(e.call("GET", "/sets?kind=fix", reader, nil), 200)
		if n := len(r.body["sets"].([]any)); n != 1 {
			t.Fatalf("kind filter: %s", r.raw)
		}
	})

	t.Run("patch IDs and topics", func(t *testing.T) {
		r := e.want(e.call("PATCH", "/sets/payments-retry", dan, map[string]any{"devlog": []int{881, 1001}}), 200)
		ids := r.body["ids"].(map[string]any)
		if fmt.Sprint(ids["devlog"]) != "[881 1001]" || fmt.Sprint(ids["design"]) != "[142]" {
			t.Fatalf("ids: %s", r.raw)
		}
		e.want(e.call("PATCH", "/sets/payments-retry", eve, map[string]any{"policy": map[string]any{"allow_self": false}}), 403)
		e.want(e.call("PATCH", "/sets/payments-retry", dan, map[string]any{"title": "x"}, "If-Match", `"stale"`), 412)
	})

	t.Run("webhooks record lifecycle tags and changes", func(t *testing.T) {
		head, err := e.bot.ResolveRef(ctx, "design", "payments-retry", "feature/initial")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.bot.CreateTag(ctx, "design", "payments-retry", "review/1.1", head, "round 1"); err != nil {
			t.Fatal(err)
		}
		var last string
		eventually(t, "review/1.1 recorded", func() bool {
			c := e.call("GET", "/sets/payments-retry/changes/1", reader, nil)
			last = c.raw
			rl, _ := c.body["round_list"].([]any)
			return c.status == 200 && len(rl) == 1
		}, &last)
		if _, err := e.bot.CreateTag(ctx, "design", "payments-retry", "accepted/1", head, "accepted"); err != nil {
			t.Fatal(err)
		}
		eventually(t, "stage baseline", func() bool {
			return e.call("GET", "/sets/payments-retry", reader, nil).body["stage"] == "baseline"
		})
		// dan closes change 1 in Forgejo: it's abandoned.
		if err := e.bot.As("dan").EditPull(ctx, "design", "payments-retry", 1, map[string]any{"state": "closed"}); err != nil {
			t.Fatal(err)
		}
		eventually(t, "change 1 abandoned", func() bool {
			return e.call("GET", "/sets/payments-retry/changes/1", reader, nil).body["state"] == "abandoned"
		})
		// A pull request opened in Forgejo directly shows up as a change.
		if _, err := e.bot.As("dan").CreatePull(ctx, "design", "payments-retry", "feature/extra", "main", "Extra", ""); err != nil {
			t.Fatal(err)
		}
		eventually(t, "change from Forgejo", func() bool {
			r := e.call("GET", "/sets/payments-retry/changes?state=draft", reader, nil)
			return r.status == 200 && len(r.body["changes"].([]any)) == 1
		})
		tl := e.want(e.call("GET", "/sets/payments-retry/timeline", reader, nil), 200)
		if n := len(tl.body["events"].([]any)); n != 2 {
			t.Fatalf("timeline: %s", tl.raw)
		}
	})

	t.Run("resync rebuilds the index", func(t *testing.T) {
		if _, err := e.s.DB.Exec(ctx, `delete from lifecycle_event; delete from review_round; delete from change`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.DB.Exec(ctx, `update doc_set set stage = 'drafting'`); err != nil {
			t.Fatal(err)
		}
		if n, err := e.s.Resync(ctx, ""); err != nil || n != 2 {
			t.Fatalf("resync: %d %v", n, err)
		}
		st := e.want(e.call("GET", "/sets/payments-retry", reader, nil), 200)
		if st.body["stage"] != "baseline" {
			t.Fatalf("stage after resync: %s", st.raw)
		}
		cs := e.want(e.call("GET", "/sets/payments-retry/changes", reader, nil), 200)
		if n := len(cs.body["changes"].([]any)); n != 2 {
			t.Fatalf("changes after resync: %s", cs.raw)
		}
		c1 := e.want(e.call("GET", "/sets/payments-retry/changes/1", reader, nil), 200)
		if c1.body["state"] != "abandoned" || len(c1.body["round_list"].([]any)) != 1 {
			t.Fatalf("change 1 after resync: %s", c1.raw)
		}
	})

	t.Run("hook signatures", func(t *testing.T) {
		hooks, _ := e.bot.OrgHooks(ctx, "design")
		u := hooks[0].Config["url"]
		r, err := http.Post(u, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		if r.StatusCode != 401 {
			t.Fatalf("unsigned hook: %d", r.StatusCode)
		}
	})

	t.Run("mcp", func(t *testing.T) {
		session := func(tok string) *mcp.ClientSession {
			c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
			s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp/docs", HTTPClient: &http.Client{Transport: bearer(tok)}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			return s
		}
		// The web app's tokens don't work here.
		req, _ := http.NewRequest("POST", e.srv.URL+"/mcp/docs", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+dan)
		if r, _ := http.DefaultClient.Do(req); r.StatusCode != 401 {
			t.Fatalf("web token on MCP: %d", r.StatusCode)
		}
		rs := session(e.token(public, "rita@example.com", "docs"))
		tl, err := rs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range tl.Tools {
			if strings.Contains(tool.Name, "accept") || strings.Contains(tool.Name, "approve") || strings.Contains(tool.Name, "stage") {
				t.Fatalf("MCP has %s", tool.Name)
			}
		}
		text := func(r *mcp.CallToolResult, err error) (string, bool) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			return r.Content[0].(*mcp.TextContent).Text, r.IsError
		}
		out, isErr := text(rs.CallTool(ctx, &mcp.CallToolParams{Name: "find_doc_sets", Arguments: map[string]any{"devlog": 903}}))
		if isErr || !strings.Contains(out, "retry-storm") {
			t.Fatalf("find: %s", out)
		}
		out, _ = text(rs.CallTool(ctx, &mcp.CallToolParams{Name: "find_doc_sets", Arguments: map[string]any{"devlog": 4242}}))
		if !strings.Contains(out, "create_doc_set_hint") {
			t.Fatalf("hint: %s", out)
		}
		out, isErr = text(rs.CallTool(ctx, &mcp.CallToolParams{Name: "read_doc", Arguments: map[string]any{"set": "retry-storm", "path": "problem.md", "ref": "feature/initial"}}))
		if isErr || !strings.Contains(out, "# Retry storm") {
			t.Fatalf("read_doc: %s", out)
		}
		out, isErr = text(rs.CallTool(ctx, &mcp.CallToolParams{Name: "query", Arguments: map[string]any{"sql": "select slug from doc_set order by slug"}}))
		if isErr || !strings.Contains(out, "payments-retry") {
			t.Fatalf("query: %s", out)
		}
		out, isErr = text(rs.CallTool(ctx, &mcp.CallToolParams{Name: "query", Arguments: map[string]any{"sql": "select * from idempotency"}}))
		if !isErr {
			t.Fatalf("idempotency is readable: %s", out)
		}
		out, isErr = text(rs.CallTool(ctx, &mcp.CallToolParams{Name: "create_doc_set", Arguments: map[string]any{"kind": "fix", "title": "No", "slug": "no-way"}}))
		if !isErr || !strings.Contains(out, "docs-write") {
			t.Fatalf("reader created a set: %s", out)
		}
		ws := session(e.token(public, "dan@example.com", "docs-write"))
		out, isErr = text(ws.CallTool(ctx, &mcp.CallToolParams{Name: "create_doc_set", Arguments: map[string]any{"kind": "fix", "title": "Via MCP", "slug": "via-mcp", "devlog": []int{77}}}))
		if isErr {
			t.Fatalf("create via MCP: %s", out)
		}
		cs, err := e.bot.Commits(ctx, "design", "via-mcp", "main", "", 1) // edited in place: the template is on main
		if err != nil || !strings.Contains(cs[0].Message, "Via: mcp (test-client)") {
			t.Fatalf("MCP trailer: %v %v", cs, err)
		}
		out, isErr = text(ws.CallTool(ctx, &mcp.CallToolParams{Name: "link_id", Arguments: map[string]any{"set": "via-mcp", "kind": "design", "value": 5}}))
		if isErr || !strings.Contains(out, `"design": [`) {
			t.Fatalf("link_id: %s", out)
		}
	})
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}
