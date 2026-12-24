// Package auth checks Rauthy access tokens again behind the api-auth Worker, with the
// same rules (app_deploy docs/api-design.md): signature against Rauthy's JWKS, issuer,
// expiry (60 s leeway), typ Bearer, the expected aud (the MCP URL per RFC 8707, or the
// web client id for the JSON API), and the groups. Fails closed: a token that doesn't
// pass every check gets nothing.
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
)

const Leeway = 60 * time.Second

// WhoKey is the key of the caller in an MCP request's TokenInfo.Extra.
const WhoKey = "who"

type Config struct {
	Issuer       string   // https://auth.bjerre.io/auth/v1/
	JWKSURL      string   // https://auth.bjerre.io/auth/v1/oidc/certs
	Audience     string   // https://api.bjerre.io/mcp/docs (MCP) or docver-web (JSON API)
	ReadGroups   []string // docs: read
	WriteGroups  []string // docs-write: branches, commits, changes, comments
	AcceptGroups []string // docs-accept: approve, accept, stage tags
	// Via names the way in for commit trailers and the accept gate: "web" or "mcp".
	Via string
}

type Claims struct {
	jwt.RegisteredClaims
	Typ    string   `json:"typ"`
	Azp    string   `json:"azp"`
	Email  string   `json:"email"`
	Groups []string `json:"groups"`
}

// Who is the verified caller.
type Who struct {
	Subject string
	Email   string
	// Username is the Forgejo username: the email's local part, as Forgejo's
	// oauth2_client USERNAME = email makes it at first sign-in. The service checks it
	// against the Forgejo account's email before acting as that user.
	Username  string
	Client    string
	Via       string // web or mcp
	CanRead   bool
	CanWrite  bool
	CanAccept bool
}

type whoKey struct{}

// FromContext returns the caller of a JSON API request.
func FromContext(ctx context.Context) *Who {
	w, _ := ctx.Value(whoKey{}).(*Who)
	return w
}

// WithWho is for tests and internal callers.
func WithWho(ctx context.Context, w *Who) context.Context {
	return context.WithValue(ctx, whoKey{}, w)
}

type Verifier struct {
	cfg  Config
	keys jwt.Keyfunc
}

// New fetches Rauthy's keys in the background and refreshes them (on an unknown kid
// too, rate-limited). keys is for tests; nil means the remote JWKS.
func New(ctx context.Context, cfg Config, keys jwt.Keyfunc) (*Verifier, error) {
	if keys == nil {
		kf, err := keyfunc.NewDefaultCtx(ctx, []string{cfg.JWKSURL})
		if err != nil {
			return nil, fmt.Errorf("JWKS: %w", err)
		}
		keys = kf.Keyfunc
	}
	return &Verifier{cfg: cfg, keys: keys}, nil
}

// Parse returns the token's claims if it passes every check but the group.
func (v *Verifier) Parse(token string) (*Claims, error) {
	var c Claims
	_, err := jwt.ParseWithClaims(token, &c, v.keys,
		jwt.WithIssuer(v.cfg.Issuer),
		jwt.WithAudience(v.cfg.Audience),
		jwt.WithLeeway(Leeway),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithValidMethods([]string{"RS256", "RS384", "RS512", "ES256", "ES384", "EdDSA"}),
	)
	if err != nil {
		return nil, err
	}
	if c.Typ != "Bearer" {
		return nil, errors.New("not an access token")
	}
	if c.Subject == "" {
		// Client-credentials tokens have no user; this server serves people only.
		return nil, errors.New("not a user token")
	}
	return &c, nil
}

func anyOf(have, want []string) bool {
	return slices.ContainsFunc(have, func(g string) bool { return slices.Contains(want, g) })
}

// Username is the Forgejo username for an email (its local part, lower case), or ""
// if the email can't be one.
func Username(email string) string {
	local, _, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok || local == "" {
		return ""
	}
	for _, r := range local {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return ""
		}
	}
	return local
}

func (v *Verifier) who(c *Claims) *Who {
	w := &Who{
		Subject:   c.Subject,
		Email:     c.Email,
		Username:  Username(c.Email),
		Client:    c.Azp,
		Via:       v.cfg.Via,
		CanAccept: anyOf(c.Groups, v.cfg.AcceptGroups),
	}
	w.CanWrite = w.CanAccept || anyOf(c.Groups, v.cfg.WriteGroups)
	w.CanRead = w.CanWrite || anyOf(c.Groups, v.cfg.ReadGroups)
	return w
}

// Middleware is for MCP: 401 with resource_metadata (the SDK's) for a missing or
// invalid token, 403 for a valid token outside the read groups. Tools get the caller
// from req.Extra.TokenInfo.Extra[WhoKey].
func (v *Verifier) Middleware(resourceMetadataURL string) func(http.Handler) http.Handler {
	verify := func(ctx context.Context, token string, _ *http.Request) (*mcpauth.TokenInfo, error) {
		c, err := v.Parse(token)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", mcpauth.ErrInvalidToken, err)
		}
		return &mcpauth.TokenInfo{
			UserID:     c.Subject,
			Expiration: c.ExpiresAt.Time,
			Extra:      map[string]any{WhoKey: v.who(c)},
		}, nil
	}
	bearer := mcpauth.RequireBearerToken(verify, &mcpauth.RequireBearerTokenOptions{
		ResourceMetadataURL: resourceMetadataURL,
		ClockSkew:           Leeway,
	})
	return func(next http.Handler) http.Handler {
		return bearer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			who := mcpauth.TokenInfoFromContext(r.Context()).Extra[WhoKey].(*Who)
			if !who.CanRead {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer error="insufficient_scope", resource_metadata=%q`, resourceMetadataURL))
				http.Error(w, "not allowed", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithWho(r.Context(), who)))
		}))
	}
}

// JSONMiddleware is for the plain JSON API (no MCP discovery): 401 with a bare Bearer
// challenge for a missing or invalid token, 403 outside the read groups. Handlers get
// the caller from FromContext.
func (v *Verifier) JSONMiddleware(next http.Handler) http.Handler {
	fail := func(w http.ResponseWriter, status int, title, detail string) {
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		fmt.Fprintf(w, "{\"title\":%q,\"status\":%d,\"detail\":%q}\n", title, status, detail)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			fail(w, http.StatusUnauthorized, "Unauthorized", "missing bearer token")
			return
		}
		c, err := v.Parse(tok)
		if err != nil {
			fail(w, http.StatusUnauthorized, "Unauthorized", "token rejected")
			return
		}
		who := v.who(c)
		if !who.CanRead {
			fail(w, http.StatusForbidden, "Forbidden", "not in a docs group")
			return
		}
		next.ServeHTTP(w, r.WithContext(WithWho(r.Context(), who)))
	})
}

// WhoFor checks a Rauthy access token like JSONMiddleware does, for handlers that also
// take other credentials (the sessions API takes personal tokens too).
func (v *Verifier) WhoFor(token string) (*Who, error) {
	c, err := v.Parse(token)
	if err != nil {
		return nil, err
	}
	return v.who(c), nil
}
