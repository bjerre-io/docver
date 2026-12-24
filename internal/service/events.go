package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bjerre-io/docver/internal/auth"
)

// Set events (changes/live-updates.md, 1. Events in docver): one row each time docver
// learns of a change to a set, written where it already learns of it (reindex and the
// push webhook for commits, the bead poll, its own comment and draft tables). Open
// pages ask for the events since their cursor (2. The change signal) instead of
// reloading everything.

// SetEvent is one row of set_event, as GET /v1/sets/{set}/events returns it.
type SetEvent struct {
	ID       int64     `json:"id"`
	Kind     string    `json:"kind"` // commit, beads, comments, drafts
	Branch   string    `json:"branch"`
	Head     string    `json:"head"`
	Paths    []string  `json:"paths"`
	Author   string    `json:"author"`
	Via      string    `json:"via"`
	Database string    `json:"database"`
	At       time.Time `json:"at"`
}

// EventList is the answer to "what changed since after?". Reset says the page fell too
// far behind (more than eventsMax events, or past what is kept): it reloads its data
// and carries on from Cursor.
type EventList struct {
	Cursor int64      `json:"cursor"`
	Events []SetEvent `json:"events"` // always a list; empty on reset
	Reset  bool       `json:"reset,omitempty"`
}

const (
	eventsMax  = 200            // more than this since the cursor: reset
	eventsKept = 24 * time.Hour // rows older are deleted by Housekeep
	// draftEventGap: a draft is saved every few seconds while someone types; its
	// event says only "someone is editing this file", so one per person and file in
	// this gap is enough. Creating, committing and discarding a draft always write one.
	draftEventGap = 10 * time.Second
)

// Events lists a set's events after the cursor, oldest first. after < 0 means no
// cursor: the page starts from now (cursor only, no events).
//
// The cursor is the newest event id of any set, not of this one: ids are global, and a
// quiet set's cursor then keeps up with what is kept, so it only resets when the page
// itself fell behind. A cursor is past what is kept when it is below the oldest row
// left (minus one: no gap); a cursor above the newest row (the table emptied, or a
// restore) resets too.
func (s *Service) Events(ctx context.Context, slug string, after int64) (*EventList, error) {
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	var floor, top int64
	if err := s.DB.QueryRow(ctx, `select coalesce(min(id), 0), coalesce(max(id), 0) from set_event`).Scan(&floor, &top); err != nil {
		return nil, err
	}
	out := &EventList{Cursor: top, Events: []SetEvent{}}
	if after < 0 {
		return out, nil
	}
	if after > top || (floor > 0 && after < floor-1) {
		out.Reset = true
		return out, nil // events stays empty
	}
	rows, err := s.DB.Query(ctx, `select id, kind, branch, head, paths, author, via, database, at from set_event
		where doc_set_id = $1 and id > $2 and id <= $3 order by id limit $4`, setID, after, top, eventsMax+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e SetEvent
		if err := rows.Scan(&e.ID, &e.Kind, &e.Branch, &e.Head, &e.Paths, &e.Author, &e.Via, &e.Database, &e.At); err != nil {
			return nil, err
		}
		out.Events = append(out.Events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out.Events) > eventsMax {
		return &EventList{Cursor: top, Events: []SetEvent{}, Reset: true}, nil
	}
	return out, nil
}

// recordCommit writes a commit event once per (set, branch, head). The webhook and
// reindex record what they see (own = false: the first one stays); docver recording
// a commit it made (own) names the person and the way in, over what was seen first,
// and keeps the paths already found.
func (s *Service) recordCommit(ctx context.Context, setID int64, branch, head string, paths []string, author, via string, own bool) {
	if head == "" {
		return
	}
	if paths == nil {
		paths = []string{}
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	onConflict := `do nothing`
	if own {
		onConflict = `do update set author = excluded.author, via = excluded.via,
			paths = case when cardinality(set_event.paths) = 0 then excluded.paths else set_event.paths end`
	}
	if _, err := s.DB.Exec(ctx, `insert into set_event (doc_set_id, kind, branch, head, paths, author, via) values ($1, 'commit', $2, $3, $4, $5, $6)
		on conflict (doc_set_id, branch, head) where kind = 'commit' `+onConflict, setID, branch, head, paths, author, via); err != nil {
		s.Log.Warn("set event", "kind", "commit", "err", err)
	}
}

// recordPush records a commit event for main as reindex sees it: every file that
// differs between the indexed head and the new one, and the author and way in from
// the head commit (docver commits to main as the bot with the person as author; an
// MCP write carries docver's trailer). A commit docver made itself was recorded with
// its person already, and this changes nothing.
func (s *Service) recordPush(ctx context.Context, setID int64, slug, branch, from, head string, tree map[string]string) {
	old, err := blobs(ctx, s.FJ, s.Cfg.Org, slug, from)
	if err != nil {
		s.Log.Warn("set event", "kind", "commit", "set", slug, "err", err)
		old = map[string]string{}
	}
	var paths []string
	for p, b := range tree {
		if old[p] != b {
			paths = append(paths, p)
		}
	}
	for p := range old {
		if _, ok := tree[p]; !ok {
			paths = append(paths, p)
		}
	}
	author, via := "", "git"
	if cs, err := s.FJ.Commits(ctx, s.Cfg.Org, slug, head, "", 1); err == nil && len(cs) > 0 {
		author, via = cs[0].Login, commitVia(cs[0].Message)
		if author == "" {
			author = cs[0].Author.Name
		}
	}
	s.recordCommit(ctx, setID, branch, head, paths, author, via, false)
}

// commitVia is the way in a commit's message names: docver's trailer for MCP writes
// (trailer), else a push not through docver.
func commitVia(message string) string {
	for _, l := range strings.Split(message, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "Via: mcp") {
			return "mcp"
		}
	}
	return "git"
}

// viaOf is the way in of a request: web or mcp.
func viaOf(who *auth.Who) string {
	if who == nil || who.Via == "" {
		return "web"
	}
	return who.Via
}

// recordCommentEvent writes a comments event for a thread (by its id), opened,
// replied to or resolved.
func (s *Service) recordCommentEvent(ctx context.Context, threadID int64, author, via string) {
	if _, err := s.DB.Exec(ctx, `insert into set_event (doc_set_id, kind, paths, author, via)
		select doc_set_id, 'comments', array[path], $2, $3 from comment where id = $1`, threadID, author, via); err != nil {
		s.Log.Warn("set event", "kind", "comments", "err", err)
	}
}

// recordDraftEvent writes a drafts event: who and which files, never the content.
// A save (throttle) is skipped when the same person's same file had one within
// draftEventGap.
func (s *Service) recordDraftEvent(ctx context.Context, setID int64, branch string, paths []string, user, via string, throttle bool) {
	if len(paths) == 0 {
		return
	}
	q := `insert into set_event (doc_set_id, kind, branch, paths, author, via) select $1, 'drafts', $2, $3, $4, $5`
	if throttle {
		q += ` where not exists (select 1 from set_event where doc_set_id = $1 and kind = 'drafts' and branch = $2 and author = $4
			and paths = $3 and at > now() - $6::interval)`
	}
	args := []any{setID, branch, paths, user, via}
	if throttle {
		args = append(args, seconds(draftEventGap))
	}
	if _, err := s.DB.Exec(ctx, q, args...); err != nil {
		s.Log.Warn("set event", "kind", "drafts", "err", err)
	}
}

// recordBeadsEvent writes a beads event for every set whose docver.yaml names the
// database, after it moved and was reread.
func (s *Service) recordBeadsEvent(ctx context.Context, database, head string) {
	if _, err := s.DB.Exec(ctx, `insert into set_event (doc_set_id, kind, head, database)
		select id, 'beads', $2, $1 from doc_set where exists (select 1 from jsonb_array_elements(beads) b where b->>'database' = $1)`,
		database, head); err != nil {
		s.Log.Warn("set event", "kind", "beads", "err", err)
	}
}

// seconds is d as a Postgres interval.
func seconds(d time.Duration) string { return fmt.Sprintf("%d seconds", int(d.Seconds())) }

// Housekeep deletes events older than eventsKept.
func (s *Service) Housekeep(ctx context.Context) (int64, error) {
	tag, err := s.DB.Exec(ctx, `delete from set_event where at < now() - $1::interval`, seconds(eventsKept))
	if err != nil {
		return 0, err
	}
	if err := s.housekeepSessions(ctx); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// HousekeepEvery runs Housekeep at once and then on a timer (hourly in serve).
func (s *Service) HousekeepEvery(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if n, err := s.Housekeep(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("housekeeping", "err", err)
		} else if n > 0 {
			s.Log.Debug("housekeeping", "events deleted", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
