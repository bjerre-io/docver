// docver: lifecycle and external IDs for design doc sets kept in Forgejo
// (SilverBullet project/design_doc_versioning/app). One binary, three roles:
//
//	docver               serve: JSON API and MCP on LISTEN, Forgejo's webhooks on HOOK_LISTEN
//	docver resync [set]  rebuild changes and lifecycle tags from Forgejo (after a restore)
//	docver version
//
// Configuration from the environment:
//
//	LISTEN              127.0.0.1:8106  (behind cloudflared and the api-auth Worker)
//	HOOK_LISTEN         127.0.0.1:8107  (Forgejo only)
//	HOOK_URL            http://127.0.0.1:8107/hook (what Forgejo calls)
//	DATABASE_URL        host=10.42.0.3 dbname=docs user=docs (password: PGPASSWORD)
//	PUBLIC_URL          https://api.bjerre.io/mcp/docs (the MCP resource and its token audience)
//	API_PREFIX          /docver/api
//	API_AUDIENCE        docver-web (the Rauthy client whose tokens the JSON API takes)
//	ISSUER              https://auth.bjerre.io/auth/v1/
//	JWKS_URL            https://auth.bjerre.io/auth/v1/oidc/certs
//	READ_GROUPS         docs
//	WRITE_GROUPS        docs-write
//	ACCEPT_GROUPS       docs-accept
//	FORGEJO_URL         http://127.0.0.1:3010
//	FORGEJO_PUBLIC_URL  https://git.bjerre.io
//	FORGEJO_TOKEN_FILE  the bot's token (default $CREDENTIALS_DIRECTORY/forgejo-token)
//	FORGEJO_ORG         design
//	FORGEJO_BOT         docver
//	ASSET_BASE_URL      https://design.bjerre.io/a/ (where the web app serves images)
//	R2_ENDPOINT         https://<account>.r2.cloudflarestorage.com (unset: no image uploads)
//	R2_BUCKET           docver-assets
//	R2_ACCESS_KEY_ID, R2_SECRET_ACCESS_KEY  a key limited to that bucket
//	R2_TRANSCRIPTS_BUCKET  docver-transcripts (agent sessions' transcripts; private, a
//	                    one-year lifecycle rule; unset: sessions are kept as indexes only)
//	R2_TRANSCRIPTS_ACCESS_KEY_ID, R2_TRANSCRIPTS_SECRET_ACCESS_KEY  default: R2_ACCESS_KEY_ID's
//	BEADS_DATABASES     docver,docver_web (Dolt databases to read beads from, besides those the sets'
//	                    docver.yaml name; beads are off when neither it nor BEADS_DOLT_HOST is set)
//	BEADS_DOLT_HOST     db-1.fleet.internal, BEADS_DOLT_PORT 3307, BEADS_DOLT_USER docver
//	BEADS_DOLT_PASSWORD_FILE  default $CREDENTIALS_DIRECTORY/dolt-password
//	BEADS_DIR           /var/lib/docver/beads (bd workspaces), BD the bd binary
package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bjerre-io/docver/internal/api"
	"github.com/bjerre-io/docver/internal/assets"
	"github.com/bjerre-io/docver/internal/auth"
	"github.com/bjerre-io/docver/internal/beads"
	"github.com/bjerre-io/docver/internal/forgejo"
	"github.com/bjerre-io/docver/internal/service"
	"github.com/bjerre-io/docver/internal/store"
	"github.com/bjerre-io/docver/internal/tools"
	"github.com/golang-jwt/jwt/v5"
	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

var version = "dev"

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func list(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	var err error
	switch {
	case len(os.Args) > 1 && os.Args[1] == "version":
		fmt.Println(version)
		return
	case len(os.Args) > 1 && os.Args[1] == "resync":
		slug := ""
		if len(os.Args) > 2 {
			slug = os.Args[2]
		}
		err = resync(log, slug)
	case len(os.Args) > 1:
		err = fmt.Errorf("unknown command %q (serve, resync [set], version)", os.Args[1])
	default:
		err = serve(log)
	}
	if err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func tokenFile() string {
	if f := os.Getenv("FORGEJO_TOKEN_FILE"); f != "" {
		return f
	}
	if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" {
		return filepath.Join(d, "forgejo-token")
	}
	return ""
}

func open(ctx context.Context, log *slog.Logger) (*service.Service, func(), error) {
	f := tokenFile()
	if f == "" {
		return nil, nil, errors.New("set FORGEJO_TOKEN_FILE (or run with a forgejo-token credential)")
	}
	tok, err := os.ReadFile(f)
	if err != nil {
		return nil, nil, fmt.Errorf("forgejo token: %w", err)
	}
	db, err := store.Open(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return nil, nil, err
	}
	fj := forgejo.New(env("FORGEJO_URL", "http://127.0.0.1:3010"), strings.TrimSpace(string(tok)))
	s := service.New(db, fj, log, service.Config{
		Org:           env("FORGEJO_ORG", "design"),
		Bot:           env("FORGEJO_BOT", "docver"),
		PublicForgejo: env("FORGEJO_PUBLIC_URL", "https://git.bjerre.io"),
		HookURL:       env("HOOK_URL", "http://127.0.0.1:8107/hook"),
		AssetBase:     env("ASSET_BASE_URL", "https://design.bjerre.io/a/"),
		WebBase:       env("WEB_BASE_URL", "https://design.bjerre.io"),
		Version:       version,
	})
	if ep := os.Getenv("R2_ENDPOINT"); ep != "" {
		st, err := assets.NewS3(ep, env("R2_BUCKET", "docver-assets"), os.Getenv("R2_ACCESS_KEY_ID"), os.Getenv("R2_SECRET_ACCESS_KEY"))
		if err != nil {
			db.Close()
			return nil, nil, fmt.Errorf("R2: %w", err)
		}
		s.Assets = st
		if b := os.Getenv("R2_TRANSCRIPTS_BUCKET"); b != "" {
			tr, err := assets.NewS3(ep, b, env("R2_TRANSCRIPTS_ACCESS_KEY_ID", os.Getenv("R2_ACCESS_KEY_ID")),
				env("R2_TRANSCRIPTS_SECRET_ACCESS_KEY", os.Getenv("R2_SECRET_ACCESS_KEY")))
			if err != nil {
				db.Close()
				return nil, nil, fmt.Errorf("R2 transcripts: %w", err)
			}
			s.Transcripts = tr
		} else {
			log.Info("R2_TRANSCRIPTS_BUCKET isn't set: agent sessions are kept as indexes only")
		}
	} else {
		log.Info("R2_ENDPOINT isn't set: image uploads are off")
	}
	if dbs := os.Getenv("BEADS_DATABASES"); dbs != "" || os.Getenv("BEADS_DOLT_HOST") != "" {
		bc, err := openBeads(dbs)
		if err != nil {
			db.Close()
			return nil, nil, fmt.Errorf("beads: %w", err)
		}
		s.Beads = bc
	} else {
		log.Info("neither BEADS_DATABASES nor BEADS_DOLT_HOST is set: beads are off")
	}
	return s, db.Close, nil
}

// openBeads reads beads from the Dolt server: BEADS_DOLT_HOST, BEADS_DOLT_PORT,
// BEADS_DOLT_USER, and the password from BEADS_DOLT_PASSWORD_FILE or the
// dolt-password credential.
func openBeads(dbs string) (*beads.Client, error) {
	pf := os.Getenv("BEADS_DOLT_PASSWORD_FILE")
	if pf == "" {
		if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" {
			pf = filepath.Join(d, "dolt-password")
		}
	}
	if pf == "" {
		return nil, errors.New("set BEADS_DOLT_PASSWORD_FILE (or run with a dolt-password credential)")
	}
	pw, err := os.ReadFile(pf)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(env("BEADS_DOLT_PORT", "3307"))
	if err != nil {
		return nil, fmt.Errorf("BEADS_DOLT_PORT: %w", err)
	}
	var list []string
	for _, d := range strings.Split(dbs, ",") {
		if d = strings.TrimSpace(d); d != "" {
			list = append(list, d)
		}
	}
	return beads.New(beads.Config{
		Bin:       env("BD", "bd"),
		Dir:       env("BEADS_DIR", "/var/lib/docver/beads"),
		Host:      env("BEADS_DOLT_HOST", "db-1.fleet.internal"),
		Port:      port,
		User:      env("BEADS_DOLT_USER", "docver"),
		Password:  strings.TrimSpace(string(pw)),
		Databases: list,
	})
}

func resync(log *slog.Logger, slug string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s, closeDB, err := open(ctx, log)
	if err != nil {
		return err
	}
	defer closeDB()
	n, err := s.Resync(ctx, slug)
	if err != nil {
		return err
	}
	fmt.Printf("resynced %d doc sets\n", n)
	return nil
}

// setup retries Service.Setup while Forgejo is still starting (up to 3 minutes).
func setup(ctx context.Context, log *slog.Logger, s *service.Service) error {
	deadline := time.Now().Add(3 * time.Minute)
	for {
		err := s.Setup(ctx)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return err
		}
		log.Warn("forgejo setup, retrying", "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func serve(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s, closeDB, err := open(ctx, log)
	if err != nil {
		return err
	}
	defer closeDB()
	if err := setup(ctx, log, s); err != nil {
		return err
	}
	if n, err := s.Resync(ctx, ""); err != nil {
		log.Error("resync at start", "err", err)
	} else {
		log.Info("resynced", "sets", n)
	}
	go s.ResyncEvery(ctx, 30*time.Minute)
	go s.AutosaveEvery(ctx, time.Minute)
	go s.PollBeads(ctx, 15*time.Second)
	go s.HousekeepEvery(ctx, time.Hour)

	issuer := env("ISSUER", "https://auth.bjerre.io/auth/v1/")
	mux, err := newMux(ctx, log, s, config{
		public:  env("PUBLIC_URL", "https://api.bjerre.io/mcp/docs"),
		issuer:  issuer,
		jwksURL: env("JWKS_URL", strings.TrimSuffix(issuer, "/")+"/oidc/certs"),
		read:    list(env("READ_GROUPS", "docs")), write: list(env("WRITE_GROUPS", "docs-write")), accept: list(env("ACCEPT_GROUPS", "docs-accept")),
		apiPrefix: env("API_PREFIX", "/docver/api"), apiAudience: env("API_AUDIENCE", "docver-web"),
	}, nil)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: env("LISTEN", "127.0.0.1:8106"), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	hook := &http.Server{Addr: env("HOOK_LISTEN", "127.0.0.1:8107"), Handler: api.Hook(s, log, verifier(s)), ReadHeaderTimeout: 10 * time.Second}
	errs := make(chan error, 2)
	for _, h := range []*http.Server{srv, hook} {
		go func() {
			if err := h.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errs <- err
			}
		}()
	}
	log.Info("listening", "api", srv.Addr, "hook", hook.Addr, "version", version)
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(sctx)
	hook.Shutdown(sctx)
	return nil
}

// verifier checks Forgejo's signature: hex HMAC-SHA256 of the body with the secret
// Setup gave the org webhook.
func verifier(s *service.Service) func(body []byte, sig string) bool {
	return func(body []byte, sig string) bool {
		secret := s.HookSecret()
		if len(secret) == 0 || sig == "" {
			return false
		}
		want, err := hex.DecodeString(sig)
		if err != nil {
			return false
		}
		m := hmac.New(sha256.New, secret)
		m.Write(body)
		return hmac.Equal(m.Sum(nil), want)
	}
}

type config struct {
	public, issuer, jwksURL string
	read, write, accept     []string
	apiPrefix, apiAudience  string
}

// newMux: health, the protected-resource metadata, the MCP endpoint and the JSON API,
// each behind its token check. keys is for tests (nil: Rauthy's JWKS).
func newMux(ctx context.Context, log *slog.Logger, s *service.Service, cfg config, keys jwt.Keyfunc) (*http.ServeMux, error) {
	pu, err := url.Parse(cfg.public)
	if err != nil || pu.Path == "" {
		return nil, fmt.Errorf("PUBLIC_URL %q: need a URL with a path", cfg.public)
	}
	prefix := pu.Path // /mcp/docs
	metadataPath := "/.well-known/oauth-protected-resource" + prefix
	metadataURL := pu.Scheme + "://" + pu.Host + metadataPath
	ac := auth.Config{Issuer: cfg.issuer, JWKSURL: cfg.jwksURL, ReadGroups: cfg.read, WriteGroups: cfg.write, AcceptGroups: cfg.accept}

	mcpCfg := ac
	mcpCfg.Audience, mcpCfg.Via = cfg.public, "mcp"
	mcpVerifier, err := auth.New(ctx, mcpCfg, keys)
	if err != nil {
		return nil, err
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "docver", Title: "Design documents", Version: version},
		&mcp.ServerOptions{Instructions: tools.Instructions})
	(&tools.Tools{S: s, Log: log}).Register(server)

	mux := http.NewServeMux()
	mux.Handle(metadataPath, mcpauth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               cfg.public,
		AuthorizationServers:   []string{cfg.issuer},
		ScopesSupported:        []string{"openid", "email", "groups"},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "Design documents",
	}))
	health := func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.DB.Ping(c); err != nil {
			http.Error(w, "database unreachable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	}
	mux.HandleFunc("GET "+prefix+"/health", health)
	// cloudflared connects from 127.0.0.1 with Host api.bjerre.io, which the SDK's
	// DNS-rebinding guard would refuse; the fleet's loopback rule admits only
	// cloudflared to this port.
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, DisableLocalhostProtection: true, Logger: log})
	mux.Handle(prefix, mcpVerifier.Middleware(metadataURL)(mcpHandler))

	p := strings.TrimSuffix(cfg.apiPrefix, "/")
	if !strings.HasPrefix(p, "/") || p == prefix || strings.HasPrefix(p, prefix+"/") || strings.HasPrefix(prefix, p+"/") {
		return nil, fmt.Errorf("API_PREFIX %q: need a path of its own, apart from %s", cfg.apiPrefix, prefix)
	}
	if cfg.apiAudience == "" {
		return nil, errors.New("API_AUDIENCE is empty")
	}
	apiCfg := ac
	apiCfg.Audience, apiCfg.Via = cfg.apiAudience, "web"
	apiVerifier, err := auth.New(ctx, apiCfg, keys)
	if err != nil {
		return nil, err
	}
	mux.HandleFunc("GET "+p+"/health", health)
	a := &api.API{S: s, Log: log}
	mux.Handle(p+"/", apiVerifier.JSONMiddleware(http.StripPrefix(p, a.Handler())))
	// Share links work without signing in (api-auth lets this path through).
	mux.Handle(p+"/v1/shared/", http.StripPrefix(p, a.SharedHandler()))
	// Agent sessions take personal tokens too (api-auth lets this path through).
	sh := http.StripPrefix(p, a.SessionsHandler(apiVerifier.WhoFor))
	mux.Handle(p+"/v1/sessions", sh)
	mux.Handle(p+"/v1/sessions/", sh)
	return mux, nil
}
