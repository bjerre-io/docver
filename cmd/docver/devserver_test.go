package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/bjerre-io/docver/internal/assets"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

// TestDevServer is a backend for working on the web app, not a test: with
// DOCVER_DEVSERVER=<file> it starts Postgres, Forgejo and docver, makes the set "demo",
// writes the API's URL and tokens (an hour) to the file, and runs until the file is
// removed or two hours pass.
//
//	DOCVER_DEVSERVER=/tmp/docver-dev.json go test ./cmd/docver -run TestDevServer -timeout 3h
func TestDevServer(t *testing.T) {
	out := os.Getenv("DOCVER_DEVSERVER")
	if out == "" {
		t.Skip("set DOCVER_DEVSERVER=<file> to run a development backend")
	}
	e := setupEnv(t)
	backend := s3mem.New()
	s3 := httptest.NewServer(gofakes3.New(backend).Server())
	t.Cleanup(s3.Close)
	if err := backend.CreateBucket("docver-assets"); err != nil {
		t.Fatal(err)
	}
	st, err := assets.NewS3(s3.URL, "docver-assets", "key", "secret")
	if err != nil {
		t.Fatal(err)
	}
	e.s.Assets = st
	e.s.Cfg.AssetBase = "http://localhost:5173/a/"

	dan := e.token(audience, "dan@example.com", "docs", "docs-write", "docs-accept")
	e.want(e.call("POST", "/sets", dan, map[string]any{"editing": "reviewed", "kind": "project", "title": "Demo project", "slug": "demo", "design": []int{142}}), 201)
	// A set edited in place (direct): main is the document.
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Library", "slug": "library"}), 201)

	info := map[string]string{
		"api":   e.srv.URL + "/docver/api",
		"s3":    s3.URL,
		"dan":   dan,
		"eve":   e.token(audience, "eve@example.com", "docs", "docs-write"),
		"rita":  e.token(audience, "rita@example.com", "docs"),
		"forge": e.fj.URL,
	}
	b, _ := json.MarshalIndent(info, "", "  ")
	if err := os.WriteFile(out, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("docver dev backend: %s", info["api"])
	deadline := time.Now().Add(2 * time.Hour)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(out); err != nil {
			return
		}
		time.Sleep(time.Second)
	}
}
