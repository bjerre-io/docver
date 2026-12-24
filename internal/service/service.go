// Package service is docver's service layer: the rules for doc sets, external IDs,
// changes and lifecycle tags, shared by the JSON API and the MCP tools so both behave
// the same. Forgejo holds git, pull requests and reviews; the docs database indexes
// them and holds what Forgejo has no place for.
package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bjerre-io/docver/internal/assets"
	"github.com/bjerre-io/docver/internal/auth"
	"github.com/bjerre-io/docver/internal/beads"
	"github.com/bjerre-io/docver/internal/forgejo"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Config struct {
	Org           string // Forgejo organization of the doc sets: design
	Bot           string // docver's Forgejo user: docver
	PublicForgejo string // https://git.bjerre.io, for links
	HookURL       string // what Forgejo calls: http://127.0.0.1:8107/hook
	AssetBase     string // public URL of images: https://design.bjerre.io/a/ ("": no images)
	WebBase       string // the web app, for links in references: https://design.bjerre.io
	Version       string
}

type Service struct {
	DB  *pgxpool.Pool
	FJ  *forgejo.Client
	Log *slog.Logger
	Cfg Config
	// Assets stores images (R2); nil when it isn't configured.
	Assets assets.Store
	// Transcripts stores agent sessions' raw transcripts (R2, private); nil when it
	// isn't configured: sessions are then kept as indexes only.
	Transcripts assets.Blobs
	// Beads reads beads from the Dolt server; nil when it isn't configured.
	Beads *beads.Client

	mu          sync.Mutex
	hookSecret  []byte
	writersTeam int64
	verified    map[string]time.Time // username → when its Forgejo account was checked
	// missingLogged: databases a docver.yaml names that the Dolt server doesn't have,
	// logged once each (only the poller touches it).
	missingLogged map[string]bool
}

func New(db *pgxpool.Pool, fj *forgejo.Client, log *slog.Logger, cfg Config) *Service {
	return &Service{DB: db, FJ: fj, Log: log, Cfg: cfg, verified: map[string]time.Time{}, missingLogged: map[string]bool{}}
}

// Problem is an error the caller can act on, sent as application/problem+json
// (RFC 9457) by the API and as a tool error by MCP. Extra adds members such as gate,
// conflict or create.
type Problem struct {
	Status int
	Title  string
	Detail string
	Extra  map[string]any
}

func (p *Problem) Error() string { return p.Title + ": " + p.Detail }

func problem(status int, title, detail string, kv ...any) *Problem {
	p := &Problem{Status: status, Title: title, Detail: detail}
	if len(kv) > 0 {
		p.Extra = map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			p.Extra[kv[i].(string)] = kv[i+1]
		}
	}
	return p
}

func notFound(what string) *Problem     { return problem(404, "Not found", what) }
func badRequest(detail string) *Problem { return problem(400, "Bad request", detail) }

var (
	slugRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)
	lifecycleRe = regexp.MustCompile(`^(review/[0-9]+\.[0-9]+|accepted/[0-9]+|pqa/[0-9]+|final/[0-9]+)$`)
	reviewRe    = regexp.MustCompile(`^review/([0-9]+)\.([0-9]+)$`)
	branchRe    = regexp.MustCompile(`^(feature|fix)/[a-z0-9][a-z0-9-]{0,62}$`)
)

// ProtectedTags may be created only by the bot.
var ProtectedTags = []string{"review/*", "accepted/*", "pqa/*", "final/*"}

// HookEvents are the org webhook's events.
var HookEvents = []string{
	"create", "delete", "push", "pull_request", "pull_request_sync",
	"pull_request_review_approved", "pull_request_review_rejected", "pull_request_review_comment",
}

// Setup checks the bot and makes sure the organization, its teams and the org webhook
// exist. The webhook secret is new on every start and lives only in memory: the hook
// is made again here with it, so nothing has to be stored.
func (s *Service) Setup(ctx context.Context) error {
	me, err := s.FJ.Me(ctx)
	if err != nil {
		return fmt.Errorf("forgejo token: %w", err)
	}
	if me.Login != s.Cfg.Bot || !me.IsAdmin {
		return fmt.Errorf("forgejo token belongs to %q (admin %v), want admin %q", me.Login, me.IsAdmin, s.Cfg.Bot)
	}
	ok, err := s.FJ.OrgExists(ctx, s.Cfg.Org)
	if err != nil {
		return err
	}
	if !ok {
		if err := s.FJ.CreateOrg(ctx, s.Cfg.Org, "Design documents"); err != nil {
			return fmt.Errorf("create org %s: %w", s.Cfg.Org, err)
		}
		s.Log.Info("created organization", "org", s.Cfg.Org)
	}
	teams, err := s.FJ.Teams(ctx, s.Cfg.Org)
	if err != nil {
		return err
	}
	find := func(name string) int64 {
		for _, t := range teams {
			if t.Name == name {
				return t.ID
			}
		}
		return 0
	}
	writers := find("writers")
	if writers == 0 {
		t, err := s.FJ.CreateTeam(ctx, s.Cfg.Org, "writers", "write", "People in the Rauthy group docs-write (kept by docver)")
		if err != nil {
			return fmt.Errorf("create team writers: %w", err)
		}
		writers = t.ID
	}

	secret := make([]byte, 32)
	rand.Read(secret)
	hexSecret := hex.EncodeToString(secret)
	hooks, err := s.FJ.OrgHooks(ctx, s.Cfg.Org)
	if err != nil {
		return err
	}
	// Forgejo keeps a hook's secret when the hook is edited, so the old hook goes and
	// a new one comes with this start's secret.
	for _, h := range hooks {
		if h.Config["url"] == s.Cfg.HookURL {
			if err := s.FJ.DeleteOrgHook(ctx, s.Cfg.Org, h.ID); err != nil {
				return fmt.Errorf("org webhook: %w", err)
			}
		}
	}
	if err := s.FJ.CreateOrgHook(ctx, s.Cfg.Org, s.Cfg.HookURL, hexSecret, HookEvents); err != nil {
		return fmt.Errorf("org webhook: %w", err)
	}
	s.mu.Lock()
	s.hookSecret = []byte(hexSecret)
	s.writersTeam = writers
	s.mu.Unlock()
	// Direct editing: the bot pushes to main. Sets made before that allowed nobody to.
	rows, err := s.DB.Query(ctx, `select slug from doc_set order by slug`)
	if err != nil {
		return err
	}
	slugs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, slug := range slugs {
		if err := s.FJ.AllowPush(ctx, s.Cfg.Org, slug, "main", []string{s.Cfg.Bot}); err != nil && !forgejo.IsStatus(err, 404) {
			return fmt.Errorf("branch protection of %s: %w", slug, err)
		}
		if err := s.adoptInitial(ctx, slug); err != nil {
			s.Log.Error("adopt the first change", "set", slug, "err", err)
		}
	}
	return nil
}

// HookSecret is the secret Forgejo signs webhook bodies with.
func (s *Service) HookSecret() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hookSecret
}

// authorOf is the git author for a commit the bot makes on someone's behalf.
func (s *Service) authorOf(ctx context.Context, user string) (string, string, error) {
	u, err := s.FJ.User(ctx, user)
	if err != nil {
		return "", "", err
	}
	email := u.Email
	if email == "" {
		email = user + "@noreply." + strings.TrimPrefix(strings.TrimPrefix(s.Cfg.PublicForgejo, "https://"), "http://")
	}
	return user, email, nil
}

// actor returns the Forgejo username to act as for a write, after checking that the
// account exists and has the token's email, and that it can write to the org's repos.
func (s *Service) actor(ctx context.Context, who *auth.Who) (string, error) {
	if who == nil || !who.CanWrite {
		return "", problem(403, "Forbidden", "writing needs the Rauthy group docs-write", "gate", "docs-write")
	}
	u := who.Username
	if u == "" || u == s.Cfg.Bot {
		return "", problem(403, "Forbidden", "the token's email doesn't map to a Forgejo user")
	}
	s.mu.Lock()
	at, ok := s.verified[u]
	team := s.writersTeam
	s.mu.Unlock()
	if ok && time.Since(at) < 10*time.Minute {
		return u, nil
	}
	fu, err := s.FJ.User(ctx, u)
	if forgejo.IsStatus(err, 404) {
		return "", problem(409, "No Forgejo account", fmt.Sprintf("sign in to %s once, so Forgejo has the account %q", s.Cfg.PublicForgejo, u), "gate", "forgejo-account")
	}
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(fu.Email, who.Email) {
		return "", problem(403, "Forbidden", fmt.Sprintf("the Forgejo account %q has another email than the token", u))
	}
	if team != 0 {
		member, err := s.FJ.IsTeamMember(ctx, team, u)
		if err != nil {
			return "", err
		}
		if !member {
			if err := s.FJ.AddTeamMember(ctx, team, u); err != nil {
				return "", fmt.Errorf("add %s to writers: %w", u, err)
			}
		}
	}
	s.mu.Lock()
	s.verified[u] = time.Now()
	s.mu.Unlock()
	return u, nil
}

// trailer is the commit message trailer for writes through MCP.
func trailer(who *auth.Who) string {
	if who != nil && who.Via == "mcp" {
		c := who.Client
		if c == "" {
			c = "unknown client"
		}
		return "\n\nVia: mcp (" + c + ")"
	}
	return ""
}

// Doc sets

type IDs struct {
	Design []int `json:"design"`
	Devlog []int `json:"devlog"`
}

type Change struct {
	Number   int       `json:"number"`
	Branch   string    `json:"branch"`
	Title    string    `json:"title"`
	State    string    `json:"state"`
	HeadSHA  string    `json:"head_sha"`
	OpenedBy string    `json:"opened_by"`
	OpenedAt time.Time `json:"opened_at"`
	Rounds   int       `json:"rounds"`
	URL      string    `json:"url"`
}

type Set struct {
	Slug      string          `json:"slug"`
	Kind      string          `json:"kind"`
	Title     string          `json:"title"`
	Stage     string          `json:"stage"`
	IDs       IDs             `json:"ids"`
	Template  string          `json:"template,omitempty"`
	Policy    json.RawMessage `json:"policy,omitempty"`
	CreatedBy string          `json:"created_by,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	RepoURL   string          `json:"repo_url"`
	// From the set's docver.yaml: the code repo it belongs to, and its beads.
	Repos       []string          `json:"repos,omitempty"`
	Beads       []BeadsLink       `json:"beads,omitempty"`
	OpenChanges []Change          `json:"open_changes"`
	LatestTags  map[string]string `json:"latest_tags,omitempty"`
}

type NewSet struct {
	Kind     string `json:"kind"`
	Title    string `json:"title"`
	Slug     string `json:"slug"`
	DesignID int    `json:"design_id,omitempty"`
	Design   []int  `json:"design,omitempty"`
	Devlog   []int  `json:"devlog,omitempty"`
	// Editing: "direct" (default): the templates go on main and the set is edited in
	// place. "reviewed": they go on feature/initial as change 1, accepted into main.
	Editing string `json:"editing,omitempty"`
}

func cleanIDs(xs []int, what string) ([]int, error) {
	out := []int{}
	for _, x := range xs {
		if x <= 0 || x > 1_000_000_000 {
			return nil, badRequest(fmt.Sprintf("%s # %d is out of range", what, x))
		}
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	sort.Ints(out)
	return out, nil
}

func topics(kind string, ids IDs) []string {
	t := []string{"kind-" + kind}
	for _, d := range ids.Design {
		t = append(t, fmt.Sprintf("design-%d", d))
	}
	for _, d := range ids.Devlog {
		t = append(t, fmt.Sprintf("devlog-%d", d))
	}
	return t
}

func (s *Service) repoURL(slug string) string {
	return strings.TrimSuffix(s.Cfg.PublicForgejo, "/") + "/" + s.Cfg.Org + "/" + slug
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// CreateSet makes the repo design/<slug> with a README on main, protects main (only the
// bot pushes or merges) and the lifecycle tags, and sets the topics. A direct set gets
// the kind's templates on main, committed by the bot with the caller as author. A
// reviewed set gets them on feature/initial as the caller, with change 1 open, so
// accepting change 1 is the first baseline.
// The database rows are committed only if every Forgejo step worked; otherwise the
// repo is deleted again.
func (s *Service) CreateSet(ctx context.Context, who *auth.Who, in NewSet) (*Set, error) {
	in.Slug = strings.TrimSpace(in.Slug)
	in.Title = strings.TrimSpace(in.Title)
	if !slices.Contains([]string{"project", "fix"}, in.Kind) {
		return nil, badRequest(`kind must be "project" or "fix"`)
	}
	if !slugRe.MatchString(in.Slug) {
		return nil, badRequest("slug: 2-63 characters, lower-case letters, digits and -, starting with a letter or digit")
	}
	if in.Title == "" || len(in.Title) > 200 {
		return nil, badRequest("title: 1-200 characters")
	}
	if in.Editing == "" {
		in.Editing = EditDirect
	}
	if in.Editing != EditDirect && in.Editing != EditReviewed {
		return nil, badRequest(`editing must be "direct" or "reviewed"`)
	}
	if in.DesignID != 0 {
		in.Design = append(in.Design, in.DesignID)
	}
	var ids IDs
	var err error
	if ids.Design, err = cleanIDs(in.Design, "design"); err != nil {
		return nil, err
	}
	if ids.Devlog, err = cleanIDs(in.Devlog, "dev log"); err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	docs, err := renderTemplates(in.Kind, in.Title, in.Slug, ids)
	if err != nil {
		return nil, err
	}
	template := in.Kind + "@" + s.Cfg.Version

	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	var setID int64
	policy := []byte(`{}`)
	if in.Editing == EditReviewed {
		policy = []byte(`{"editing":"reviewed"}`)
	}
	err = tx.QueryRow(ctx, `insert into doc_set (slug, kind, title, template, created_by, policy) values ($1, $2, $3, $4, $5, $6) returning id`,
		in.Slug, in.Kind, in.Title, template, user, policy).Scan(&setID)
	if isUnique(err) {
		return nil, problem(409, "Conflict", fmt.Sprintf("a doc set %q exists", in.Slug), "conflict", "slug")
	}
	if err != nil {
		return nil, err
	}
	if err := insertIDs(ctx, tx, setID, ids); err != nil {
		return nil, err
	}

	org, fj := s.Cfg.Org, s.FJ
	if _, err := fj.CreateOrgRepo(ctx, org, in.Slug, in.Title); err != nil {
		if forgejo.IsStatus(err, 409) {
			return nil, problem(409, "Conflict", fmt.Sprintf("Forgejo already has %s/%s but the docs database doesn't; run docver resync or pick another slug", org, in.Slug), "conflict", "repo")
		}
		return nil, fmt.Errorf("create repo: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			if err := fj.DeleteRepo(context.WithoutCancel(ctx), org, in.Slug); err != nil {
				s.Log.Error("couldn't delete the half-made repo", "repo", org+"/"+in.Slug, "err", err)
			}
		}
	}()
	if err := fj.ProtectBranch(ctx, org, in.Slug, "main", []string{s.Cfg.Bot}); err != nil {
		return nil, fmt.Errorf("protect main: %w", err)
	}
	for _, p := range ProtectedTags {
		if err := fj.ProtectTags(ctx, org, in.Slug, p, []string{s.Cfg.Bot}); err != nil {
			return nil, fmt.Errorf("protect tags %s: %w", p, err)
		}
	}
	if err := fj.SetTopics(ctx, org, in.Slug, topics(in.Kind, ids)); err != nil {
		return nil, fmt.Errorf("topics: %w", err)
	}
	var changes []forgejo.FileChange
	for _, p := range sortedKeys(docs) {
		changes = append(changes, forgejo.Put(p, docs[p], ""))
	}
	if in.Editing == EditDirect {
		// Edited in place: the templates go straight on main, the caller as author.
		name, email, err := s.authorOf(ctx, user)
		if err != nil {
			return nil, err
		}
		if _, err := fj.ChangeFilesAs(ctx, org, in.Slug, "main", "Create from template "+template+trailer(who), changes, name, email); err != nil {
			return nil, fmt.Errorf("template commit: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		ok = true
		s.Log.Info("created doc set", "set", in.Slug, "kind", in.Kind, "editing", in.Editing, "by", user)
		s.reindexSlug(ctx, in.Slug)
		return s.GetSet(ctx, in.Slug)
	}
	as := fj.As(user)
	if _, err := as.CreateBranch(ctx, org, in.Slug, "feature/initial", "main"); err != nil {
		return nil, fmt.Errorf("branch feature/initial: %w", err)
	}
	commit, err := as.ChangeFiles(ctx, org, in.Slug, "feature/initial", "Create from template "+template+trailer(who), changes)
	if err != nil {
		return nil, fmt.Errorf("template commit: %w", err)
	}
	pr, err := as.CreatePull(ctx, org, in.Slug, "feature/initial", "main", "Initial draft",
		"The "+in.Kind+" documents from the template. Accepting this change makes the first baseline.")
	if err != nil {
		return nil, fmt.Errorf("open change 1: %w", err)
	}
	if _, err := tx.Exec(ctx, `insert into change (doc_set_id, number, branch, title, state, head_sha, opened_by) values ($1, $2, $3, $4, 'draft', $5, $6)
		on conflict (doc_set_id, number) do update set head_sha = excluded.head_sha`,
		setID, pr.Number, "feature/initial", pr.Title, commit.SHA, user); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	ok = true
	s.Log.Info("created doc set", "set", in.Slug, "kind", in.Kind, "by", user)
	return s.GetSet(ctx, in.Slug)
}

func sortedKeys(m map[string]string) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

func insertIDs(ctx context.Context, tx pgx.Tx, setID int64, ids IDs) error {
	for _, d := range ids.Design {
		if _, err := tx.Exec(ctx, `insert into external_id (kind, value, doc_set_id) values ('design', $1, $2) on conflict do nothing`, d, setID); err != nil {
			return err
		}
	}
	for _, d := range ids.Devlog {
		if _, err := tx.Exec(ctx, `insert into external_id (kind, value, doc_set_id) values ('devlog', $1, $2) on conflict do nothing`, d, setID); err != nil {
			return err
		}
	}
	return nil
}

const setColumns = `s.id, s.slug, s.kind::text, s.title, s.stage::text, s.template, s.policy, s.created_by, s.created_at,
	coalesce((select array_agg(value order by value) from external_id e where e.doc_set_id = s.id and e.kind = 'design'), '{}'),
	coalesce((select array_agg(value order by value) from external_id e where e.doc_set_id = s.id and e.kind = 'devlog'), '{}'),
	s.repos, s.beads`

func scanSet(row pgx.Row) (int64, *Set, error) {
	var id int64
	var st Set
	var design, devlog []int32
	var bl []byte
	if err := row.Scan(&id, &st.Slug, &st.Kind, &st.Title, &st.Stage, &st.Template, &st.Policy, &st.CreatedBy, &st.CreatedAt, &design, &devlog, &st.Repos, &bl); err != nil {
		return 0, nil, err
	}
	st.IDs = IDs{Design: ints(design), Devlog: ints(devlog)}
	if len(bl) > 2 {
		_ = json.Unmarshal(bl, &st.Beads)
	}
	return id, &st, nil
}

func ints(xs []int32) []int {
	out := make([]int, len(xs))
	for i, x := range xs {
		out[i] = int(x)
	}
	return out
}

func (s *Service) setID(ctx context.Context, slug string) (int64, error) {
	var id int64
	err := s.DB.QueryRow(ctx, `select id from doc_set where slug = $1`, slug).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, notFound(fmt.Sprintf("no doc set %q", slug))
	}
	return id, err
}

// GetSet returns a set with its IDs, open changes and newest lifecycle tags.
func (s *Service) GetSet(ctx context.Context, slug string) (*Set, error) {
	id, st, err := scanSet(s.DB.QueryRow(ctx, `select `+setColumns+` from doc_set s where s.slug = $1`, slug))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Sprintf("no doc set %q", slug))
	}
	if err != nil {
		return nil, err
	}
	st.RepoURL = s.repoURL(st.Slug)
	if st.OpenChanges, err = s.changes(ctx, id, st.Slug, []string{"draft", "in_review", "changes_requested", "approved"}); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `select distinct on (split_part(tag, '/', 1)) split_part(tag, '/', 1), tag
		from lifecycle_event where doc_set_id = $1 order by split_part(tag, '/', 1), at desc, id desc`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	st.LatestTags = map[string]string{}
	for rows.Next() {
		var k, t string
		if err := rows.Scan(&k, &t); err != nil {
			return nil, err
		}
		st.LatestTags[k] = t
	}
	return st, rows.Err()
}

func (s *Service) changes(ctx context.Context, setID int64, slug string, states []string) ([]Change, error) {
	q := `select c.number, c.branch, c.title, c.state::text, c.head_sha, c.opened_by, c.opened_at,
		(select count(*) from review_round r where r.doc_set_id = c.doc_set_id and r.number = c.number)
		from change c where c.doc_set_id = $1 and (coalesce(cardinality($2::text[]), 0) = 0 or c.state::text = any($2)) order by c.number desc`
	rows, err := s.DB.Query(ctx, q, setID, states)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Change{}
	for rows.Next() {
		var c Change
		if err := rows.Scan(&c.Number, &c.Branch, &c.Title, &c.State, &c.HeadSHA, &c.OpenedBy, &c.OpenedAt, &c.Rounds); err != nil {
			return nil, err
		}
		c.URL = fmt.Sprintf("%s/pulls/%d", s.repoURL(slug), c.Number)
		out = append(out, c)
	}
	return out, rows.Err()
}

type Filter struct {
	Kind   string
	Stage  string
	Q      string
	Design int
	Devlog int
	Cursor int64 // the last id of the previous page
	Limit  int
}

type SetPage struct {
	Sets       []Set  `json:"sets"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// ListSets searches sets, newest first.
func (s *Service) ListSets(ctx context.Context, f Filter) (*SetPage, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	q := `select ` + setColumns + `,
		(select count(*) from change c where c.doc_set_id = s.id and c.state not in ('accepted', 'abandoned'))
		from doc_set s
		where ($1 = '' or s.kind::text = $1) and ($2 = '' or s.stage::text = $2)
		  and ($3 = '' or s.title ilike '%' || $3 || '%' or s.slug ilike '%' || $3 || '%')
		  and ($4 = 0 or exists (select 1 from external_id e where e.doc_set_id = s.id and e.kind = 'design' and e.value = $4))
		  and ($5 = 0 or exists (select 1 from external_id e where e.doc_set_id = s.id and e.kind = 'devlog' and e.value = $5))
		  and ($6 = 0 or s.id < $6)
		order by s.id desc limit $7`
	rows, err := s.DB.Query(ctx, q, f.Kind, f.Stage, escapeLike(f.Q), f.Design, f.Devlog, f.Cursor, f.Limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := &SetPage{Sets: []Set{}}
	var lastID int64
	for rows.Next() {
		var id int64
		var st Set
		var design, devlog []int32
		var open int
		var bl []byte
		if err := rows.Scan(&id, &st.Slug, &st.Kind, &st.Title, &st.Stage, &st.Template, &st.Policy, &st.CreatedBy, &st.CreatedAt, &design, &devlog, &st.Repos, &bl, &open); err != nil {
			return nil, err
		}
		if len(bl) > 2 {
			_ = json.Unmarshal(bl, &st.Beads)
		}
		if len(page.Sets) == f.Limit {
			page.NextCursor = fmt.Sprint(lastID)
			break
		}
		st.IDs = IDs{Design: ints(design), Devlog: ints(devlog)}
		st.RepoURL = s.repoURL(st.Slug)
		st.Policy = nil
		st.OpenChanges = make([]Change, 0)
		_ = open
		page.Sets = append(page.Sets, st)
		lastID = id
	}
	return page, rows.Err()
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.TrimSpace(s))
}

// Lookup returns the sets that carry a design # or dev log #. None is a 404 problem
// whose create member prefills a new set; sets are never created from a number.
func (s *Service) Lookup(ctx context.Context, kind string, value int) ([]Set, error) {
	f := Filter{Limit: 200}
	switch kind {
	case "design":
		f.Design = value
	case "devlog":
		f.Devlog = value
	default:
		return nil, badRequest(`look up by design or devlog`)
	}
	if value <= 0 {
		return nil, badRequest("the number must be positive")
	}
	page, err := s.ListSets(ctx, f)
	if err != nil {
		return nil, err
	}
	if len(page.Sets) == 0 {
		hint := map[string]any{"kind": "project", "design": []int{value}}
		what := "design"
		if kind == "devlog" {
			hint = map[string]any{"kind": "fix", "devlog": []int{value}}
			what = "dev log"
		}
		return nil, problem(404, "Not found", fmt.Sprintf("no doc set carries %s # %d; create one if the user wants it", what, value), "create", hint)
	}
	return page.Sets, nil
}

type SetPatch struct {
	Title  *string          `json:"title,omitempty"`
	Design *[]int           `json:"design,omitempty"` // replaces the list
	Devlog *[]int           `json:"devlog,omitempty"`
	Policy *json.RawMessage `json:"policy,omitempty"`
}

// PatchSet changes a set's title, IDs (topics follow) or policy (docs-accept).
func (s *Service) PatchSet(ctx context.Context, who *auth.Who, slug string, p SetPatch) (*Set, error) {
	if _, err := s.actor(ctx, who); err != nil {
		return nil, err
	}
	if p.Policy != nil && !who.CanAccept {
		return nil, problem(403, "Forbidden", "changing the acceptance policy needs docs-accept", "gate", "docs-accept")
	}
	st, err := s.GetSet(ctx, slug)
	if err != nil {
		return nil, err
	}
	id, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	ids := st.IDs
	if p.Design != nil {
		if ids.Design, err = cleanIDs(*p.Design, "design"); err != nil {
			return nil, err
		}
	}
	if p.Devlog != nil {
		if ids.Devlog, err = cleanIDs(*p.Devlog, "dev log"); err != nil {
			return nil, err
		}
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if p.Title != nil {
		t := strings.TrimSpace(*p.Title)
		if t == "" || len(t) > 200 {
			return nil, badRequest("title: 1-200 characters")
		}
		if _, err := tx.Exec(ctx, `update doc_set set title = $2 where id = $1`, id, t); err != nil {
			return nil, err
		}
		if err := s.FJ.EditRepo(ctx, s.Cfg.Org, slug, map[string]any{"description": t}); err != nil {
			return nil, err
		}
	}
	if p.Policy != nil {
		var m map[string]any
		if err := json.Unmarshal(*p.Policy, &m); err != nil {
			return nil, badRequest("policy must be a JSON object")
		}
		if _, err := tx.Exec(ctx, `update doc_set set policy = $2 where id = $1`, id, []byte(*p.Policy)); err != nil {
			return nil, err
		}
	}
	if p.Design != nil || p.Devlog != nil {
		if _, err := tx.Exec(ctx, `delete from external_id where doc_set_id = $1`, id); err != nil {
			return nil, err
		}
		if err := insertIDs(ctx, tx, id, ids); err != nil {
			return nil, err
		}
		if err := s.FJ.SetTopics(ctx, s.Cfg.Org, slug, topics(st.Kind, ids)); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetSet(ctx, slug)
}

// LinkID adds one design # or dev log # to a set.
func (s *Service) LinkID(ctx context.Context, who *auth.Who, slug, kind string, value int) (*Set, error) {
	st, err := s.GetSet(ctx, slug)
	if err != nil {
		return nil, err
	}
	switch kind {
	case "design":
		d := append(slices.Clone(st.IDs.Design), value)
		return s.PatchSet(ctx, who, slug, SetPatch{Design: &d})
	case "devlog":
		d := append(slices.Clone(st.IDs.Devlog), value)
		return s.PatchSet(ctx, who, slug, SetPatch{Devlog: &d})
	}
	return nil, badRequest(`kind must be "design" or "devlog"`)
}

// Timeline

type Event struct {
	Tag     string    `json:"tag"`
	Commit  string    `json:"commit"`
	Actor   string    `json:"actor"`
	Note    string    `json:"note,omitempty"`
	At      time.Time `json:"at"`
	URL     string    `json:"url"`
	Compare string    `json:"compare_url,omitempty"`
}

func (s *Service) Timeline(ctx context.Context, slug string) ([]Event, error) {
	id, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `select tag, commit_sha, actor, coalesce(note, ''), at from lifecycle_event where doc_set_id = $1 order by at, id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Tag, &e.Commit, &e.Actor, &e.Note, &e.At); err != nil {
			return nil, err
		}
		e.URL = s.repoURL(slug) + "/src/tag/" + e.Tag
		out = append(out, e)
	}
	return out, rows.Err()
}

// Changes

func (s *Service) Changes(ctx context.Context, slug, state string) ([]Change, error) {
	id, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	var states []string
	if state != "" {
		states = []string{state}
	}
	return s.changes(ctx, id, slug, states)
}

type Round struct {
	Round       int       `json:"round"`
	Tag         string    `json:"tag"`
	Commit      string    `json:"commit"`
	SubmittedBy string    `json:"submitted_by"`
	At          time.Time `json:"at"`
}

type ChangeDetail struct {
	Change
	Rounds    []Round       `json:"round_list"`
	Reviews   []ReviewEntry `json:"reviews"`
	Policy    *Policy       `json:"policy,omitempty"`
	Mergeable *bool         `json:"mergeable,omitempty"`
	// Gates: what accepting needs, in the order accept checks them (open changes only).
	Gates      []Gate `json:"gates,omitempty"`
	Acceptable bool   `json:"acceptable"`
	// UnsavedDrafts: people's drafts on the branch that aren't committed (a warning
	// for the accept dialog; it doesn't block).
	UnsavedDrafts []Editor `json:"unsaved_drafts,omitempty"`
}

func (s *Service) GetChange(ctx context.Context, slug string, number int) (*ChangeDetail, error) {
	id, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	all, err := s.changes(ctx, id, slug, nil)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(all, func(c Change) bool { return c.Number == number })
	if i < 0 {
		return nil, notFound(fmt.Sprintf("no change %d in %q", number, slug))
	}
	d := &ChangeDetail{Change: all[i], Rounds: []Round{}}
	rows, err := s.DB.Query(ctx, `select round, commit_sha, submitted_by, at from review_round where doc_set_id = $1 and number = $2 order by round`, id, number)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r Round
		if err := rows.Scan(&r.Round, &r.Commit, &r.SubmittedBy, &r.At); err != nil {
			rows.Close()
			return nil, err
		}
		r.Tag = fmt.Sprintf("review/%d.%d", number, r.Round)
		d.Rounds = append(d.Rounds, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if d.Reviews, err = s.reviews(ctx, id, number, d.HeadSHA); err != nil {
		return nil, err
	}
	if !slices.Contains(openStates, d.State) {
		return d, nil
	}
	c, err := s.loadChange(ctx, slug, number)
	if err != nil {
		return nil, err
	}
	p, err := policyFor(c.kind, c.policy)
	if err != nil {
		return nil, err
	}
	d.Policy = &p
	pr, err := s.settledPull(ctx, slug, number, 2*time.Second)
	if err != nil {
		return nil, err
	}
	d.HeadSHA = pr.Head.SHA
	for i := range d.Reviews {
		d.Reviews[i].Current = d.Reviews[i].HeadSHA == pr.Head.SHA
	}
	d.Mergeable = &pr.Mergeable
	if d.Gates, _, err = s.gates(ctx, c, pr); err != nil {
		return nil, err
	}
	d.Acceptable = !slices.ContainsFunc(d.Gates, func(g Gate) bool { return !g.OK })
	if d.UnsavedDrafts, err = s.unsavedDrafts(ctx, id, d.Branch); err != nil {
		return nil, err
	}
	return d, nil
}

// ChangesAcross lists changes in every set, e.g. everything open.
func (s *Service) ChangesAcross(ctx context.Context, state, openedBy string) ([]map[string]any, error) {
	rows, err := s.DB.Query(ctx, `select s.slug, c.number, c.title, c.state::text, c.branch, c.opened_by, c.opened_at
		from change c join doc_set s on s.id = c.doc_set_id
		where ($1 = '' and c.state not in ('accepted', 'abandoned') or c.state::text = $1) and ($2 = '' or c.opened_by = $2)
		order by c.opened_at desc limit 200`, state, openedBy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var slug, title, st, branch, by string
		var n int
		var at time.Time
		if err := rows.Scan(&slug, &n, &title, &st, &branch, &by, &at); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"set": slug, "number": n, "title": title, "state": st, "branch": branch,
			"opened_by": by, "opened_at": at, "url": fmt.Sprintf("%s/pulls/%d", s.repoURL(slug), n)})
	}
	return out, rows.Err()
}
