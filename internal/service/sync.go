package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The webhook payload fields docver reads.
type hookPayload struct {
	Action  string `json:"action"`
	Ref     string `json:"ref"`
	RefType string `json:"ref_type"`
	SHA     string `json:"sha"`
	Number  int64  `json:"number"`
	// push: the heads before and after, and the commits with their files.
	Before     string       `json:"before"`
	After      string       `json:"after"`
	Commits    []pushCommit `json:"commits"`
	HeadCommit *pushCommit  `json:"head_commit"`
	PR         *struct {
		Number int64  `json:"number"`
		Title  string `json:"title"`
		State  string `json:"state"`
		Merged bool   `json:"merged"`
		User   struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	} `json:"pull_request"`
	Repo struct {
		Name  string `json:"name"`
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	} `json:"repository"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
}

// Hook applies one Forgejo webhook delivery (event = X-Forgejo-Event). Every handler
// is idempotent: docver records its own actions when it makes them, and the webhook
// for the same action is then a no-op. Deliveries for repos that aren't doc sets are
// ignored.
func (s *Service) Hook(ctx context.Context, event string, body []byte) error {
	var p hookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return badRequest("payload isn't JSON")
	}
	if p.Repo.Owner.Login != s.Cfg.Org {
		return nil
	}
	var id int64
	err := s.DB.QueryRow(ctx, `select id from doc_set where slug = $1`, p.Repo.Name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Forgejo 17 sends full ref names (refs/tags/review/1.1); older ones the short name.
	tag := strings.TrimPrefix(p.Ref, "refs/tags/")
	switch {
	case event == "push" && (p.Ref == "refs/heads/main" || p.Ref == "main"):
		return s.Reindex(ctx, id, p.Repo.Name)
	case event == "push" && strings.HasPrefix(p.Ref, "refs/heads/"):
		s.recordBranchPush(ctx, id, strings.TrimPrefix(p.Ref, "refs/heads/"), p)
	case event == "create" && p.RefType == "tag":
		return s.recordTag(ctx, id, tag, p.SHA, p.Sender.Login, "", false)
	case event == "delete" && p.RefType == "tag" && lifecycleRe.MatchString(tag):
		// Protected tags can only be deleted by an admin; keep the record, say so.
		s.Log.Warn("a lifecycle tag was deleted in Forgejo; its record stays", "set", p.Repo.Name, "tag", tag, "by", p.Sender.Login)
	case p.PR != nil && p.PR.Base.Ref == "main":
		return s.applyPull(ctx, id, p.Action, pullState{
			number: p.PR.Number, title: p.PR.Title, branch: p.PR.Head.Ref, head: p.PR.Head.SHA,
			open: p.PR.State == "open", merged: p.PR.Merged, by: p.PR.User.Login,
		})
	}
	return nil
}

type pushCommit struct {
	Message  string   `json:"message"`
	Added    []string `json:"added"`
	Removed  []string `json:"removed"`
	Modified []string `json:"modified"`
	Author   struct {
		Username string `json:"username"`
	} `json:"author"`
}

// recordBranchPush records a commit event for a push to a branch other than main
// (changes/live-updates.md, 1): main's are recorded at reindex; a change branch has no
// index, so the push's own file lists say what it touched. A deleted branch, or one
// created without commits, records nothing.
func (s *Service) recordBranchPush(ctx context.Context, setID int64, branch string, p hookPayload) {
	if len(p.Commits) == 0 || strings.Trim(p.After, "0") == "" {
		return
	}
	var paths []string
	for _, c := range p.Commits {
		paths = append(paths, c.Added...)
		paths = append(paths, c.Removed...)
		paths = append(paths, c.Modified...)
	}
	last := p.Commits[0]
	if p.HeadCommit != nil {
		last = *p.HeadCommit
	}
	author := last.Author.Username
	if author == "" {
		author = p.Sender.Login
	}
	s.recordCommit(ctx, setID, branch, p.After, paths, author, commitVia(last.Message), false)
}

type pullState struct {
	number       int64
	title        string
	branch, head string
	open, merged bool
	by           string
}

// applyPull keeps a change row in step with its pull request. action is the webhook's
// (opened, synchronized, closed, reopened, edited) or "resync".
func (s *Service) applyPull(ctx context.Context, setID int64, action string, p pullState) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	var state string
	err = tx.QueryRow(ctx, `select state::text from change where doc_set_id = $1 and number = $2 for update`, setID, p.number).Scan(&state)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var rounds int
	if exists {
		if err := tx.QueryRow(ctx, `select count(*) from review_round where doc_set_id = $1 and number = $2`, setID, p.number).Scan(&rounds); err != nil {
			return err
		}
	}
	next := state
	switch {
	case !exists:
		next = "draft"
		if !p.open {
			next = "abandoned"
		}
		if p.merged {
			next = "accepted"
		}
	case p.merged:
		next = "accepted"
	case !p.open:
		if state != "accepted" {
			next = "abandoned"
		}
	case action == "reopened" || (state == "abandoned" && p.open):
		next = "draft"
		if rounds > 0 {
			next = "in_review"
		}
	case action == "synchronized" && state == "approved":
		next = "in_review" // new commits make the approvals stale
	}
	if !exists {
		_, err = tx.Exec(ctx, `insert into change (doc_set_id, number, branch, title, state, head_sha, opened_by)
			values ($1, $2, $3, $4, $5::change_state, $6, $7)`, setID, p.number, p.branch, p.title, next, p.head, p.by)
	} else {
		_, err = tx.Exec(ctx, `update change set branch = $3, title = $4, state = $5::change_state, head_sha = $6
			where doc_set_id = $1 and number = $2`, setID, p.number, p.branch, p.title, next, p.head)
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// recordTag stores a lifecycle tag (others are ignored) and, for review tags, the
// round; then refreshes the set's stage. Recording twice is a no-op, except that docver
// recording its own action (own) replaces what the webhook may have recorded first
// (the bot as actor) with the person it acted for.
func (s *Service) recordTag(ctx context.Context, setID int64, tag, sha, actor, note string, own bool) error {
	if !lifecycleRe.MatchString(tag) || sha == "" {
		return nil
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	onConflict := `do nothing`
	if own {
		onConflict = `do update set actor = excluded.actor, note = excluded.note`
	}
	if _, err := tx.Exec(ctx, `insert into lifecycle_event (doc_set_id, tag, commit_sha, actor, note) values ($1, $2, $3, $4, nullif($5, ''))
		on conflict (doc_set_id, tag) `+onConflict, setID, tag, sha, actor, note); err != nil {
		return err
	}
	if m := reviewRe.FindStringSubmatch(tag); m != nil {
		n, _ := strconv.Atoi(m[1])
		r, _ := strconv.Atoi(m[2])
		if _, err := tx.Exec(ctx, `insert into review_round (doc_set_id, number, round, commit_sha, submitted_by)
			select $1, $2, $3, $4, $5 where exists (select 1 from change where doc_set_id = $1 and number = $2)
			on conflict (doc_set_id, number, round) do update set submitted_by = case when $6 then excluded.submitted_by else review_round.submitted_by end`,
			setID, n, r, sha, actor, own); err != nil {
			return err
		}
	}
	if err := refreshStage(ctx, tx, setID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// refreshStage sets the stage from the newest acceptance or stage tag: accepted/N →
// baseline, pqa/M → pqa, final/M → final, none → drafting.
func refreshStage(ctx context.Context, tx pgx.Tx, setID int64) error {
	_, err := tx.Exec(ctx, `update doc_set set stage = coalesce((
		select case split_part(tag, '/', 1) when 'accepted' then 'baseline' else split_part(tag, '/', 1) end::set_stage
		from lifecycle_event where doc_set_id = $1 and tag !~ '^review/' order by at desc, id desc limit 1), 'drafting')
		where id = $1`, setID)
	return err
}

// Resync rebuilds change, review_round and lifecycle_event from Forgejo for one set
// (slug) or all of them: after a restore, or to catch deliveries lost while docver
// was down. Rows docver made stay; missing ones are added and states follow Forgejo.
func (s *Service) Resync(ctx context.Context, slug string) (int, error) {
	q := `select id, slug from doc_set where $1 = '' or slug = $1 order by id`
	rows, err := s.DB.Query(ctx, q, slug)
	if err != nil {
		return 0, err
	}
	type set struct {
		id   int64
		slug string
	}
	var sets []set
	for rows.Next() {
		var st set
		if err := rows.Scan(&st.id, &st.slug); err != nil {
			rows.Close()
			return 0, err
		}
		sets = append(sets, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if slug != "" && len(sets) == 0 {
		return 0, notFound(fmt.Sprintf("no doc set %q", slug))
	}
	for _, st := range sets {
		pulls, err := s.FJ.Pulls(ctx, s.Cfg.Org, st.slug)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", st.slug, fjErr(err, "repo "+st.slug))
		}
		for _, p := range pulls {
			if p.Base.Ref != "main" {
				continue
			}
			if err := s.applyPull(ctx, st.id, "resync", pullState{
				number: p.Number, title: p.Title, branch: p.Head.Ref, head: p.Head.SHA,
				open: p.State == "open", merged: p.Merged, by: p.User.Login,
			}); err != nil {
				return 0, err
			}
		}
		if err := s.Reindex(ctx, st.id, st.slug); err != nil {
			return 0, err
		}
		tags, err := s.FJ.Tags(ctx, s.Cfg.Org, st.slug)
		if err != nil {
			return 0, err
		}
		for _, t := range tags {
			if err := s.recordTag(ctx, st.id, t.Name, t.Commit.SHA, "resync", "", false); err != nil {
				return 0, err
			}
		}
	}
	return len(sets), nil
}

// ResyncEvery runs Resync for all sets on a timer, so a missed webhook (docver down,
// or a delivery signed with the secret of a previous start) is caught up.
func (s *Service) ResyncEvery(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := s.Resync(ctx, ""); err != nil {
				s.Log.Error("resync", "err", err)
			} else {
				s.Log.Debug("resync", "sets", n)
			}
		}
	}
}
