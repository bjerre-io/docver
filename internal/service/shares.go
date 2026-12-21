package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bjerre-io/docver/internal/auth"
	"github.com/jackc/pgx/v5"
)

// Share is a link to one document for guests to read and comment on.
type Share struct {
	ID        int64      `json:"id"`
	Set       string     `json:"set"`
	Path      string     `json:"path"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	// Token is only in the answer to making the link.
	Token    string `json:"token,omitempty"`
	Comments int    `json:"comments"`
}

// SharedDoc is what a guest sees: the document at main.
type SharedDoc struct {
	SetTitle  string    `json:"set_title"`
	Path      string    `json:"path"`
	Title     string    `json:"title"`
	Content   string    `json:"content"`
	Commit    string    `json:"commit"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Guests may comment this often on one link.
const guestCommentsPerHour = 30

func tokenHash(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func writer(who *auth.Who, what string) error {
	if who == nil || !who.CanWrite {
		return problem(403, "Forbidden", what+" needs the Rauthy group docs-write", "gate", "docs-write")
	}
	return nil
}

// CreateShare makes a link to a document on main, valid for days (1-365, default 30).
func (s *Service) CreateShare(ctx context.Context, who *auth.Who, slug, p string, days int) (*Share, error) {
	if err := writer(who, "sharing"); err != nil {
		return nil, err
	}
	p, err := cleanPath(p)
	if err != nil {
		return nil, err
	}
	if days == 0 {
		days = 30
	}
	if days < 1 || days > 365 {
		return nil, badRequest("days: 1-365")
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	if _, err := s.FJ.File(ctx, s.Cfg.Org, slug, p, "main"); err != nil {
		return nil, fjErr(err, p)
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	sh := &Share{Set: slug, Path: p, CreatedBy: who.Username, Token: tok}
	err = s.DB.QueryRow(ctx, `insert into share (doc_set_id, path, token_hash, created_by, expires_at)
		values ($1, $2, $3, $4, now() + make_interval(days => $5)) returning id, created_at, expires_at`,
		setID, p, tokenHash(tok), who.Username, days).Scan(&sh.ID, &sh.CreatedAt, &sh.ExpiresAt)
	if err != nil {
		return nil, err
	}
	return sh, nil
}

// Shares lists a set's links (of one document, if path is given), newest first,
// without their tokens.
func (s *Service) Shares(ctx context.Context, slug, p string) ([]Share, error) {
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `select sh.id, sh.path, sh.created_by, sh.created_at, sh.expires_at, sh.revoked_at,
			(select count(*) from comment c where c.share_id = sh.id)
		from share sh where sh.doc_set_id = $1 and ($2 = '' or sh.path = $2) order by sh.created_at desc, sh.id desc`, setID, p)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Share{}
	for rows.Next() {
		sh := Share{Set: slug}
		if err := rows.Scan(&sh.ID, &sh.Path, &sh.CreatedBy, &sh.CreatedAt, &sh.ExpiresAt, &sh.RevokedAt, &sh.Comments); err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

// RevokeShare stops a link from working. Its comments stay.
func (s *Service) RevokeShare(ctx context.Context, who *auth.Who, id int64) error {
	if err := writer(who, "revoking a link"); err != nil {
		return err
	}
	tag, err := s.DB.Exec(ctx, `update share set revoked_at = coalesce(revoked_at, now()), revoked_by = coalesce(revoked_by, $2) where id = $1`, id, who.Username)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return problem(404, "Not Found", "no such link")
	}
	return nil
}

type shareRef struct {
	id, setID int64
	slug      string
	path      string
	expires   time.Time
}

// share finds a working link by its token.
func (s *Service) share(ctx context.Context, token string) (*shareRef, error) {
	var r shareRef
	err := s.DB.QueryRow(ctx, `select sh.id, sh.doc_set_id, ds.slug, sh.path, sh.expires_at from share sh join doc_set ds on ds.id = sh.doc_set_id
		where sh.token_hash = $1 and sh.revoked_at is null and sh.expires_at > now()`, tokenHash(token)).Scan(&r.id, &r.setID, &r.slug, &r.path, &r.expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, problem(404, "Not Found", "this link doesn't work: it was revoked, has expired, or is mistyped")
	}
	return &r, err
}

// SharedDoc is the linked document at main.
func (s *Service) SharedDoc(ctx context.Context, token string) (*SharedDoc, error) {
	r, err := s.share(ctx, token)
	if err != nil {
		return nil, err
	}
	b, err := s.FJ.Branch(ctx, s.Cfg.Org, r.slug, "main")
	if err != nil {
		return nil, fjErr(err, "main")
	}
	f, err := s.FJ.File(ctx, s.Cfg.Org, r.slug, r.path, b.Commit.ID)
	if err != nil {
		return nil, fjErr(err, r.path)
	}
	d := &SharedDoc{Path: r.path, Content: f.Content, Commit: b.Commit.ID, ExpiresAt: r.expires}
	if err := s.DB.QueryRow(ctx, `select title from doc_set where id = $1`, r.setID).Scan(&d.SetTitle); err != nil {
		return nil, err
	}
	if err := s.DB.QueryRow(ctx, `select title from doc where doc_set_id = $1 and path = $2`, r.setID, r.path).Scan(&d.Title); errors.Is(err, pgx.ErrNoRows) {
		d.Title = strings.TrimSuffix(r.path[strings.LastIndex(r.path, "/")+1:], ".md")
	} else if err != nil {
		return nil, err
	}
	return d, nil
}

// SharedThreads are the comment threads on the linked document.
func (s *Service) SharedThreads(ctx context.Context, token string) ([]*Thread, error) {
	r, err := s.share(ctx, token)
	if err != nil {
		return nil, err
	}
	return s.Threads(ctx, CommentQuery{Set: r.slug, Path: r.path, Limit: 200})
}

// guestName is the name a guest gives, marked as a guest's by the caller.
func guestName(n string) (string, error) {
	n = strings.Join(strings.Fields(n), " ")
	if n == "" || utf8.RuneCountInString(n) > 60 {
		return "", badRequest("name: 1-60 characters")
	}
	return n, nil
}

func (s *Service) guestGate(ctx context.Context, r *shareRef) error {
	var n int
	if err := s.DB.QueryRow(ctx, `select count(*) from comment where share_id = $1 and created_at > now() - interval '1 hour'`, r.id).Scan(&n); err != nil {
		return err
	}
	if n >= guestCommentsPerHour {
		return problem(429, "Too Many Requests", "this link has had many comments in the last hour: try again later")
	}
	return nil
}

// SharedComment starts a guest's thread on the linked document.
func (s *Service) SharedComment(ctx context.Context, token, name string, in NewThread) (*Thread, error) {
	r, err := s.share(ctx, token)
	if err != nil {
		return nil, err
	}
	if name, err = guestName(name); err != nil {
		return nil, err
	}
	if err := s.guestGate(ctx, r); err != nil {
		return nil, err
	}
	in.Path, in.Line = r.path, nil
	t, err := s.startThread(ctx, r.slug, name, true, "share", in)
	if err != nil {
		return nil, err
	}
	if _, err := s.DB.Exec(ctx, `update comment set share_id = $1 where id = $2`, r.id, t.ID); err != nil {
		return nil, err
	}
	return t, nil
}

// SharedReply is a guest's reply in a thread on the linked document.
func (s *Service) SharedReply(ctx context.Context, token, name string, threadID int64, in NewReply) (*Thread, error) {
	r, err := s.share(ctx, token)
	if err != nil {
		return nil, err
	}
	if name, err = guestName(name); err != nil {
		return nil, err
	}
	var ok bool
	if err := s.DB.QueryRow(ctx, `select exists (select 1 from comment where id = $1 and thread_id is null and doc_set_id = $2 and path = $3)`,
		threadID, r.setID, r.path).Scan(&ok); err != nil {
		return nil, err
	}
	if !ok {
		return nil, problem(404, "Not Found", "no such thread on this document")
	}
	if err := s.guestGate(ctx, r); err != nil {
		return nil, err
	}
	t, err := s.reply(ctx, threadID, name, true, "share", in)
	if err != nil {
		return nil, err
	}
	if _, err := s.DB.Exec(ctx, `update comment set share_id = $1 where thread_id = $2 and share_id is null and author = $3 and guest
		and id = (select max(id) from comment where thread_id = $2)`, r.id, threadID, name); err != nil {
		return nil, err
	}
	return t, nil
}
