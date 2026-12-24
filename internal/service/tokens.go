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

	"github.com/bjerre-io/docver/internal/auth"
	"github.com/jackc/pgx/v5"
)

// Personal API tokens (changes/agent-runs.md, 4. Transcripts): for clients that can't
// sign in with Rauthy, such as the plugin's SessionEnd hook. Made by a signed-in user
// in the web app and shown once; docver keeps only the SHA-256. A token acts as its
// owner for its scopes only: "sessions" uploads and reads the owner's own sessions.

const tokenPrefix = "dvp_"

type APIToken struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	Token      string     `json:"token,omitempty"` // only in the answer that made it
}

// IsPersonalToken says whether a bearer token is one of docver's own.
func IsPersonalToken(tok string) bool { return strings.HasPrefix(tok, tokenPrefix) }

func apiTokenHash(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

func signedIn(who *auth.Who) error {
	if who == nil || who.Email == "" || who.Via == "token" {
		return problem(403, "Forbidden", "personal tokens are managed signed in to the web app", "gate", "sign-in")
	}
	if !who.CanRead {
		return problem(403, "Forbidden", "needs the Rauthy group docs", "gate", "docs")
	}
	return nil
}

// CreateToken makes a personal token for the signed-in user.
func (s *Service) CreateToken(ctx context.Context, who *auth.Who, name string) (*APIToken, error) {
	if err := signedIn(who); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 80 {
		return nil, problem(400, "Bad request", "a token needs a name of at most 80 characters (e.g. the laptop it lives on)")
	}
	var n int
	if err := s.DB.QueryRow(ctx, `select count(*) from api_token where actor = $1 and revoked_at is null`, who.Email).Scan(&n); err != nil {
		return nil, err
	}
	if n >= 20 {
		return nil, problem(409, "Conflict", "20 tokens are in use: revoke one first")
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	t := &APIToken{Name: name, Token: tokenPrefix + base64.RawURLEncoding.EncodeToString(b)}
	err := s.DB.QueryRow(ctx, `insert into api_token (actor, name, hash) values ($1, $2, $3) returning id, scopes, created_at`,
		who.Email, name, apiTokenHash(t.Token)).Scan(&t.ID, &t.Scopes, &t.CreatedAt)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// Tokens lists the signed-in user's tokens, newest first (never their values).
func (s *Service) Tokens(ctx context.Context, who *auth.Who) ([]APIToken, error) {
	if err := signedIn(who); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `select id, name, scopes, created_at, last_used_at, revoked_at from api_token
		where actor = $1 order by revoked_at is not null, created_at desc limit 100`, who.Email)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (APIToken, error) {
		var t APIToken
		err := r.Scan(&t.ID, &t.Name, &t.Scopes, &t.CreatedAt, &t.LastUsedAt, &t.RevokedAt)
		return t, err
	})
}

// RevokeToken ends one of the signed-in user's tokens at once.
func (s *Service) RevokeToken(ctx context.Context, who *auth.Who, id int64) error {
	if err := signedIn(who); err != nil {
		return err
	}
	tag, err := s.DB.Exec(ctx, `update api_token set revoked_at = coalesce(revoked_at, now()) where id = $1 and actor = $2`, id, who.Email)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return problem(404, "Not found", "no such token")
	}
	return nil
}

var errBadToken = errors.New("token rejected")

// TokenWho is the caller a personal token stands for: its owner, via "token", allowed
// only the token's scopes (no docs groups, so no other API works with it).
func (s *Service) TokenWho(ctx context.Context, tok, scope string) (*auth.Who, error) {
	if !IsPersonalToken(tok) {
		return nil, errBadToken
	}
	var actor string
	var scopes []string
	err := s.DB.QueryRow(ctx, `update api_token set last_used_at = now()
		where hash = $1 and revoked_at is null returning actor, scopes`, apiTokenHash(tok)).Scan(&actor, &scopes)
	if err != nil {
		return nil, errBadToken
	}
	for _, sc := range scopes {
		if sc == scope {
			return &auth.Who{Email: actor, Username: strings.SplitN(actor, "@", 2)[0], Via: "token"}, nil
		}
	}
	return nil, errBadToken
}
