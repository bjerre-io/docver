package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bjerre-io/docver/internal/auth"
	"github.com/bjerre-io/docver/internal/forgejo"
	"github.com/jackc/pgx/v5"
)

// Acceptance policy: the kind's defaults, overridden by the set's policy column.

type Policy struct {
	Approvals int  `json:"approvals"`  // approvals needed, from docs-accept
	AllowSelf bool `json:"allow_self"` // the change's author may approve it (recorded as self-accepted)
	Rounds    int  `json:"rounds"`     // review rounds that must have been submitted
	// Editing: "direct" (the default) edits main in place, through docver; branches and
	// changes are optional. "reviewed": main changes only by accepting a change.
	Editing string `json:"editing,omitempty"`
}

const (
	EditDirect   = "direct"
	EditReviewed = "reviewed"
)

// editing is the set's editing mode, with its id.
func (s *Service) editing(ctx context.Context, slug string) (int64, string, error) {
	var id int64
	var kind string
	var pol []byte
	err := s.DB.QueryRow(ctx, `select id, kind::text, policy from doc_set where slug = $1`, slug).Scan(&id, &kind, &pol)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", notFound(fmt.Sprintf("no doc set %q", slug))
	}
	if err != nil {
		return 0, "", err
	}
	p, err := policyFor(kind, pol)
	return id, p.Editing, err
}

// writableBranch says whether the caller may commit or keep drafts on branch: a
// feature or fix branch always, main only in a direct set.
func (s *Service) writableBranch(ctx context.Context, slug, branch string) error {
	if branch == "main" {
		_, mode, err := s.editing(ctx, slug)
		if err != nil {
			return err
		}
		if mode != EditDirect {
			return problem(409, "Conflict", "this set is reviewed: main only changes by accepting a change; commit to a feature or fix branch", "conflict", "main")
		}
		return nil
	}
	if !branchRe.MatchString(branch) {
		return badRequest("branch must be main (direct sets), feature/<slug> or fix/<slug>")
	}
	return nil
}

func policyFor(kind string, override []byte) (Policy, error) {
	p := Policy{Approvals: 1, AllowSelf: true, Rounds: 1}
	if kind == "fix" {
		p.Rounds = 0
	}
	if len(override) > 0 {
		if err := json.Unmarshal(override, &p); err != nil {
			return p, fmt.Errorf("the set's policy isn't valid: %w", err)
		}
	}
	if p.Approvals < 0 {
		p.Approvals = 0
	}
	if p.Rounds < 0 {
		p.Rounds = 0
	}
	if p.Editing == "" {
		p.Editing = EditDirect
	}
	if p.Editing != EditDirect && p.Editing != EditReviewed {
		return p, fmt.Errorf(`the set's policy isn't valid: editing must be "direct" or "reviewed"`)
	}
	return p, nil
}

var openStates = []string{"draft", "in_review", "changes_requested", "approved"}

// changeRow is a change with what the write paths need about its set.
type changeRow struct {
	setID    int64
	slug     string
	kind     string
	policy   []byte
	number   int
	branch   string
	title    string
	state    string
	head     string
	openedBy string
}

func (s *Service) loadChange(ctx context.Context, slug string, number int) (*changeRow, error) {
	c := &changeRow{slug: slug, number: number}
	err := s.DB.QueryRow(ctx, `select s.id, s.kind::text, s.policy, c.branch, c.title, c.state::text, c.head_sha, c.opened_by
		from change c join doc_set s on s.id = c.doc_set_id where s.slug = $1 and c.number = $2`, slug, number).
		Scan(&c.setID, &c.kind, &c.policy, &c.branch, &c.title, &c.state, &c.head, &c.openedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := s.setID(ctx, slug); err != nil {
			return nil, err
		}
		return nil, notFound(fmt.Sprintf("no change %d in %q", number, slug))
	}
	return c, err
}

func (c *changeRow) mustBeOpen() error {
	if !slices.Contains(openStates, c.state) {
		return problem(409, "Conflict", fmt.Sprintf("change %d is %s", c.number, c.state), "conflict", "change-closed")
	}
	return nil
}

func (s *Service) setState(ctx context.Context, c *changeRow, state, head string) error {
	_, err := s.DB.Exec(ctx, `update change set state = $3::change_state, head_sha = coalesce(nullif($4, ''), head_sha)
		where doc_set_id = $1 and number = $2`, c.setID, c.number, state, head)
	if err == nil {
		c.state = state
	}
	return err
}

// staleHead is the problem for a request made against a head that has moved on.
func staleHead(head string) *Problem {
	return problem(409, "Conflict", "the branch has new commits since this was loaded; reload and look again", "conflict", "stale-head", "head", head)
}

// settledPull reads a pull request. Forgejo reports mergeable false while it is still
// checking after a push, so an open one that isn't mergeable is read again for up to
// wait before that is taken as a conflict.
func (s *Service) settledPull(ctx context.Context, slug string, number int, wait time.Duration) (*forgejo.Pull, error) {
	deadline := time.Now().Add(wait)
	for {
		pr, err := s.FJ.Pull(ctx, s.Cfg.Org, slug, int64(number))
		if err != nil || pr.Mergeable || pr.State != "open" || time.Now().After(deadline) {
			return pr, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Gates

// Gate is one condition for acceptance, in the order accept checks them.
type Gate struct {
	Gate   string `json:"gate"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type verdicts struct {
	approvers []string // current approvals that count
	stale     []string // approvals made on an older head
	blockers  []string // open requests for changes
}

// verdictsOn reads each reviewer's latest approve or request_changes.
func (s *Service) verdictsOn(ctx context.Context, c *changeRow, head string, p Policy) (verdicts, error) {
	var v verdicts
	rows, err := s.DB.Query(ctx, `select distinct on (reviewer) reviewer, verdict::text, head_sha from review
		where doc_set_id = $1 and number = $2 and verdict <> 'comment' order by reviewer, at desc, id desc`, c.setID, c.number)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var who, verdict, sha string
		if err := rows.Scan(&who, &verdict, &sha); err != nil {
			return v, err
		}
		switch {
		case verdict == "request_changes":
			v.blockers = append(v.blockers, who)
		case sha != head:
			v.stale = append(v.stale, who)
		case who == c.openedBy && !p.AllowSelf:
			// the author's own approval doesn't count under this policy
		default:
			v.approvers = append(v.approvers, who)
		}
	}
	return v, rows.Err()
}

func (v verdicts) gate(p Policy) Gate {
	g := Gate{Gate: "approvals", OK: len(v.approvers) >= p.Approvals && len(v.blockers) == 0}
	switch {
	case len(v.blockers) > 0:
		g.Detail = "changes requested by " + strings.Join(v.blockers, ", ")
	case !g.OK:
		g.Detail = fmt.Sprintf("%d of %d approvals on the current head", len(v.approvers), p.Approvals)
		if len(v.stale) > 0 {
			g.Detail += "; stale (made before the last commit): " + strings.Join(v.stale, ", ")
		}
	default:
		g.Detail = "approved by " + strings.Join(v.approvers, ", ")
		if len(v.approvers) == 0 {
			g.Detail = "no approval needed"
		}
	}
	return g
}

// gates checks everything accept checks except the caller and the head the caller saw.
func (s *Service) gates(ctx context.Context, c *changeRow, pr *forgejo.Pull) ([]Gate, verdicts, error) {
	p, err := policyFor(c.kind, c.policy)
	if err != nil {
		return nil, verdicts{}, err
	}
	head := pr.Head.SHA
	v, err := s.verdictsOn(ctx, c, head, p)
	if err != nil {
		return nil, v, err
	}
	var rounds int
	if err := s.DB.QueryRow(ctx, `select count(*) from review_round where doc_set_id = $1 and number = $2`, c.setID, c.number).Scan(&rounds); err != nil {
		return nil, v, err
	}
	gs := []Gate{v.gate(p), {Gate: "rounds", OK: rounds >= p.Rounds, Detail: fmt.Sprintf("%d of %d review rounds submitted", rounds, p.Rounds)}}
	m := Gate{Gate: "mergeable", OK: pr.State == "open" && pr.Mergeable, Detail: "no conflicts with main"}
	if pr.State != "open" {
		m.Detail = "the pull request is closed"
	} else if !pr.Mergeable {
		m.Detail = "conflicts with main: update the branch first"
	}
	gs = append(gs, m)
	problems, err := s.lint(ctx, c.slug, head)
	if err != nil {
		return nil, v, err
	}
	l := Gate{Gate: "lint", OK: len(problems) == 0, Detail: "documents are well-formed"}
	if !l.OK {
		l.Detail = strings.Join(problems, "; ")
	}
	return append(gs, l), v, nil
}

// Docs lint

var (
	wikiLinkRe = regexp.MustCompile(`\[\[([^\]|#]+)(?:[#|][^\]]*)?\]\]`)
	fenceRe    = regexp.MustCompile("(?ms)^(```|~~~).*?^(```|~~~)[ \t]*$")
	// inline code spans: `x`, ``x``; a [[link]] written as code is an example, not a link
	codeSpanRe = regexp.MustCompile("(`+)[^`]+?(`+)")
)

// frontmatter parses the leading --- block's top-level "key: value" lines.
func frontmatter(doc string) (map[string]string, bool) {
	doc = strings.ReplaceAll(doc, "\r\n", "\n")
	if !strings.HasPrefix(doc, "---\n") {
		return nil, false
	}
	end := strings.Index(doc[4:], "\n---")
	if end < 0 {
		return nil, false
	}
	fm := map[string]string{}
	for _, line := range strings.Split(doc[4:4+end], "\n") {
		if line == "" || line[0] == ' ' || line[0] == '\t' || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if ok {
			fm[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return fm, true
}

// lint checks the Markdown at ref. Documents are the top-level .md files (README.md
// excepted) and any other .md file with frontmatter: they need doc_type and title, and
// one document per doc_type at the top level. Other .md files (in the spaces or other
// folders) are free-form. In every
// .md file, [[links]] must resolve inside the set (code blocks are skipped: Mermaid
// uses [[ ]] for shapes; inline code too: `[[x]]` is an example).
func (s *Service) lint(ctx context.Context, slug, ref string) ([]string, error) {
	tree, err := s.FJ.Tree(ctx, s.Cfg.Org, slug, ref)
	if err != nil {
		return nil, fjErr(err, "ref "+ref)
	}
	files := map[string]bool{}
	var docs []string
	for _, e := range tree {
		files[e.Path] = true
		if strings.HasSuffix(e.Path, ".md") && !strings.EqualFold(path.Base(e.Path), "README.md") {
			docs = append(docs, e.Path)
		}
	}
	// As the editor resolves them: the path (or relative to the document), then
	// case-insensitively the path, the end of a path, or the file name.
	lower := map[string]bool{}
	for f := range files {
		l := strings.TrimSuffix(strings.ToLower(f), ".md")
		for {
			lower[l] = true
			_, rest, ok := strings.Cut(l, "/")
			if !ok {
				break
			}
			l = rest
		}
	}
	resolves := func(from, target string) bool {
		target = strings.TrimSpace(target)
		for _, p := range []string{target, path.Join(path.Dir(from), target)} {
			p = strings.TrimPrefix(path.Clean(p), "/")
			if files[p] || files[p+".md"] {
				return true
			}
		}
		return lower[strings.TrimSuffix(strings.ToLower(strings.TrimPrefix(target, "/")), ".md")]
	}
	var problems []string
	types := map[string]string{}
	for _, p := range docs {
		f, err := s.FJ.File(ctx, s.Cfg.Org, slug, p, ref)
		if err != nil {
			return nil, err
		}
		fm, ok := frontmatter(f.Content)
		topLevel := !strings.Contains(p, "/")
		if !ok && topLevel {
			problems = append(problems, p+": no frontmatter (a top-level document needs doc_type and title)")
		}
		for _, k := range []string{"doc_type", "title"} {
			if ok && fm[k] == "" {
				problems = append(problems, fmt.Sprintf("%s: frontmatter has no %s", p, k))
			}
		}
		// One document per doc_type among the top-level ones; the spaces hold as many as
		// they need (spec/ has several designs).
		if t := fm["doc_type"]; t != "" && topLevel {
			if other, dup := types[t]; dup {
				problems = append(problems, fmt.Sprintf("%s: doc_type %q is also %s", p, t, other))
			} else {
				types[t] = p
			}
		}
		bad, err := s.unknownAssets(ctx, f.Content)
		if err != nil {
			return nil, err
		}
		for _, u := range bad {
			problems = append(problems, fmt.Sprintf("%s: image %s isn't stored (upload it again)", p, u))
		}
		body := codeSpanRe.ReplaceAllString(fenceRe.ReplaceAllString(f.Content, ""), "")
		for _, m := range wikiLinkRe.FindAllStringSubmatch(body, -1) {
			if !resolves(p, m[1]) {
				problems = append(problems, fmt.Sprintf("%s: [[%s]] doesn't resolve", p, strings.TrimSpace(m[1])))
			}
		}
	}
	return problems, nil
}

// Branches and commits

type NewBranch struct {
	Type       string `json:"type"` // feature or fix
	Slug       string `json:"slug"`
	From       string `json:"from,omitempty"`
	OpenChange *bool  `json:"open_change,omitempty"` // default true
	Title      string `json:"title,omitempty"`       // of the change
}

type StartedBranch struct {
	Branch BranchInfo `json:"branch"`
	Change *Change    `json:"change,omitempty"`
}

// StartBranch makes feature/<slug> or fix/<slug> (from main by default) as the caller
// and opens a draft change for it unless open_change is false.
func (s *Service) StartBranch(ctx context.Context, who *auth.Who, slug string, in NewBranch) (*StartedBranch, error) {
	if in.Type != "feature" && in.Type != "fix" {
		return nil, badRequest(`type must be "feature" or "fix"`)
	}
	name := in.Type + "/" + strings.TrimSpace(in.Slug)
	if !branchRe.MatchString(name) {
		return nil, badRequest("slug: lower-case letters, digits and -, up to 63 characters")
	}
	from, err := cleanRef(in.From)
	if err != nil {
		return nil, err
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	as := s.FJ.As(user)
	b, err := as.CreateBranch(ctx, s.Cfg.Org, slug, name, from)
	if forgejo.IsStatus(err, 409) {
		return nil, problem(409, "Conflict", fmt.Sprintf("branch %s exists", name), "conflict", "branch")
	}
	if forgejo.IsStatus(err, 404) {
		return nil, notFound(fmt.Sprintf("no ref %q to branch from", from))
	}
	if err != nil {
		return nil, err
	}
	out := &StartedBranch{Branch: BranchInfo{Name: name, Head: b.Commit.ID}}
	if in.OpenChange != nil && !*in.OpenChange {
		return out, nil
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = strings.ReplaceAll(in.Slug, "-", " ")
		title = strings.ToUpper(title[:1]) + title[1:]
	}
	c, err := s.openChange(ctx, who, user, setID, slug, name, title, "")
	if err != nil {
		return nil, err
	}
	out.Branch.Change = c.Number
	out.Change = c
	return out, nil
}

type NewChange struct {
	Branch      string `json:"branch"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
}

// OpenChange opens a draft change (a pull request into main) for an existing branch.
func (s *Service) OpenChange(ctx context.Context, who *auth.Who, slug string, in NewChange) (*Change, error) {
	if !branchRe.MatchString(in.Branch) {
		return nil, badRequest("branch must be feature/<slug> or fix/<slug>")
	}
	if strings.TrimSpace(in.Title) == "" {
		return nil, badRequest("title is required")
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	return s.openChange(ctx, who, user, setID, slug, in.Branch, strings.TrimSpace(in.Title), in.Description)
}

func (s *Service) openChange(ctx context.Context, who *auth.Who, user string, setID int64, slug, branch, title, body string) (*Change, error) {
	if len(title) > 200 {
		return nil, badRequest("title: up to 200 characters")
	}
	var open int
	if err := s.DB.QueryRow(ctx, `select coalesce(max(number), 0) from change where doc_set_id = $1 and branch = $2 and state::text = any($3)`,
		setID, branch, openStates).Scan(&open); err != nil {
		return nil, err
	}
	if open != 0 {
		return nil, problem(409, "Conflict", fmt.Sprintf("branch %s already has change %d", branch, open), "conflict", "change-exists", "change", open)
	}
	if body == "" {
		body = "Opened through docver."
	}
	if who != nil && who.Via == "mcp" {
		body += trailer(who)
	}
	pr, err := s.FJ.As(user).CreatePull(ctx, s.Cfg.Org, slug, branch, "main", title, body)
	if forgejo.IsStatus(err, 404) {
		return nil, notFound(fmt.Sprintf("no branch %s", branch))
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.DB.Exec(ctx, `insert into change (doc_set_id, number, branch, title, state, head_sha, opened_by) values ($1, $2, $3, $4, 'draft', $5, $6)
		on conflict (doc_set_id, number) do nothing`, setID, pr.Number, branch, title, pr.Head.SHA, user); err != nil {
		return nil, err
	}
	d, err := s.GetChange(ctx, slug, int(pr.Number))
	if err != nil {
		return nil, err
	}
	return &d.Change, nil
}

// FileOp is one change in a commit. blob_sha, when given, is the blob the caller
// edited: a mismatch with the branch is a conflict.
type FileOp struct {
	Op      string  `json:"op"` // put, delete or move
	Path    string  `json:"path"`
	From    string  `json:"from,omitempty"` // move: the old path
	Content *string `json:"content,omitempty"`
	BlobSHA string  `json:"blob_sha,omitempty"`
	// New says the caller made this file: a put is a conflict if the branch has it.
	New bool `json:"-"`
}

type NewCommit struct {
	Branch     string   `json:"branch"`
	BaseCommit string   `json:"base_commit"`
	Message    string   `json:"message"`
	Changes    []FileOp `json:"changes"`
}

type CommitResult struct {
	Commit string `json:"commit"`
	Branch string `json:"branch"`
	URL    string `json:"url"`
	Change int    `json:"change,omitempty"`
}

const (
	maxOps       = 100
	maxFileBytes = 1 << 20
	maxCommit    = 5 << 20
)

// Commit makes one commit on a branch as the caller. base_commit is the head the
// caller started from: if the branch moved since, the commit still goes through when
// none of the touched files changed in between; otherwise it is a 409 naming the
// current head and the changed paths. main takes commits only in a direct set (in a
// reviewed one only acceptance writes it).
func (s *Service) Commit(ctx context.Context, who *auth.Who, slug string, in NewCommit) (*CommitResult, error) {
	if err := s.writableBranch(ctx, slug, in.Branch); err != nil {
		return nil, err
	}
	msg := strings.TrimSpace(in.Message)
	if msg == "" || len(msg) > 5000 {
		return nil, badRequest("message: 1-5000 characters")
	}
	if len(in.Changes) == 0 || len(in.Changes) > maxOps {
		return nil, badRequest(fmt.Sprintf("changes: 1-%d files", maxOps))
	}
	if in.BaseCommit == "" {
		return nil, badRequest("base_commit (the head you started from) is required")
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	return s.commitAs(ctx, user, trailer(who), setID, slug, msg, in)
}

// commitAs is Commit after the caller is known: autosave calls it for a draft's owner.
func (s *Service) commitAs(ctx context.Context, user, trail string, setID int64, slug, msg string, in NewCommit) (*CommitResult, error) {
	org := s.Cfg.Org
	b, err := s.FJ.Branch(ctx, org, slug, in.Branch)
	if err != nil {
		return nil, fjErr(err, "branch "+in.Branch)
	}
	head := b.Commit.ID
	headTree, err := blobs(ctx, s.FJ, org, slug, head)
	if err != nil {
		return nil, err
	}
	touched := map[string]bool{}
	total := 0
	var changes []forgejo.FileChange
	for i, op := range in.Changes {
		p, err := cleanPath(op.Path)
		if err != nil {
			return nil, err
		}
		if touched[p] {
			return nil, badRequest(fmt.Sprintf("%s appears twice in changes", p))
		}
		touched[p] = true
		content := ""
		if op.Content != nil {
			content = *op.Content
			if len(content) > maxFileBytes {
				return nil, badRequest(fmt.Sprintf("%s is over 1 MB", p))
			}
			total += len(content)
		}
		checkBlob := func(path string) error {
			if op.BlobSHA != "" && headTree[path] != op.BlobSHA {
				return problem(409, "Conflict", fmt.Sprintf("%s changed on %s since you loaded it", path, in.Branch),
					"conflict", "file-changed", "head", head, "paths", []string{path})
			}
			return nil
		}
		switch op.Op {
		case "put":
			if op.Content == nil {
				return nil, badRequest(fmt.Sprintf("changes[%d]: put needs content", i))
			}
			if err := checkBlob(p); err != nil {
				return nil, err
			}
			if op.New && headTree[p] != "" {
				return nil, problem(409, "Conflict", fmt.Sprintf("%s was added on %s since you started it", p, in.Branch),
					"conflict", "file-changed", "head", head, "paths", []string{p})
			}
			changes = append(changes, forgejo.Put(p, content, headTree[p]))
		case "delete":
			if headTree[p] == "" {
				return nil, notFound(fmt.Sprintf("%s isn't on %s", p, in.Branch))
			}
			if err := checkBlob(p); err != nil {
				return nil, err
			}
			changes = append(changes, forgejo.Delete(p, headTree[p]))
		case "move":
			from, err := cleanPath(op.From)
			if err != nil {
				return nil, err
			}
			if headTree[from] == "" {
				return nil, notFound(fmt.Sprintf("%s isn't on %s", from, in.Branch))
			}
			if headTree[p] != "" {
				return nil, problem(409, "Conflict", fmt.Sprintf("%s exists", p), "conflict", "file-exists")
			}
			if err := checkBlob(from); err != nil {
				return nil, err
			}
			touched[from] = true
			if op.Content == nil {
				f, err := s.FJ.File(ctx, org, slug, from, head)
				if err != nil {
					return nil, err
				}
				content = f.Content
			}
			changes = append(changes, forgejo.Move(from, p, content, headTree[from]))
		default:
			return nil, badRequest(fmt.Sprintf("changes[%d]: op must be put, delete or move", i))
		}
	}
	if total > maxCommit {
		return nil, badRequest("a commit may carry up to 5 MB")
	}
	if in.BaseCommit != head {
		baseTree, err := blobs(ctx, s.FJ, org, slug, in.BaseCommit)
		if err != nil {
			return nil, fjErr(err, "commit "+in.BaseCommit)
		}
		var changed []string
		for p := range touched {
			if baseTree[p] != headTree[p] {
				changed = append(changed, p)
			}
		}
		if len(changed) > 0 {
			slices.Sort(changed)
			return nil, problem(409, "Conflict", fmt.Sprintf("%s moved on since %s and these files changed: %s", in.Branch, short(in.BaseCommit), strings.Join(changed, ", ")),
				"conflict", "file-changed", "head", head, "paths", changed)
		}
	}
	var c *forgejo.Commit
	if in.Branch == "main" {
		// Only the bot may push to main: it commits, with the person as the author.
		name, email, err := s.authorOf(ctx, user)
		if err != nil {
			return nil, err
		}
		c, err = s.FJ.ChangeFilesAs(ctx, org, slug, in.Branch, msg+trail, changes, name, email)
		if err != nil {
			return nil, err
		}
	} else {
		c, err = s.FJ.As(user).ChangeFiles(ctx, org, slug, in.Branch, msg+trail, changes)
		if err != nil {
			return nil, err
		}
	}
	out := &CommitResult{Commit: c.SHA, Branch: in.Branch, URL: s.repoURL(slug) + "/commit/" + c.SHA}
	// The set's change signal (changes/live-updates.md, 1): docver made this commit, so
	// it names the person and the way in, before reindex or the webhook see it as a push.
	via := "web"
	if trail != "" {
		via = "mcp"
	}
	s.recordCommit(ctx, setID, in.Branch, c.SHA, slices.Collect(maps.Keys(touched)), user, via, true)
	if in.Branch == "main" {
		// The push webhook does it too; doing it here makes the library current at once.
		if err := s.Reindex(ctx, setID, slug); err != nil {
			s.Log.Error("library index", "set", slug, "err", err)
		}
	}
	for _, op := range in.Changes {
		switch op.Op {
		case "delete":
			err = s.refreshRefs(ctx, setID, op.Path, nil)
		case "move":
			if op.Content != nil {
				if err = s.refreshRefs(ctx, setID, op.From, nil); err == nil {
					err = s.refreshRefs(ctx, setID, op.Path, op.Content)
				}
			} else {
				_, err = s.DB.Exec(ctx, `update asset_ref set path = $3 where doc_set_id = $1 and path = $2`, setID, op.From, op.Path)
			}
		default:
			err = s.refreshRefs(ctx, setID, op.Path, op.Content)
		}
		if err != nil {
			s.Log.Error("image references", "set", slug, "path", op.Path, "err", err)
		}
	}
	// The webhook does the same; doing it here makes the next read current.
	err = s.DB.QueryRow(ctx, `update change set head_sha = $3, state = case when state = 'approved' then 'in_review'::change_state else state end
		where doc_set_id = $1 and branch = $2 and state::text = any($4) returning number`, setID, in.Branch, c.SHA, openStates).Scan(&out.Change)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return out, nil
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

// blobs maps each file at ref to its blob sha.
func blobs(ctx context.Context, fj *forgejo.Client, org, slug, ref string) (map[string]string, error) {
	t, err := fj.Tree(ctx, org, slug, ref)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(t))
	for _, e := range t {
		m[e.Path] = e.SHA
	}
	return m, nil
}

// UpdateBranch brings main into a change's branch (style merge or rebase).
func (s *Service) UpdateBranch(ctx context.Context, who *auth.Who, slug, branch, style string) (*ChangeDetail, error) {
	if style == "" {
		style = "merge"
	}
	if style != "merge" && style != "rebase" {
		return nil, badRequest(`style must be "merge" or "rebase"`)
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	var n int
	err = s.DB.QueryRow(ctx, `select number from change where doc_set_id = $1 and branch = $2 and state::text = any($3)`, setID, branch, openStates).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, problem(409, "Conflict", fmt.Sprintf("branch %s has no open change to update", branch), "conflict", "no-change")
	}
	if err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	if err := s.FJ.As(user).UpdatePull(ctx, s.Cfg.Org, slug, int64(n), style); err != nil {
		if forgejo.IsStatus(err, 409) || forgejo.IsStatus(err, 422) {
			return nil, problem(409, "Conflict", "main can't be brought in automatically: resolve the conflicts on the branch", "conflict", "merge-conflict")
		}
		return nil, err
	}
	return s.GetChange(ctx, slug, n)
}

// Review rounds, comments and reviews

// SubmitRound tags the change's head review/N.k (k = the next round) and moves it to
// in_review. A round needs new commits since the previous one.
func (s *Service) SubmitRound(ctx context.Context, who *auth.Who, slug string, number int, note string) (*ChangeDetail, error) {
	c, err := s.loadChange(ctx, slug, number)
	if err != nil {
		return nil, err
	}
	if err := c.mustBeOpen(); err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	// The submitter's drafts on the branch go in first, so reviewers see them.
	if _, conflicts, err := s.commitDrafts(ctx, c.setID, slug, c.branch, user, trailer(who), "Before review round", nil); err != nil {
		return nil, err
	} else if len(conflicts) > 0 {
		return nil, problem(409, "Conflict", "your drafts of these files conflict with the branch; merge them before submitting: "+strings.Join(conflicts, ", "),
			"conflict", "file-changed", "paths", conflicts)
	}
	pr, err := s.FJ.Pull(ctx, s.Cfg.Org, slug, int64(number))
	if err != nil {
		return nil, err
	}
	var last int
	var lastSHA string
	err = s.DB.QueryRow(ctx, `select round, commit_sha from review_round where doc_set_id = $1 and number = $2 order by round desc limit 1`, c.setID, number).Scan(&last, &lastSHA)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if lastSHA == pr.Head.SHA {
		return nil, problem(409, "Conflict", fmt.Sprintf("review/%d.%d is already at the head: commit something before the next round", number, last), "conflict", "no-new-commits")
	}
	tag := fmt.Sprintf("review/%d.%d", number, last+1)
	msg := strings.TrimSpace(note)
	if msg == "" {
		msg = fmt.Sprintf("Review round %d of change %d", last+1, number)
	}
	msg += "\n\nSubmitted-by: " + user + trailer(who)
	if _, err := s.FJ.CreateTag(ctx, s.Cfg.Org, slug, tag, pr.Head.SHA, msg); err != nil {
		return nil, fmt.Errorf("tag %s: %w", tag, err)
	}
	if err := s.recordTag(ctx, c.setID, tag, pr.Head.SHA, user, strings.TrimSpace(note), true); err != nil {
		return nil, err
	}
	if err := s.setState(ctx, c, "in_review", pr.Head.SHA); err != nil {
		return nil, err
	}
	return s.GetChange(ctx, slug, number)
}

type NewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side,omitempty"` // new (default) or old
	Body string `json:"body"`
}

// AddComment puts a line comment on the change's current head as the caller.
func (s *Service) AddComment(ctx context.Context, who *auth.Who, slug string, number int, in NewComment) (map[string]any, error) {
	c, err := s.loadChange(ctx, slug, number)
	if err != nil {
		return nil, err
	}
	if err := c.mustBeOpen(); err != nil {
		return nil, err
	}
	p, err := cleanPath(in.Path)
	if err != nil {
		return nil, err
	}
	body := strings.TrimSpace(in.Body)
	if body == "" || in.Line <= 0 {
		return nil, badRequest("a comment needs a body and a line (from 1)")
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	pr, err := s.FJ.Pull(ctx, s.Cfg.Org, slug, int64(number))
	if err != nil {
		return nil, err
	}
	rc := forgejo.ReviewComment{Path: p, Body: body + trailer(who)}
	switch in.Side {
	case "", "new":
		rc.NewLine = in.Line
	case "old":
		rc.OldLine = in.Line
	default:
		return nil, badRequest(`side must be "new" or "old"`)
	}
	id, err := s.FJ.As(user).CreateReview(ctx, s.Cfg.Org, slug, int64(number), "COMMENT", "", pr.Head.SHA, []forgejo.ReviewComment{rc})
	if err != nil {
		if forgejo.IsStatus(err, 422) {
			return nil, badRequest(fmt.Sprintf("Forgejo refused the comment (is line %d of %s in the diff?)", in.Line, p))
		}
		return nil, err
	}
	return map[string]any{"review_id": id, "path": p, "line": in.Line, "commit": pr.Head.SHA,
		"url": fmt.Sprintf("%s/pulls/%d/files", s.repoURL(slug), number)}, nil
}

type NewReview struct {
	Verdict string `json:"verdict"` // approve, request_changes or comment
	Body    string `json:"body"`
	HeadSHA string `json:"head_sha"`
}

// Review records a verdict on the change's current head and posts it to the pull
// request. approve needs docs-accept and the web app. Forgejo refuses an author's
// verdict on their own pull request, so an author's verdict is posted as a comment.
func (s *Service) Review(ctx context.Context, who *auth.Who, slug string, number int, in NewReview) (*ChangeDetail, error) {
	events := map[string]string{"approve": "APPROVED", "request_changes": "REQUEST_CHANGES", "comment": "COMMENT"}
	event, ok := events[in.Verdict]
	if !ok {
		return nil, badRequest(`verdict must be "approve", "request_changes" or "comment"`)
	}
	if in.Verdict == "approve" {
		if err := mustAcceptOnWeb(who, "approving"); err != nil {
			return nil, err
		}
	}
	if in.Verdict == "comment" && strings.TrimSpace(in.Body) == "" {
		return nil, badRequest("a comment needs a body")
	}
	c, err := s.loadChange(ctx, slug, number)
	if err != nil {
		return nil, err
	}
	if err := c.mustBeOpen(); err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	pr, err := s.FJ.Pull(ctx, s.Cfg.Org, slug, int64(number))
	if err != nil {
		return nil, err
	}
	if in.HeadSHA != pr.Head.SHA {
		return nil, staleHead(pr.Head.SHA)
	}
	body := strings.TrimSpace(in.Body)
	if user == pr.User.Login && event != "COMMENT" {
		label := map[string]string{"approve": "Approved", "request_changes": "Changes requested"}[in.Verdict]
		body = strings.TrimSpace("**" + label + "** (the author's own verdict, recorded by docver)\n\n" + body)
		event = "COMMENT"
	}
	fid, err := s.FJ.As(user).CreateReview(ctx, s.Cfg.Org, slug, int64(number), event, body+trailer(who), pr.Head.SHA, nil)
	if err != nil {
		return nil, err
	}
	via := "web"
	if who.Via != "" {
		via = who.Via
	}
	if _, err := s.DB.Exec(ctx, `insert into review (doc_set_id, number, reviewer, verdict, head_sha, body, via, forgejo_id)
		values ($1, $2, $3, $4::review_verdict, $5, $6, $7, $8)`, c.setID, number, user, in.Verdict, pr.Head.SHA, strings.TrimSpace(in.Body), via, fid); err != nil {
		return nil, err
	}
	next := c.state
	switch in.Verdict {
	case "request_changes":
		next = "changes_requested"
	case "approve":
		p, err := policyFor(c.kind, c.policy)
		if err != nil {
			return nil, err
		}
		v, err := s.verdictsOn(ctx, c, pr.Head.SHA, p)
		if err != nil {
			return nil, err
		}
		if v.gate(p).OK {
			next = "approved"
		} else if c.state == "changes_requested" && len(v.blockers) == 0 {
			next = "in_review"
		}
	}
	if next != c.state {
		if err := s.setState(ctx, c, next, pr.Head.SHA); err != nil {
			return nil, err
		}
	}
	return s.GetChange(ctx, slug, number)
}

// mustAcceptOnWeb is the first acceptance gate: docs-accept, through the web app.
func mustAcceptOnWeb(who *auth.Who, what string) error {
	if who == nil || !who.CanAccept {
		return problem(403, "Forbidden", what+" needs the Rauthy group docs-accept", "gate", "docs-accept")
	}
	if who.Via != "web" {
		return problem(403, "Forbidden", what+" is done by a person in the web app, not through MCP", "gate", "web-only")
	}
	return nil
}

// Acceptance

type AcceptRequest struct {
	HeadSHA string `json:"head_sha"`
	Message string `json:"message,omitempty"`
}

type Accepted struct {
	MergeCommit  string   `json:"merge_commit"`
	Tag          string   `json:"tag"`
	AcceptedBy   string   `json:"accepted_by"`
	Approvers    []string `json:"approvers"`
	SelfAccepted bool     `json:"self_accepted"`
	Stage        string   `json:"stage"`
	URL          string   `json:"url"`
}

// Accept checks the gates in order (caller, approvals, rounds, mergeable and the head
// the caller saw, lint), then squash-merges as the bot, tags the merge accepted/N,
// records the acceptance and moves the set to baseline.
func (s *Service) Accept(ctx context.Context, who *auth.Who, slug string, number int, in AcceptRequest) (*Accepted, error) {
	if err := mustAcceptOnWeb(who, "accepting"); err != nil {
		return nil, err
	}
	c, err := s.loadChange(ctx, slug, number)
	if err != nil {
		return nil, err
	}
	if err := c.mustBeOpen(); err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	pr, err := s.settledPull(ctx, slug, number, 15*time.Second)
	if err != nil {
		return nil, err
	}
	gs, v, err := s.gates(ctx, c, pr)
	if err != nil {
		return nil, err
	}
	for _, g := range gs {
		if g.Gate == "lint" && in.HeadSHA != pr.Head.SHA {
			return nil, staleHead(pr.Head.SHA)
		}
		if !g.OK {
			return nil, problem(409, "Not acceptable", g.Detail, "gate", g.Gate, "gates", gs)
		}
	}
	if in.HeadSHA != pr.Head.SHA {
		return nil, staleHead(pr.Head.SHA)
	}
	// Self-accepted: nobody but the author reviewed it.
	self := len(v.approvers) > 0 && !slices.ContainsFunc(v.approvers, func(a string) bool { return a != c.openedBy }) ||
		len(v.approvers) == 0 && user == c.openedBy
	var msg strings.Builder
	if m := strings.TrimSpace(in.Message); m != "" {
		msg.WriteString(m + "\n\n")
	}
	fmt.Fprintf(&msg, "Accepted-by: %s\n", user)
	for _, a := range v.approvers {
		fmt.Fprintf(&msg, "Reviewed-by: %s\n", a)
	}
	if self {
		msg.WriteString("Self-accepted: yes\n")
	}
	fmt.Fprintf(&msg, "Change: #%d", number)
	merge, err := s.FJ.SquashMerge(ctx, s.Cfg.Org, slug, int64(number), pr.Head.SHA, fmt.Sprintf("%s (#%d)", c.title, number), msg.String())
	if err != nil {
		if forgejo.IsStatus(err, 409) {
			return nil, staleHead(pr.Head.SHA)
		}
		return nil, fmt.Errorf("merge: %w", err)
	}
	tag := fmt.Sprintf("accepted/%d", number)
	note := "approved by " + strings.Join(v.approvers, ", ")
	if len(v.approvers) == 0 {
		note = "no approval needed"
	}
	if _, err := s.FJ.CreateTag(ctx, s.Cfg.Org, slug, tag, merge, fmt.Sprintf("Change %d accepted by %s, %s", number, user, note)); err != nil {
		return nil, fmt.Errorf("tag %s (the merge %s is done): %w", tag, merge, err)
	}
	approvers := v.approvers
	if approvers == nil {
		approvers = []string{}
	}
	if _, err := s.DB.Exec(ctx, `insert into acceptance (doc_set_id, number, accepted_by, approvers, self_accepted, head_sha, merge_sha)
		values ($1, $2, $3, $4, $5, $6, $7) on conflict do nothing`, c.setID, number, user, approvers, self, pr.Head.SHA, merge); err != nil {
		return nil, err
	}
	if err := s.setState(ctx, c, "accepted", pr.Head.SHA); err != nil {
		return nil, err
	}
	if err := s.recordTag(ctx, c.setID, tag, merge, user, note, true); err != nil {
		return nil, err
	}
	var stage string
	if err := s.DB.QueryRow(ctx, `select stage::text from doc_set where id = $1`, c.setID).Scan(&stage); err != nil {
		return nil, err
	}
	s.Log.Info("accepted change", "set", slug, "change", number, "by", user, "merge", merge)
	s.reindexSlug(ctx, slug)
	// Reindex recorded the merge as seen in git (the bot merged); docver names who accepted.
	s.recordCommit(ctx, c.setID, "main", merge, nil, user, viaOf(who), true)
	return &Accepted{MergeCommit: merge, Tag: tag, AcceptedBy: user, Approvers: approvers, SelfAccepted: self,
		Stage: stage, URL: s.repoURL(slug) + "/src/tag/" + tag}, nil
}

// adoptInitial brings an edit-in-place set's content onto main. Sets made before
// editing in place started with their documents on feature/initial (fix/initial for
// fixes), under change 1;
// once main is the set that is edited and shown, content left there looks lost. So for
// a direct set whose change 1 is still open, the bot merges it into main (no review or
// lint gate: in a direct set main is edited freely) and records it as accepted by the
// person who opened it.
func (s *Service) adoptInitial(ctx context.Context, slug string) error {
	if _, ed, err := s.editing(ctx, slug); err != nil || ed != EditDirect {
		return err
	}
	c, err := s.loadChange(ctx, slug, 1)
	if err != nil {
		var p *Problem
		if errors.As(err, &p) && p.Status == 404 {
			return nil
		}
		return err
	}
	if c.mustBeOpen() != nil || !strings.HasSuffix(c.branch, "/initial") {
		return nil
	}
	pr, err := s.settledPull(ctx, slug, 1, 15*time.Second)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("Accepted-by: %s\nSelf-accepted: yes\nAdopted: the set is edited in place\nChange: #1", c.openedBy)
	merge, err := s.FJ.SquashMerge(ctx, s.Cfg.Org, slug, 1, pr.Head.SHA, c.title+" (#1)", msg)
	if err != nil {
		return fmt.Errorf("merge: %w", err)
	}
	const tag = "accepted/1"
	note := "adopted into main: the set is edited in place"
	if _, err := s.FJ.CreateTag(ctx, s.Cfg.Org, slug, tag, merge, "Change 1 "+note); err != nil {
		return fmt.Errorf("tag %s (the merge %s is done): %w", tag, merge, err)
	}
	if _, err := s.DB.Exec(ctx, `insert into acceptance (doc_set_id, number, accepted_by, approvers, self_accepted, head_sha, merge_sha)
		values ($1, 1, $2, '{}', true, $3, $4) on conflict do nothing`, c.setID, c.openedBy, pr.Head.SHA, merge); err != nil {
		return err
	}
	if err := s.setState(ctx, c, "accepted", pr.Head.SHA); err != nil {
		return err
	}
	if err := s.recordTag(ctx, c.setID, tag, merge, c.openedBy, note, true); err != nil {
		return err
	}
	s.Log.Info("adopted the first change into main", "set", slug, "merge", merge)
	s.reindexSlug(ctx, slug)
	return nil
}

// Abandon closes a change's pull request with the reason. The branch stays.
func (s *Service) Abandon(ctx context.Context, who *auth.Who, slug string, number int, reason string) (*ChangeDetail, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, badRequest("say why the change is abandoned")
	}
	c, err := s.loadChange(ctx, slug, number)
	if err != nil {
		return nil, err
	}
	if err := c.mustBeOpen(); err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	as := s.FJ.As(user)
	if err := as.Comment(ctx, s.Cfg.Org, slug, int64(number), "Abandoned: "+reason+trailer(who)); err != nil {
		return nil, err
	}
	if err := as.EditPull(ctx, s.Cfg.Org, slug, int64(number), map[string]any{"state": "closed"}); err != nil {
		return nil, err
	}
	if err := s.setState(ctx, c, "abandoned", ""); err != nil {
		return nil, err
	}
	return s.GetChange(ctx, slug, number)
}

// Stages

type StageRequest struct {
	Stage  string `json:"stage"`  // pqa or final
	Commit string `json:"commit"` // must be main's head
	Note   string `json:"note,omitempty"`
}

// SetStage tags main's head pqa/M or final/M (the next M). pqa needs a baseline,
// final needs pqa, and no approved change may be waiting to be accepted.
func (s *Service) SetStage(ctx context.Context, who *auth.Who, slug string, in StageRequest) (*Set, error) {
	if err := mustAcceptOnWeb(who, "setting a stage"); err != nil {
		return nil, err
	}
	if in.Stage != "pqa" && in.Stage != "final" {
		return nil, badRequest(`stage must be "pqa" or "final"`)
	}
	st, err := s.GetSet(ctx, slug)
	if err != nil {
		return nil, err
	}
	id, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	switch {
	case in.Stage == "pqa" && st.Stage == "drafting":
		return nil, problem(409, "Conflict", "pqa needs a baseline: accept a change first", "gate", "no-baseline")
	case in.Stage == "final" && st.Stage != "pqa":
		return nil, problem(409, "Conflict", fmt.Sprintf("final follows pqa; the set is at %s", st.Stage), "gate", "not-pqa")
	case in.Stage == "pqa" && st.Stage == "pqa":
		return nil, problem(409, "Conflict", "the set is already at pqa", "gate", "already")
	}
	for _, c := range st.OpenChanges {
		if c.State == "approved" {
			return nil, problem(409, "Conflict", fmt.Sprintf("change %d is approved and waiting: accept or reopen it first", c.Number), "gate", "approved-waiting", "change", c.Number)
		}
	}
	head, err := s.FJ.ResolveRef(ctx, s.Cfg.Org, slug, "main")
	if err != nil {
		return nil, err
	}
	if in.Commit != head {
		return nil, problem(409, "Conflict", "main has moved on: reload and look again", "conflict", "stale-head", "head", head)
	}
	var m int
	if err := s.DB.QueryRow(ctx, `select coalesce(max(split_part(tag, '/', 2)::int), 0) + 1 from lifecycle_event where doc_set_id = $1 and split_part(tag, '/', 1) = $2`,
		id, in.Stage).Scan(&m); err != nil {
		return nil, err
	}
	tag := in.Stage + "/" + strconv.Itoa(m)
	msg := strings.TrimSpace(in.Note)
	if msg == "" {
		msg = strings.ToUpper(in.Stage[:1]) + in.Stage[1:] + " " + strconv.Itoa(m)
	}
	if _, err := s.FJ.CreateTag(ctx, s.Cfg.Org, slug, tag, head, msg+"\n\nTagged-by: "+user); err != nil {
		return nil, fmt.Errorf("tag %s: %w", tag, err)
	}
	if err := s.recordTag(ctx, id, tag, head, user, strings.TrimSpace(in.Note), true); err != nil {
		return nil, err
	}
	return s.GetSet(ctx, slug)
}

// Change detail: reviews and gates.

type ReviewEntry struct {
	Reviewer string    `json:"reviewer"`
	Verdict  string    `json:"verdict"`
	HeadSHA  string    `json:"head_sha"`
	Current  bool      `json:"current"` // made on the current head
	Body     string    `json:"body,omitempty"`
	Via      string    `json:"via"`
	At       time.Time `json:"at"`
}

func (s *Service) reviews(ctx context.Context, setID int64, number int, head string) ([]ReviewEntry, error) {
	rows, err := s.DB.Query(ctx, `select reviewer, verdict::text, head_sha, body, via, at from review where doc_set_id = $1 and number = $2 order by at, id`, setID, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReviewEntry{}
	for rows.Next() {
		var r ReviewEntry
		if err := rows.Scan(&r.Reviewer, &r.Verdict, &r.HeadSHA, &r.Body, &r.Via, &r.At); err != nil {
			return nil, err
		}
		r.Current = r.HeadSHA == head
		out = append(out, r)
	}
	return out, rows.Err()
}
