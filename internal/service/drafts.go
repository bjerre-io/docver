package service

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bjerre-io/docver/internal/auth"
	"github.com/jackc/pgx/v5"
)

// Drafts: persistent edits per user and branch (never main). The editor saves a draft a
// second after typing stops; a draft becomes a commit when its owner commits, submits a
// round, or leaves it idle for AutosaveIdle (autosave, on the server).

// AutosaveIdle is how long a draft waits untouched before autosave commits it.
const AutosaveIdle = 10 * time.Minute

type Draft struct {
	Branch      string    `json:"branch"`
	Path        string    `json:"path"`
	Username    string    `json:"username"`
	Content     *string   `json:"content,omitempty"` // nil: the draft deletes the file
	Deleted     bool      `json:"deleted"`
	BaseCommit  string    `json:"base_commit"`
	BaseBlobSHA string    `json:"base_blob_sha,omitempty"` // "" for a new file
	Version     int       `json:"version"`
	UpdatedAt   time.Time `json:"updated_at"`
	// Status against the branch head: clean (commits as is), conflict (someone changed
	// the file since the draft started: merge, then save with the new base), unchanged
	// (same as the branch), or branch-gone.
	Status string `json:"status,omitempty"`
}

// gitBlobSHA is git's id of a file with this content.
func gitBlobSHA(content string) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write([]byte(content))
	return hex.EncodeToString(h.Sum(nil))
}

// status compares a draft with the branch's files (nil: the branch is gone).
func (d *Draft) status(head map[string]string) string {
	if head == nil {
		return "branch-gone"
	}
	cur := head[d.Path]
	switch {
	case cur != d.BaseBlobSHA:
		if d.Content != nil && cur == gitBlobSHA(*d.Content) {
			return "unchanged" // someone made the same change
		}
		return "conflict"
	case d.Content == nil && cur == "":
		return "unchanged"
	case d.Content != nil && cur == gitBlobSHA(*d.Content):
		return "unchanged"
	}
	return "clean"
}

const draftColumns = `branch, path, username, content, base_commit, coalesce(base_blob_sha, ''), version, updated_at`

func scanDraft(row pgx.Row) (*Draft, error) {
	var d Draft
	if err := row.Scan(&d.Branch, &d.Path, &d.Username, &d.Content, &d.BaseCommit, &d.BaseBlobSHA, &d.Version, &d.UpdatedAt); err != nil {
		return nil, err
	}
	d.Deleted = d.Content == nil
	return &d, nil
}

func (s *Service) headBlobs(ctx context.Context, slug, branch string) (map[string]string, string, error) {
	b, err := s.FJ.Branch(ctx, s.Cfg.Org, slug, branch)
	if err != nil {
		if e := fjErr(err, ""); errors.As(e, new(*Problem)) {
			return nil, "", nil
		}
		return nil, "", err
	}
	m, err := blobs(ctx, s.FJ, s.Cfg.Org, slug, b.Commit.ID)
	return m, b.Commit.ID, err
}

type Editor struct {
	Username  string    `json:"username"`
	Paths     []string  `json:"paths"`
	UpdatedAt time.Time `json:"updated_at"`
}

type DraftList struct {
	Branch string   `json:"branch"`
	Head   string   `json:"head,omitempty"`
	Mine   []Draft  `json:"mine"`
	Others []Editor `json:"others"` // "Eve is editing"
}

// Drafts lists the caller's drafts on a branch, with their status, and who else has
// drafts there. Content is left out (read one draft for it).
func (s *Service) Drafts(ctx context.Context, who *auth.Who, slug, branch string) (*DraftList, error) {
	if err := s.writableBranch(ctx, slug, branch); err != nil {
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
	head, sha, err := s.headBlobs(ctx, slug, branch)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `select `+draftColumns+` from draft where doc_set_id = $1 and branch = $2 order by username, path`, setID, branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &DraftList{Branch: branch, Head: sha, Mine: []Draft{}, Others: []Editor{}}
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		if d.Username == user {
			d.Status = d.status(head)
			d.Content = nil
			out.Mine = append(out.Mine, *d)
			continue
		}
		if n := len(out.Others); n > 0 && out.Others[n-1].Username == d.Username {
			out.Others[n-1].Paths = append(out.Others[n-1].Paths, d.Path)
			if d.UpdatedAt.After(out.Others[n-1].UpdatedAt) {
				out.Others[n-1].UpdatedAt = d.UpdatedAt
			}
		} else {
			out.Others = append(out.Others, Editor{Username: d.Username, Paths: []string{d.Path}, UpdatedAt: d.UpdatedAt})
		}
	}
	return out, rows.Err()
}

// GetDraft returns the caller's draft of one file, or 404.
func (s *Service) GetDraft(ctx context.Context, who *auth.Who, slug, branch, p string) (*Draft, error) {
	if err := s.writableBranch(ctx, slug, branch); err != nil {
		return nil, err
	}
	p, err := cleanPath(p)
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
	d, err := scanDraft(s.DB.QueryRow(ctx, `select `+draftColumns+` from draft where doc_set_id = $1 and branch = $2 and path = $3 and username = $4`, setID, branch, p, user))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Sprintf("no draft of %s on %s", p, branch))
	}
	if err != nil {
		return nil, err
	}
	head, _, err := s.headBlobs(ctx, slug, branch)
	if err != nil {
		return nil, err
	}
	d.Status = d.status(head)
	return d, nil
}

type DraftSave struct {
	Content     *string `json:"content"` // null: delete the file
	BaseCommit  string  `json:"base_commit"`
	BaseBlobSHA string  `json:"base_blob_sha"` // the blob the edit started from; "" for a new file
}

// SaveDraft stores the caller's draft of one file. ifMatch is the version the editor
// last saw ("" for a new draft): if another tab saved since, it is a 412 with the
// current version, so the editor reloads instead of overwriting.
func (s *Service) SaveDraft(ctx context.Context, who *auth.Who, slug, branch, p, ifMatch string, in DraftSave) (*Draft, error) {
	if err := s.writableBranch(ctx, slug, branch); err != nil {
		return nil, err
	}
	p, err := cleanPath(p)
	if err != nil {
		return nil, err
	}
	if in.Content != nil && len(*in.Content) > maxFileBytes {
		return nil, badRequest("a file may be up to 1 MB")
	}
	if len(in.BaseCommit) < 7 || len(in.BaseCommit) > 64 {
		return nil, badRequest("base_commit (the branch head the edit started from) is required")
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return nil, err
	}
	var blob *string
	if in.BaseBlobSHA != "" {
		blob = &in.BaseBlobSHA
	}
	var row pgx.Row
	if ifMatch == "" {
		row = s.DB.QueryRow(ctx, `insert into draft (doc_set_id, branch, path, username, content, base_commit, base_blob_sha)
			values ($1, $2, $3, $4, $5, $6, $7) on conflict do nothing returning `+draftColumns, setID, branch, p, user, in.Content, in.BaseCommit, blob)
	} else {
		v, err := strconv.Atoi(strings.Trim(ifMatch, `"W/`))
		if err != nil {
			return nil, badRequest("If-Match must be the draft's version")
		}
		row = s.DB.QueryRow(ctx, `update draft set content = $5, base_commit = $6, base_blob_sha = $7, version = version + 1, updated_at = now()
			where doc_set_id = $1 and branch = $2 and path = $3 and username = $4 and version = $8 returning `+draftColumns,
			setID, branch, p, user, in.Content, in.BaseCommit, blob, v)
	}
	d, err := scanDraft(row)
	if errors.Is(err, pgx.ErrNoRows) {
		var cur int
		e := s.DB.QueryRow(ctx, `select version from draft where doc_set_id = $1 and branch = $2 and path = $3 and username = $4`, setID, branch, p, user).Scan(&cur)
		if errors.Is(e, pgx.ErrNoRows) {
			return nil, problem(412, "Precondition failed", "the draft is gone (committed or discarded): reload the file", "conflict", "draft-gone")
		}
		return nil, problem(412, "Precondition failed", "a newer version of this draft was saved (another tab?): reload it", "conflict", "draft-version", "version", cur)
	}
	if err != nil {
		return nil, err
	}
	// The editor's "others are editing" list (changes/live-updates.md, 1): a new draft
	// at once, saves of it at most every draftEventGap.
	s.recordDraftEvent(ctx, setID, branch, []string{p}, user, viaOf(who), ifMatch != "")
	return d, nil
}

// DiscardDraft drops the caller's draft of one file.
func (s *Service) DiscardDraft(ctx context.Context, who *auth.Who, slug, branch, p string) error {
	if err := s.writableBranch(ctx, slug, branch); err != nil {
		return err
	}
	p, err := cleanPath(p)
	if err != nil {
		return err
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return err
	}
	user, err := s.actor(ctx, who)
	if err != nil {
		return err
	}
	tag, err := s.DB.Exec(ctx, `delete from draft where doc_set_id = $1 and branch = $2 and path = $3 and username = $4`, setID, branch, p, user)
	if err == nil && tag.RowsAffected() == 0 {
		return notFound(fmt.Sprintf("no draft of %s on %s", p, branch))
	}
	if err == nil {
		s.recordDraftEvent(ctx, setID, branch, []string{p}, user, viaOf(who), false)
	}
	return err
}

type DraftCommit struct {
	Branch  string   `json:"branch"`
	Message string   `json:"message,omitempty"`
	Paths   []string `json:"paths,omitempty"` // default: all my drafts on the branch
}

type DraftCommitResult struct {
	*CommitResult
	Committed []string `json:"committed"`
	Unchanged []string `json:"unchanged,omitempty"` // dropped: the branch already had them
}

// CommitDrafts commits the caller's drafts on a branch as one commit. A draft whose
// file changed on the branch since it started is a conflict (409 naming the paths;
// nothing is committed); others are rebased silently.
func (s *Service) CommitDrafts(ctx context.Context, who *auth.Who, slug string, in DraftCommit) (*DraftCommitResult, error) {
	if err := s.writableBranch(ctx, slug, in.Branch); err != nil {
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
	res, conflicts, err := s.commitDrafts(ctx, setID, slug, in.Branch, user, trailer(who), in.Message, in.Paths)
	if err != nil {
		return nil, err
	}
	if len(conflicts) > 0 {
		return nil, problem(409, "Conflict", "these files changed on "+in.Branch+" since your drafts started; merge them first: "+strings.Join(conflicts, ", "),
			"conflict", "file-changed", "paths", conflicts)
	}
	if res == nil {
		return nil, problem(409, "Conflict", "no drafts to commit on "+in.Branch, "conflict", "no-drafts")
	}
	return res, nil
}

// commitDrafts commits user's drafts on branch (only paths, if given). With conflicts
// nothing is committed and they are returned; res is nil when there was nothing to
// commit. A draft saved again while the commit ran is kept, rebased on the commit.
func (s *Service) commitDrafts(ctx context.Context, setID int64, slug, branch, user, trail, message string, paths []string) (*DraftCommitResult, []string, error) {
	rows, err := s.DB.Query(ctx, `select `+draftColumns+` from draft where doc_set_id = $1 and branch = $2 and username = $3 order by path`, setID, branch, user)
	if err != nil {
		return nil, nil, err
	}
	var drafts []*Draft
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		if len(paths) == 0 || slices.Contains(paths, d.Path) {
			drafts = append(drafts, d)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(drafts) == 0 {
		return nil, nil, nil
	}
	head, sha, err := s.headBlobs(ctx, slug, branch)
	if err != nil {
		return nil, nil, err
	}
	if head == nil {
		return nil, nil, problem(409, "Conflict", fmt.Sprintf("branch %s is gone (accepted or deleted)", branch), "conflict", "branch-gone")
	}
	var conflicts, unchanged, committed []string
	var ops []FileOp
	for _, d := range drafts {
		switch d.status(head) {
		case "conflict":
			conflicts = append(conflicts, d.Path)
		case "unchanged":
			unchanged = append(unchanged, d.Path)
		default:
			committed = append(committed, d.Path)
			if d.Content == nil {
				ops = append(ops, FileOp{Op: "delete", Path: d.Path, BlobSHA: d.BaseBlobSHA})
			} else {
				ops = append(ops, FileOp{Op: "put", Path: d.Path, Content: d.Content, BlobSHA: d.BaseBlobSHA, New: d.BaseBlobSHA == ""})
			}
		}
	}
	if len(conflicts) > 0 {
		return nil, conflicts, nil
	}
	out := &DraftCommitResult{Committed: committed, Unchanged: unchanged}
	newHead := sha
	if len(ops) > 0 {
		msg := strings.TrimSpace(message)
		if msg == "" {
			msg = "Edit " + strings.Join(committed, ", ")
		}
		res, err := s.commitAs(ctx, user, trail, setID, slug, msg, NewCommit{Branch: branch, BaseCommit: sha, Message: msg, Changes: ops})
		var p *Problem
		if errors.As(err, &p) && p.Extra["conflict"] == "file-changed" {
			// The branch moved between our read and the commit.
			ps, _ := p.Extra["paths"].([]string)
			return nil, ps, nil
		}
		if err != nil {
			return nil, nil, err
		}
		out.CommitResult = res
		newHead = res.Commit
	} else {
		out.CommitResult = &CommitResult{Commit: sha, Branch: branch, URL: s.repoURL(slug) + "/commit/" + sha}
	}
	for _, d := range drafts {
		var blob *string
		if d.Content != nil {
			b := gitBlobSHA(*d.Content)
			blob = &b
		}
		// Drop the draft if it wasn't saved again meanwhile; otherwise its newer content
		// builds on what was just committed.
		if _, err := s.DB.Exec(ctx, `delete from draft where doc_set_id = $1 and branch = $2 and path = $3 and username = $4 and version = $5`,
			setID, branch, d.Path, user, d.Version); err != nil {
			return nil, nil, err
		}
		if _, err := s.DB.Exec(ctx, `update draft set base_commit = $5, base_blob_sha = $6
			where doc_set_id = $1 and branch = $2 and path = $3 and username = $4`, setID, branch, d.Path, user, newHead, blob); err != nil {
			return nil, nil, err
		}
	}
	via := "web" // the editor's drafts, or their autosave
	if trail != "" {
		via = "mcp"
	}
	var done []string
	for _, d := range drafts {
		done = append(done, d.Path)
	}
	s.recordDraftEvent(ctx, setID, branch, done, user, via, false)
	return out, nil, nil
}

// Autosave commits drafts left idle for AutosaveIdle, one commit per person and
// branch, as that person. Conflicted drafts and drafts on vanished branches stay.
func (s *Service) Autosave(ctx context.Context) (int, error) {
	rows, err := s.DB.Query(ctx, `select d.doc_set_id, s.slug, d.branch, d.username from draft d join doc_set s on s.id = d.doc_set_id
		group by d.doc_set_id, s.slug, d.branch, d.username having max(d.updated_at) < now() - $1::interval`,
		fmt.Sprintf("%d seconds", int(AutosaveIdle.Seconds())))
	if err != nil {
		return 0, err
	}
	type group struct {
		setID              int64
		slug, branch, user string
	}
	var groups []group
	for rows.Next() {
		var g group
		if err := rows.Scan(&g.setID, &g.slug, &g.branch, &g.user); err != nil {
			rows.Close()
			return 0, err
		}
		groups = append(groups, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, g := range groups {
		var paths []string
		if err := s.DB.QueryRow(ctx, `select array_agg(path order by path) from draft where doc_set_id = $1 and branch = $2 and username = $3`,
			g.setID, g.branch, g.user).Scan(&paths); err != nil {
			return n, err
		}
		head, _, err := s.headBlobs(ctx, g.slug, g.branch)
		if err != nil {
			s.Log.Error("autosave", "set", g.slug, "branch", g.branch, "err", err)
			continue
		}
		if head == nil {
			continue // branch gone: the drafts stay until their owner deals with them
		}
		// Only the clean ones: conflicts wait for their owner.
		var clean []string
		for _, p := range paths {
			d, err := scanDraft(s.DB.QueryRow(ctx, `select `+draftColumns+` from draft where doc_set_id = $1 and branch = $2 and path = $3 and username = $4`, g.setID, g.branch, p, g.user))
			if err == nil && d.status(head) != "conflict" {
				clean = append(clean, p)
			}
		}
		if len(clean) == 0 {
			continue
		}
		res, conflicts, err := s.commitDrafts(ctx, g.setID, g.slug, g.branch, g.user, "", "Autosave: "+strings.Join(clean, ", "), clean)
		if err != nil {
			s.Log.Error("autosave", "set", g.slug, "branch", g.branch, "user", g.user, "err", err)
			continue
		}
		if len(conflicts) == 0 && res != nil {
			n++
			s.Log.Info("autosaved", "set", g.slug, "branch", g.branch, "user", g.user, "files", len(res.Committed))
		}
	}
	return n, nil
}

// AutosaveEvery runs Autosave on a timer.
func (s *Service) AutosaveEvery(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.Autosave(ctx); err != nil {
				s.Log.Error("autosave", "err", err)
			}
		}
	}
}

// unsavedDrafts lists everyone's drafts on a branch (the accept dialog warns about them).
func (s *Service) unsavedDrafts(ctx context.Context, setID int64, branch string) ([]Editor, error) {
	rows, err := s.DB.Query(ctx, `select username, array_agg(path order by path), max(updated_at) from draft
		where doc_set_id = $1 and branch = $2 group by username order by username`, setID, branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Editor{}
	for rows.Next() {
		var e Editor
		if err := rows.Scan(&e.Username, &e.Paths, &e.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
