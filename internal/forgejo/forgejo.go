// Package forgejo is the small part of Forgejo's REST API (/api/v1) that docver uses.
// docver calls it with its bot's token; As(username) adds the Sudo header so commits,
// pull requests and reviews show the real person (the bot is a Forgejo admin). Merges
// and protected tags are made as the bot itself.
package forgejo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	base  string // http://127.0.0.1:3010
	token string
	sudo  string
	http  *http.Client
}

func New(base, token string) *Client {
	return &Client{base: strings.TrimSuffix(base, "/"), token: token, http: &http.Client{Timeout: 30 * time.Second}}
}

// As returns a client that acts as username (Sudo header).
func (c *Client) As(username string) *Client {
	cc := *c
	cc.sudo = username
	return &cc
}

// Error is a non-2xx answer.
type Error struct {
	Status  int
	Method  string
	Path    string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("forgejo %s %s: %d %s", e.Method, e.Path, e.Status, e.Message)
}

// IsStatus reports whether err is a Forgejo answer with that status.
func IsStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

func esc(s string) string { return url.PathEscape(s) }

// escPath escapes each segment of a file path or ref name.
func escPath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/v1"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.sudo != "" {
		req.Header.Set("Sudo", c.sudo)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var m struct {
			Message string `json:"message"`
		}
		json.Unmarshal(b, &m)
		if m.Message == "" {
			m.Message = strings.TrimSpace(string(b))
			if len(m.Message) > 300 {
				m.Message = m.Message[:300]
			}
		}
		return &Error{Status: resp.StatusCode, Method: method, Path: strings.SplitN(path, "?", 2)[0], Message: m.Message}
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("forgejo %s %s: %w", method, path, err)
		}
	}
	return nil
}

// Users

type User struct {
	ID      int64  `json:"id"`
	Login   string `json:"login"`
	Email   string `json:"email"`
	IsAdmin bool   `json:"is_admin"`
}

// Me is the token's user (or the sudo user).
func (c *Client) Me(ctx context.Context) (*User, error) {
	var u User
	return &u, c.do(ctx, "GET", "/user", nil, &u)
}

func (c *Client) User(ctx context.Context, username string) (*User, error) {
	var u User
	return &u, c.do(ctx, "GET", "/users/"+esc(username), nil, &u)
}

// Organizations and teams

func (c *Client) OrgExists(ctx context.Context, org string) (bool, error) {
	err := c.do(ctx, "GET", "/orgs/"+esc(org), nil, nil)
	if IsStatus(err, 404) {
		return false, nil
	}
	return err == nil, err
}

func (c *Client) CreateOrg(ctx context.Context, org, fullName string) error {
	return c.do(ctx, "POST", "/orgs", map[string]any{
		"username": org, "full_name": fullName, "visibility": "private",
		"repo_admin_change_team_access": false,
	}, nil)
}

type Team struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Permission string `json:"permission"`
}

func (c *Client) Teams(ctx context.Context, org string) ([]Team, error) {
	var t []Team
	return t, c.do(ctx, "GET", "/orgs/"+esc(org)+"/teams?limit=50", nil, &t)
}

// CreateTeam makes a team with access to every repo of the org.
func (c *Client) CreateTeam(ctx context.Context, org, name, permission, description string) (*Team, error) {
	var t Team
	err := c.do(ctx, "POST", "/orgs/"+esc(org)+"/teams", map[string]any{
		"name": name, "description": description, "permission": permission,
		"includes_all_repositories": true, "can_create_org_repo": false,
		"units":     []string{"repo.code", "repo.pulls", "repo.releases"},
		"units_map": map[string]string{"repo.code": permission, "repo.pulls": permission, "repo.releases": "read"},
	}, &t)
	return &t, err
}

func (c *Client) AddTeamMember(ctx context.Context, teamID int64, username string) error {
	return c.do(ctx, "PUT", fmt.Sprintf("/teams/%d/members/%s", teamID, esc(username)), nil, nil)
}

func (c *Client) IsTeamMember(ctx context.Context, teamID int64, username string) (bool, error) {
	err := c.do(ctx, "GET", fmt.Sprintf("/teams/%d/members/%s", teamID, esc(username)), nil, nil)
	if IsStatus(err, 404) {
		return false, nil
	}
	return err == nil, err
}

// Webhooks

type Hook struct {
	ID     int64             `json:"id"`
	Type   string            `json:"type"`
	Config map[string]string `json:"config"`
	Events []string          `json:"events"`
	Active bool              `json:"active"`
}

func (c *Client) OrgHooks(ctx context.Context, org string) ([]Hook, error) {
	var h []Hook
	return h, c.do(ctx, "GET", "/orgs/"+esc(org)+"/hooks?limit=50", nil, &h)
}

func hookBody(hookURL, secret string, events []string) map[string]any {
	return map[string]any{
		"type":   "forgejo",
		"active": true,
		"events": events,
		"config": map[string]string{"url": hookURL, "content_type": "json", "secret": secret},
	}
}

func (c *Client) CreateOrgHook(ctx context.Context, org, hookURL, secret string, events []string) error {
	return c.do(ctx, "POST", "/orgs/"+esc(org)+"/hooks", hookBody(hookURL, secret, events), nil)
}

func (c *Client) DeleteOrgHook(ctx context.Context, org string, id int64) error {
	return c.do(ctx, "DELETE", fmt.Sprintf("/orgs/%s/hooks/%d", esc(org), id), nil, nil)
}

// Repositories

type Repo struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	HTMLURL       string `json:"html_url"`
	DefaultBranch string `json:"default_branch"`
	Empty         bool   `json:"empty"`
}

// CreateOrgRepo makes a private repo with a README on main.
func (c *Client) CreateOrgRepo(ctx context.Context, org, name, description string) (*Repo, error) {
	var r Repo
	err := c.do(ctx, "POST", "/orgs/"+esc(org)+"/repos", map[string]any{
		"name": name, "description": description, "private": true,
		"auto_init": true, "readme": "Default", "default_branch": "main",
	}, &r)
	return &r, err
}

func (c *Client) Repo(ctx context.Context, owner, name string) (*Repo, error) {
	var r Repo
	return &r, c.do(ctx, "GET", "/repos/"+esc(owner)+"/"+esc(name), nil, &r)
}

func (c *Client) DeleteRepo(ctx context.Context, owner, name string) error {
	return c.do(ctx, "DELETE", "/repos/"+esc(owner)+"/"+esc(name), nil, nil)
}

func (c *Client) SetTopics(ctx context.Context, owner, name string, topics []string) error {
	return c.do(ctx, "PUT", "/repos/"+esc(owner)+"/"+esc(name)+"/topics", map[string]any{"topics": topics}, nil)
}

func (c *Client) EditRepo(ctx context.Context, owner, name string, fields map[string]any) error {
	return c.do(ctx, "PATCH", "/repos/"+esc(owner)+"/"+esc(name), fields, nil)
}

// ProtectBranch lets only the listed users merge into branch, and nobody push.
func (c *Client) ProtectBranch(ctx context.Context, owner, name, branch string, mergers []string) error {
	return c.do(ctx, "POST", "/repos/"+esc(owner)+"/"+esc(name)+"/branch_protections", map[string]any{
		"rule_name": branch, "enable_push": true, "enable_push_whitelist": true, "push_whitelist_usernames": mergers,
		"enable_merge_whitelist": true, "merge_whitelist_usernames": mergers,
		"block_on_outdated_branch": false,
	}, nil)
}

// AllowPush lets only the listed users push to a protected branch (and merge into it).
// Repos protected before direct editing allowed nobody to push; this updates them.
func (c *Client) AllowPush(ctx context.Context, owner, name, branch string, users []string) error {
	return c.do(ctx, "PATCH", "/repos/"+esc(owner)+"/"+esc(name)+"/branch_protections/"+esc(branch), map[string]any{
		"enable_push": true, "enable_push_whitelist": true, "push_whitelist_usernames": users,
		"enable_merge_whitelist": true, "merge_whitelist_usernames": users,
	}, nil)
}

// ProtectTags lets only the listed users create tags matching pattern (e.g. accepted/*).
func (c *Client) ProtectTags(ctx context.Context, owner, name, pattern string, users []string) error {
	return c.do(ctx, "POST", "/repos/"+esc(owner)+"/"+esc(name)+"/tag_protections", map[string]any{
		"name_pattern": pattern, "whitelist_usernames": users,
	}, nil)
}

// Branches, files and commits

type Branch struct {
	Name   string `json:"name"`
	Commit struct {
		ID      string `json:"id"`
		Message string `json:"message"`
	} `json:"commit"`
	Protected bool `json:"protected"`
}

func (c *Client) Branches(ctx context.Context, owner, name string) ([]Branch, error) {
	var out []Branch
	for page := 1; page <= 20; page++ {
		var b []Branch
		if err := c.do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/branches?limit=50&page=%d", esc(owner), esc(name), page), nil, &b); err != nil {
			return nil, err
		}
		out = append(out, b...)
		if len(b) < 50 {
			break
		}
	}
	return out, nil
}

func (c *Client) Branch(ctx context.Context, owner, name, branch string) (*Branch, error) {
	var b Branch
	return &b, c.do(ctx, "GET", "/repos/"+esc(owner)+"/"+esc(name)+"/branches/"+escPath(branch), nil, &b)
}

func (c *Client) CreateBranch(ctx context.Context, owner, name, branch, from string) (*Branch, error) {
	var b Branch
	err := c.do(ctx, "POST", "/repos/"+esc(owner)+"/"+esc(name)+"/branches", map[string]any{
		"new_branch_name": branch, "old_ref_name": from,
	}, &b)
	return &b, err
}

type TreeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"` // blob or tree
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

// Tree lists every file at ref (recursive).
func (c *Client) Tree(ctx context.Context, owner, name, ref string) ([]TreeEntry, error) {
	var out []TreeEntry
	for page := 1; page <= 20; page++ {
		var t struct {
			Tree      []TreeEntry `json:"tree"`
			Truncated bool        `json:"truncated"`
		}
		if err := c.do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/git/trees/%s?recursive=true&per_page=1000&page=%d", esc(owner), esc(name), esc(ref), page), nil, &t); err != nil {
			return nil, err
		}
		for _, e := range t.Tree {
			if e.Type == "blob" {
				out = append(out, e)
			}
		}
		if !t.Truncated {
			break
		}
	}
	return out, nil
}

type File struct {
	Path    string `json:"path"`
	SHA     string `json:"sha"`
	Size    int64  `json:"size"`
	Content string `json:"-"`
	// LastCommit is the newest commit at ref that touched the file.
	LastCommit string `json:"last_commit_sha"`
}

// File reads one file at ref.
func (c *Client) File(ctx context.Context, owner, name, path, ref string) (*File, error) {
	var f struct {
		Type       string `json:"type"`
		Path       string `json:"path"`
		SHA        string `json:"sha"`
		Size       int64  `json:"size"`
		Encoding   string `json:"encoding"`
		Content    string `json:"content"`
		LastCommit string `json:"last_commit_sha"`
	}
	p := "/repos/" + esc(owner) + "/" + esc(name) + "/contents/" + escPath(path)
	if ref != "" {
		p += "?ref=" + url.QueryEscape(ref)
	}
	if err := c.do(ctx, "GET", p, nil, &f); err != nil {
		return nil, err
	}
	if f.Type != "file" {
		return nil, &Error{Status: 404, Method: "GET", Path: p, Message: "not a file"}
	}
	b, err := base64.StdEncoding.DecodeString(f.Content)
	if err != nil {
		return nil, fmt.Errorf("file %s: %w", path, err)
	}
	return &File{Path: f.Path, SHA: f.SHA, Size: f.Size, Content: string(b), LastCommit: f.LastCommit}, nil
}

// FileChange is one entry of a multi-file commit.
type FileChange struct {
	Operation string `json:"operation"` // create, update, delete
	Path      string `json:"path"`
	Content   string `json:"content,omitempty"` // base64, set by ChangeFiles
	SHA       string `json:"sha,omitempty"`     // blob sha, needed for update and delete
	FromPath  string `json:"from_path,omitempty"`
	content   string
}

// Put creates or replaces a file (sha = the blob it replaces, "" for a new file).
func Put(path, content, sha string) FileChange {
	op := "create"
	if sha != "" {
		op = "update"
	}
	return FileChange{Operation: op, Path: path, SHA: sha, content: content}
}

func Delete(path, sha string) FileChange {
	return FileChange{Operation: "delete", Path: path, SHA: sha}
}

// Move renames from to path (sha = the blob of from), optionally with new content.
func Move(from, path, content, sha string) FileChange {
	return FileChange{Operation: "update", FromPath: from, Path: path, SHA: sha, content: content}
}

type Commit struct {
	SHA     string `json:"sha"`
	HTMLURL string `json:"html_url"`
	Message string `json:"message"`
	Author  struct {
		Name  string    `json:"name"`
		Email string    `json:"email"`
		Date  time.Time `json:"date"`
	} `json:"author"`
	Login string `json:"login"`
}

// ChangeFiles makes one commit on branch with every change.
func (c *Client) ChangeFiles(ctx context.Context, owner, name, branch, message string, changes []FileChange) (*Commit, error) {
	files := make([]FileChange, len(changes))
	for i, ch := range changes {
		if ch.Operation != "delete" {
			ch.Content = base64.StdEncoding.EncodeToString([]byte(ch.content))
		}
		files[i] = ch
	}
	var out struct {
		Commit struct {
			SHA     string `json:"sha"`
			HTMLURL string `json:"html_url"`
			Message string `json:"message"`
		} `json:"commit"`
	}
	err := c.do(ctx, "POST", "/repos/"+esc(owner)+"/"+esc(name)+"/contents", map[string]any{
		"branch": branch, "message": message, "files": files,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &Commit{SHA: out.Commit.SHA, HTMLURL: out.Commit.HTMLURL, Message: out.Commit.Message}, nil
}

// ChangeFilesAs is ChangeFiles committed by the client's user with someone else as
// the author: docver's bot writes main, the person who made the edit is the author.
func (c *Client) ChangeFilesAs(ctx context.Context, owner, name, branch, message string, changes []FileChange, authorName, authorEmail string) (*Commit, error) {
	files := make([]FileChange, len(changes))
	for i, ch := range changes {
		if ch.Operation != "delete" {
			ch.Content = base64.StdEncoding.EncodeToString([]byte(ch.content))
		}
		files[i] = ch
	}
	var out struct {
		Commit struct {
			SHA     string `json:"sha"`
			HTMLURL string `json:"html_url"`
			Message string `json:"message"`
		} `json:"commit"`
	}
	err := c.do(ctx, "POST", "/repos/"+esc(owner)+"/"+esc(name)+"/contents", map[string]any{
		"branch": branch, "message": message, "files": files,
		"author": map[string]string{"name": authorName, "email": authorEmail},
	}, &out)
	if err != nil {
		return nil, err
	}
	return &Commit{SHA: out.Commit.SHA, HTMLURL: out.Commit.HTMLURL, Message: out.Commit.Message}, nil
}

// Commits lists commits at ref, newest first (path: only those touching it).
func (c *Client) Commits(ctx context.Context, owner, name, ref, path string, limit int) ([]Commit, error) {
	q := url.Values{"sha": {ref}, "limit": {fmt.Sprint(limit)}, "stat": {"false"}, "verification": {"false"}, "files": {"false"}}
	if path != "" {
		q.Set("path", path)
	}
	var raw []struct {
		SHA     string `json:"sha"`
		HTMLURL string `json:"html_url"`
		Commit  struct {
			Message string `json:"message"`
			Author  struct {
				Name  string    `json:"name"`
				Email string    `json:"email"`
				Date  time.Time `json:"date"`
			} `json:"author"`
		} `json:"commit"`
		Author *struct {
			Login string `json:"login"`
		} `json:"author"`
	}
	if err := c.do(ctx, "GET", "/repos/"+esc(owner)+"/"+esc(name)+"/commits?"+q.Encode(), nil, &raw); err != nil {
		return nil, err
	}
	out := make([]Commit, len(raw))
	for i, r := range raw {
		out[i] = Commit{SHA: r.SHA, HTMLURL: r.HTMLURL, Message: r.Commit.Message}
		out[i].Author.Name, out[i].Author.Email, out[i].Author.Date = r.Commit.Author.Name, r.Commit.Author.Email, r.Commit.Author.Date
		if r.Author != nil {
			out[i].Login = r.Author.Login
		}
	}
	return out, nil
}

// ResolveRef returns the commit sha of a branch, tag or sha.
func (c *Client) ResolveRef(ctx context.Context, owner, name, ref string) (string, error) {
	cs, err := c.Commits(ctx, owner, name, ref, "", 1)
	if err != nil {
		return "", err
	}
	if len(cs) == 0 {
		return "", &Error{Status: 404, Method: "GET", Path: "commits", Message: "no commits at " + ref}
	}
	return cs[0].SHA, nil
}

// Tags

type Tag struct {
	Name    string `json:"name"`
	Message string `json:"message"`
	Commit  struct {
		SHA string `json:"sha"`
	} `json:"commit"`
}

func (c *Client) Tags(ctx context.Context, owner, name string) ([]Tag, error) {
	var out []Tag
	for page := 1; page <= 40; page++ {
		var t []Tag
		if err := c.do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/tags?limit=50&page=%d", esc(owner), esc(name), page), nil, &t); err != nil {
			return nil, err
		}
		out = append(out, t...)
		if len(t) < 50 {
			break
		}
	}
	return out, nil
}

// CreateTag makes an annotated tag at target (a sha or branch).
func (c *Client) CreateTag(ctx context.Context, owner, name, tag, target, message string) (*Tag, error) {
	var t Tag
	err := c.do(ctx, "POST", "/repos/"+esc(owner)+"/"+esc(name)+"/tags", map[string]any{
		"tag_name": tag, "target": target, "message": message,
	}, &t)
	return &t, err
}

// Pull requests

type Pull struct {
	Number  int64  `json:"number"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	State   string `json:"state"` // open or closed
	Merged  bool   `json:"merged"`
	HTMLURL string `json:"html_url"`
	Draft   bool   `json:"draft"`
	// Mergeable is false while there are conflicts with the base (Forgejo checks it
	// in the background after each push).
	Mergeable      bool    `json:"mergeable"`
	MergeCommitSHA *string `json:"merge_commit_sha"`
	MergedBy       *struct {
		Login string `json:"login"`
	} `json:"merged_by"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	Created time.Time `json:"created_at"`
}

func (c *Client) CreatePull(ctx context.Context, owner, name, head, base, title, body string) (*Pull, error) {
	var p Pull
	err := c.do(ctx, "POST", "/repos/"+esc(owner)+"/"+esc(name)+"/pulls", map[string]any{
		"head": head, "base": base, "title": title, "body": body,
	}, &p)
	return &p, err
}

func (c *Client) Pulls(ctx context.Context, owner, name string) ([]Pull, error) {
	var out []Pull
	for page := 1; page <= 40; page++ {
		var p []Pull
		if err := c.do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/pulls?state=all&limit=50&page=%d", esc(owner), esc(name), page), nil, &p); err != nil {
			return nil, err
		}
		out = append(out, p...)
		if len(p) < 50 {
			break
		}
	}
	return out, nil
}

func (c *Client) Pull(ctx context.Context, owner, name string, number int64) (*Pull, error) {
	var p Pull
	return &p, c.do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/pulls/%d", esc(owner), esc(name), number), nil, &p)
}

// EditPull changes a pull request (title, body, state "closed" or "open").
func (c *Client) EditPull(ctx context.Context, owner, name string, number int64, fields map[string]any) error {
	return c.do(ctx, "PATCH", fmt.Sprintf("/repos/%s/%s/pulls/%d", esc(owner), esc(name), number), fields, nil)
}

// ReviewComment is a line comment in a review: on the new side (NewLine) or the old.
type ReviewComment struct {
	Path    string `json:"path"`
	Body    string `json:"body"`
	NewLine int    `json:"new_position,omitempty"`
	OldLine int    `json:"old_position,omitempty"`
}

// CreateReview posts a review (event APPROVED, REQUEST_CHANGES or COMMENT) on commit.
func (c *Client) CreateReview(ctx context.Context, owner, name string, number int64, event, body, commit string, comments []ReviewComment) (int64, error) {
	in := map[string]any{"event": event, "body": body, "commit_id": commit}
	if len(comments) > 0 {
		in["comments"] = comments
	}
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", esc(owner), esc(name), number), in, &out)
	return out.ID, err
}

// Comment adds a comment to a pull request's conversation.
func (c *Client) Comment(ctx context.Context, owner, name string, number int64, body string) error {
	return c.do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/issues/%d/comments", esc(owner), esc(name), number), map[string]any{"body": body}, nil)
}

// SquashMerge merges a pull request as one commit if its head is still head, and
// deletes the branch. Forgejo answers 405 while it is still checking the pull request
// after a push; that is retried for up to 30 s. Returns the merge commit.
func (c *Client) SquashMerge(ctx context.Context, owner, name string, number int64, head, title, message string) (string, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", esc(owner), esc(name), number)
	in := map[string]any{"Do": "squash", "MergeTitleField": title, "MergeMessageField": message,
		"head_commit_id": head, "delete_branch_after_merge": true}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := c.do(ctx, "POST", path, in, nil)
		if err == nil {
			break
		}
		if !IsStatus(err, 405) || time.Now().After(deadline) {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	p, err := c.Pull(ctx, owner, name, number)
	if err != nil {
		return "", err
	}
	if !p.Merged || p.MergeCommitSHA == nil {
		return "", fmt.Errorf("pull %d isn't merged after the merge call", number)
	}
	return *p.MergeCommitSHA, nil
}

// UpdatePull brings main into the pull request's branch (style merge or rebase).
func (c *Client) UpdatePull(ctx context.Context, owner, name string, number int64, style string) error {
	return c.do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/pulls/%d/update?style=%s", esc(owner), esc(name), number, url.QueryEscape(style)), nil, nil)
}

// Raw calls any API path (relative to /api/v1), for calls without a method here.
func (c *Client) Raw(ctx context.Context, method, path string, in, out any) error {
	return c.do(ctx, method, path, in, out)
}
