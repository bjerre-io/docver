package service

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/aymanbagabas/go-udiff"
	"github.com/bjerre-io/docver/internal/forgejo"
	"github.com/bjerre-io/docver/internal/templates"
)

func renderTemplates(kind, title, slug string, ids IDs) (map[string]string, error) {
	return templates.Render(kind, templates.Data{Title: title, Slug: slug, Kind: kind, Design: ids.Design, Devlog: ids.Devlog})
}

// fjErr turns Forgejo's 404 into a problem naming what is missing.
func fjErr(err error, what string) error {
	if forgejo.IsStatus(err, 404) {
		return notFound(what)
	}
	return err
}

func cleanRef(ref string) (string, error) {
	if ref == "" {
		return "main", nil
	}
	if strings.Contains(ref, "..") || strings.ContainsAny(ref, " ~^:?*[\\") || strings.HasPrefix(ref, "/") || len(ref) > 200 {
		return "", badRequest(fmt.Sprintf("ref %q isn't a branch, tag or commit", ref))
	}
	return ref, nil
}

func cleanPath(p string) (string, error) {
	p = strings.TrimPrefix(p, "/")
	if p == "" || len(p) > 400 || path.Clean(p) != p || strings.HasPrefix(p, "../") || p == ".." || strings.HasPrefix(p, ".git/") {
		return "", badRequest(fmt.Sprintf("path %q isn't a file path inside the set", p))
	}
	return p, nil
}

type BranchInfo struct {
	Name      string `json:"name"`
	Head      string `json:"head"`
	Protected bool   `json:"protected"`
	Change    int    `json:"change,omitempty"`
}

// Branches lists a set's branches with the change each one belongs to.
func (s *Service) Branches(ctx context.Context, slug string) ([]BranchInfo, error) {
	id, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	bs, err := s.FJ.Branches(ctx, s.Cfg.Org, slug)
	if err != nil {
		return nil, fjErr(err, "repo "+slug)
	}
	byBranch := map[string]int{}
	rows, err := s.DB.Query(ctx, `select branch, number from change where doc_set_id = $1 and state not in ('accepted', 'abandoned')`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b string
		var n int
		if err := rows.Scan(&b, &n); err != nil {
			return nil, err
		}
		byBranch[b] = n
	}
	out := make([]BranchInfo, 0, len(bs))
	for _, b := range bs {
		out = append(out, BranchInfo{Name: b.Name, Head: b.Commit.ID, Protected: b.Protected, Change: byBranch[b.Name]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, rows.Err()
}

type TreeFile struct {
	Path    string `json:"path"`
	BlobSHA string `json:"blob_sha"`
	Size    int64  `json:"size"`
}

type Tree struct {
	Ref    string     `json:"ref"`
	Commit string     `json:"commit"`
	Files  []TreeFile `json:"files"`
}

// Tree lists the files at a branch, tag or commit.
func (s *Service) Tree(ctx context.Context, slug, ref string) (*Tree, error) {
	if _, err := s.setID(ctx, slug); err != nil {
		return nil, err
	}
	ref, err := cleanRef(ref)
	if err != nil {
		return nil, err
	}
	sha, err := s.FJ.ResolveRef(ctx, s.Cfg.Org, slug, ref)
	if err != nil {
		return nil, fjErr(err, fmt.Sprintf("no ref %q in %q", ref, slug))
	}
	entries, err := s.FJ.Tree(ctx, s.Cfg.Org, slug, sha)
	if err != nil {
		return nil, fjErr(err, fmt.Sprintf("no ref %q in %q", ref, slug))
	}
	t := &Tree{Ref: ref, Commit: sha, Files: make([]TreeFile, 0, len(entries))}
	for _, e := range entries {
		t.Files = append(t.Files, TreeFile{Path: e.Path, BlobSHA: e.SHA, Size: e.Size})
	}
	return t, nil
}

type FileContent struct {
	Path    string `json:"path"`
	Ref     string `json:"ref"`
	Content string `json:"content"`
	BlobSHA string `json:"blob_sha"`
	Commit  string `json:"commit"` // the newest commit at ref that touched the file
}

func (s *Service) File(ctx context.Context, slug, p, ref string) (*FileContent, error) {
	if _, err := s.setID(ctx, slug); err != nil {
		return nil, err
	}
	ref, err := cleanRef(ref)
	if err != nil {
		return nil, err
	}
	if p, err = cleanPath(p); err != nil {
		return nil, err
	}
	f, err := s.FJ.File(ctx, s.Cfg.Org, slug, p, ref)
	if err != nil {
		return nil, fjErr(err, fmt.Sprintf("no file %q at %q in %q", p, ref, slug))
	}
	return &FileContent{Path: f.Path, Ref: ref, Content: f.Content, BlobSHA: f.SHA, Commit: f.LastCommit}, nil
}

type HistoryEntry struct {
	Commit  string    `json:"commit"`
	Message string    `json:"message"`
	Author  string    `json:"author"`
	Login   string    `json:"login,omitempty"`
	At      time.Time `json:"at"`
	URL     string    `json:"url"`
}

func (s *Service) History(ctx context.Context, slug, ref, p string, limit int) ([]HistoryEntry, error) {
	if _, err := s.setID(ctx, slug); err != nil {
		return nil, err
	}
	ref, err := cleanRef(ref)
	if err != nil {
		return nil, err
	}
	if p != "" {
		if p, err = cleanPath(p); err != nil {
			return nil, err
		}
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	cs, err := s.FJ.Commits(ctx, s.Cfg.Org, slug, ref, p, limit)
	if err != nil {
		return nil, fjErr(err, fmt.Sprintf("no ref %q in %q", ref, slug))
	}
	out := make([]HistoryEntry, len(cs))
	for i, c := range cs {
		out[i] = HistoryEntry{Commit: c.SHA, Message: c.Message, Author: c.Author.Name, Login: c.Login, At: c.Author.Date, URL: c.HTMLURL}
	}
	return out, nil
}

type FileDiff struct {
	Path   string `json:"path"`
	Status string `json:"status"` // added, deleted, modified
	Diff   string `json:"diff"`   // unified, 3 lines of context
	Base   string `json:"base,omitempty"`
	Head   string `json:"head,omitempty"`
}

type Comparison struct {
	Base       string     `json:"base"`
	Head       string     `json:"head"`
	BaseCommit string     `json:"base_commit"`
	HeadCommit string     `json:"head_commit"`
	Files      []FileDiff `json:"files"`
	Truncated  bool       `json:"truncated,omitempty"`
}

const (
	maxDiffFiles = 100
	maxDiffBytes = 1 << 20
)

// Compare diffs two refs file by file (both contents included, for a merge view when
// withContent).
func (s *Service) Compare(ctx context.Context, slug, base, head string, withContent bool) (*Comparison, error) {
	if _, err := s.setID(ctx, slug); err != nil {
		return nil, err
	}
	var err error
	if base, err = cleanRef(base); err != nil {
		return nil, err
	}
	if head, err = cleanRef(head); err != nil {
		return nil, err
	}
	bt, err := s.Tree(ctx, slug, base)
	if err != nil {
		return nil, err
	}
	ht, err := s.Tree(ctx, slug, head)
	if err != nil {
		return nil, err
	}
	c := &Comparison{Base: base, Head: head, BaseCommit: bt.Commit, HeadCommit: ht.Commit, Files: []FileDiff{}}
	old := map[string]string{}
	for _, f := range bt.Files {
		old[f.Path] = f.BlobSHA
	}
	cur := map[string]string{}
	for _, f := range ht.Files {
		cur[f.Path] = f.BlobSHA
	}
	var paths []string
	for p, sha := range cur {
		if old[p] != sha {
			paths = append(paths, p)
		}
	}
	for p := range old {
		if _, ok := cur[p]; !ok {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	if len(paths) > maxDiffFiles {
		paths, c.Truncated = paths[:maxDiffFiles], true
	}
	read := func(p, commit string, present bool) (string, error) {
		if !present {
			return "", nil
		}
		f, err := s.FJ.File(ctx, s.Cfg.Org, slug, p, commit)
		if err != nil {
			return "", err
		}
		return f.Content, nil
	}
	total := 0
	for _, p := range paths {
		_, inOld := old[p]
		_, inCur := cur[p]
		a, err := read(p, bt.Commit, inOld)
		if err != nil {
			return nil, err
		}
		b, err := read(p, ht.Commit, inCur)
		if err != nil {
			return nil, err
		}
		status := "modified"
		switch {
		case !inOld:
			status = "added"
		case !inCur:
			status = "deleted"
		}
		d := FileDiff{Path: p, Status: status, Diff: udiff.Unified("a/"+p, "b/"+p, a, b)}
		if withContent {
			d.Base, d.Head = a, b
		}
		total += len(d.Diff) + len(d.Base) + len(d.Head)
		if total > maxDiffBytes {
			c.Truncated = true
			break
		}
		c.Files = append(c.Files, d)
	}
	return c, nil
}
