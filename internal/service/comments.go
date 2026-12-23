package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bjerre-io/docver/internal/auth"
	"github.com/jackc/pgx/v5"
)

// Comments on documents. A thread starts with a comment anchored to quoted text in a
// document (see migration 00005); replies hang off it; the thread is open or resolved.
// Anyone who can read the library can comment.

type Comment struct {
	ID        int64     `json:"id"`
	Author    string    `json:"author"`
	Guest     bool      `json:"guest,omitempty"`
	Via       string    `json:"via"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

type Thread struct {
	Comment
	Set        string     `json:"set"`
	Path       string     `json:"path"`
	Quote      string     `json:"quote"`
	Prefix     string     `json:"prefix"`
	Suffix     string     `json:"suffix"`
	Line       *int       `json:"line,omitempty"`
	Commit     string     `json:"commit"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	ResolvedBy string     `json:"resolved_by,omitempty"`
	Replies    []Comment  `json:"replies"`
	DocTitle   string     `json:"doc_title,omitempty"` // for lists across documents
}

type NewThread struct {
	Path   string `json:"path"`
	Quote  string `json:"quote"`
	Prefix string `json:"prefix"`
	Suffix string `json:"suffix"`
	Line   *int   `json:"line,omitempty"`
	Commit string `json:"commit"`
	Body   string `json:"body"`
}

type NewReply struct {
	Body string `json:"body"`
}

// commenter is who a comment is from: the signed-in reader.
func commenter(who *auth.Who) (string, string, error) {
	if who == nil || !who.CanRead || who.Username == "" {
		return "", "", problem(403, "Forbidden", "commenting needs the Rauthy group docs", "gate", "docs")
	}
	via := who.Via
	if via == "" {
		via = "web"
	}
	return who.Username, via, nil
}

func cleanBody(b string) (string, error) {
	b = strings.TrimSpace(b)
	if b == "" || len(b) > 10000 {
		return "", badRequest("body: 1-10000 characters")
	}
	return b, nil
}

// StartThread comments on a document: on the quoted text, or on the whole document
// when quote is empty.
func (s *Service) StartThread(ctx context.Context, who *auth.Who, slug string, in NewThread) (*Thread, error) {
	author, via, err := commenter(who)
	if err != nil {
		return nil, err
	}
	return s.startThread(ctx, slug, author, false, via, in)
}

func (s *Service) startThread(ctx context.Context, slug, author string, guest bool, via string, in NewThread) (*Thread, error) {
	body, err := cleanBody(in.Body)
	if err != nil {
		return nil, err
	}
	p, err := cleanPath(in.Path)
	if err != nil {
		return nil, err
	}
	in.Quote = strings.TrimSpace(in.Quote)
	if len(in.Quote) > 2000 {
		return nil, badRequest("quote: up to 2000 characters")
	}
	clip := func(x string, tail bool) string {
		r := []rune(x)
		if len(r) <= 64 {
			return x
		}
		if tail {
			return string(r[len(r)-64:])
		}
		return string(r[:64])
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	var id int64
	err = s.DB.QueryRow(ctx, `insert into comment (doc_set_id, path, author, guest, via, body, quote, prefix, suffix, line, commit_sha)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) returning id`,
		setID, p, author, guest, via, body, in.Quote, clip(in.Prefix, true), clip(in.Suffix, false), in.Line, in.Commit).Scan(&id)
	if err != nil {
		return nil, err
	}
	s.recordCommentEvent(ctx, id, author, via)
	return s.thread(ctx, id)
}

// Reply adds a comment to a thread (and reopens it if it was resolved).
func (s *Service) Reply(ctx context.Context, who *auth.Who, threadID int64, in NewReply) (*Thread, error) {
	author, via, err := commenter(who)
	if err != nil {
		return nil, err
	}
	return s.reply(ctx, threadID, author, false, via, in)
}

func (s *Service) reply(ctx context.Context, threadID int64, author string, guest bool, via string, in NewReply) (*Thread, error) {
	body, err := cleanBody(in.Body)
	if err != nil {
		return nil, err
	}
	tag, err := s.DB.Exec(ctx, `insert into comment (doc_set_id, path, thread_id, author, guest, via, body)
		select doc_set_id, path, id, $2, $3, $4, $5 from comment where id = $1 and thread_id is null`,
		threadID, author, guest, via, body)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, notFound(fmt.Sprintf("no comment thread %d", threadID))
	}
	if _, err := s.DB.Exec(ctx, `update comment set resolved_at = null, resolved_by = null where id = $1`, threadID); err != nil {
		return nil, err
	}
	s.recordCommentEvent(ctx, threadID, author, via)
	return s.thread(ctx, threadID)
}

// Resolve closes a thread (resolved = false reopens it). Writers resolve; the thread's
// author may resolve their own.
func (s *Service) Resolve(ctx context.Context, who *auth.Who, threadID int64, resolved bool) (*Thread, error) {
	author, via, err := commenter(who)
	if err != nil {
		return nil, err
	}
	t, err := s.thread(ctx, threadID)
	if err != nil {
		return nil, err
	}
	if !who.CanWrite && !(t.Author == author && !t.Guest) {
		return nil, problem(403, "Forbidden", "resolving someone else's comment needs docs-write", "gate", "docs-write")
	}
	if resolved {
		_, err = s.DB.Exec(ctx, `update comment set resolved_at = now(), resolved_by = $2 where id = $1 and resolved_at is null`, threadID, author)
	} else {
		_, err = s.DB.Exec(ctx, `update comment set resolved_at = null, resolved_by = null where id = $1`, threadID)
	}
	if err != nil {
		return nil, err
	}
	s.recordCommentEvent(ctx, threadID, author, via)
	return s.thread(ctx, threadID)
}

const threadColumns = `c.id, c.author, c.guest, c.via, c.body, c.created_at, s.slug, c.path, c.quote, c.prefix, c.suffix, c.line,
	c.commit_sha, c.resolved_at, coalesce(c.resolved_by, ''), coalesce(d.title, '')`

const threadFrom = ` from comment c join doc_set s on s.id = c.doc_set_id left join doc d on d.doc_set_id = c.doc_set_id and d.path = c.path`

func scanThread(row pgx.Row) (*Thread, error) {
	var t Thread
	err := row.Scan(&t.ID, &t.Author, &t.Guest, &t.Via, &t.Body, &t.CreatedAt, &t.Set, &t.Path, &t.Quote, &t.Prefix, &t.Suffix, &t.Line,
		&t.Commit, &t.ResolvedAt, &t.ResolvedBy, &t.DocTitle)
	t.Replies = []Comment{}
	return &t, err
}

func (s *Service) thread(ctx context.Context, id int64) (*Thread, error) {
	t, err := scanThread(s.DB.QueryRow(ctx, `select `+threadColumns+threadFrom+` where c.id = $1 and c.thread_id is null`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Sprintf("no comment thread %d", id))
	}
	if err != nil {
		return nil, err
	}
	return t, s.fillReplies(ctx, []*Thread{t})
}

func (s *Service) fillReplies(ctx context.Context, ts []*Thread) error {
	if len(ts) == 0 {
		return nil
	}
	ids := make([]int64, len(ts))
	byID := map[int64]*Thread{}
	for i, t := range ts {
		ids[i], byID[t.ID] = t.ID, t
	}
	rows, err := s.DB.Query(ctx, `select thread_id, id, author, guest, via, body, created_at from comment
		where thread_id = any($1) order by created_at, id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var tid int64
		var c Comment
		if err := rows.Scan(&tid, &c.ID, &c.Author, &c.Guest, &c.Via, &c.Body, &c.CreatedAt); err != nil {
			return err
		}
		byID[tid].Replies = append(byID[tid].Replies, c)
	}
	return rows.Err()
}

// CommentQuery selects threads: of one document, of a set, or across the library.
type CommentQuery struct {
	Set   string
	Path  string
	Open  bool // only unresolved threads
	Limit int
}

// Threads lists comment threads with their replies, newest first.
func (s *Service) Threads(ctx context.Context, q CommentQuery) ([]*Thread, error) {
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 200
	}
	rows, err := s.DB.Query(ctx, `select `+threadColumns+threadFrom+`
		where c.thread_id is null and ($1 = '' or s.slug = $1) and ($2 = '' or c.path = $2) and (not $3 or c.resolved_at is null)
		order by c.created_at desc, c.id desc limit $4`, q.Set, q.Path, q.Open, q.Limit)
	if err != nil {
		return nil, err
	}
	var out []*Thread
	for rows.Next() {
		t, err := scanThread(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if out == nil {
		out = []*Thread{}
	}
	return out, s.fillReplies(ctx, out)
}
