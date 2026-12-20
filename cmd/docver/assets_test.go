package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bjerre-io/docver/internal/assets"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestAssets uploads images to an in-memory S3 standing in for R2: one object per
// content, type checks, references from committed documents, and lint of unknown
// image links.
func TestAssets(t *testing.T) {
	e := setupEnv(t)
	ctx := context.Background()
	backend := s3mem.New()
	s3 := httptest.NewServer(gofakes3.New(backend).Server())
	t.Cleanup(s3.Close)
	if err := backend.CreateBucket("docver-assets"); err != nil {
		t.Fatal(err)
	}
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept")
	reader := e.token(audience, "rita@example.com", "docs")

	upload := func(tok string, body []byte, ctype string) resp {
		t.Helper()
		req, _ := http.NewRequest("POST", e.base+"/assets?alt=Flow", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", ctype)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		out := resp{status: r.StatusCode, raw: string(b)}
		json.Unmarshal(b, &out.body)
		return out
	}
	var pngBuf bytes.Buffer
	png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 4, 3)))

	t.Run("not configured", func(t *testing.T) {
		e.want(upload(dan, pngBuf.Bytes(), "image/png"), 503)
	})

	st, err := assets.NewS3(s3.URL, "docver-assets", "key", "secret")
	if err != nil {
		t.Fatal(err)
	}
	e.s.Assets = st
	e.s.Cfg.AssetBase = "https://design.example/a/"

	var url string
	t.Run("upload: same bytes, same URL; types checked", func(t *testing.T) {
		e.want(upload(reader, pngBuf.Bytes(), "image/png"), 403)
		e.want(upload(dan, []byte("not an image"), "image/png"), 415)
		r := e.want(upload(dan, pngBuf.Bytes(), "image/png"), 201)
		url = r.body["url"].(string)
		sha := r.body["sha256"].(string)
		if !strings.HasPrefix(url, "https://design.example/a/") || !strings.HasSuffix(url, ".png") || r.body["width"] != float64(4) ||
			r.body["markdown"] != "![Flow]("+url+")" {
			t.Fatalf("upload: %s", r.raw)
		}
		again := e.want(upload(dan, pngBuf.Bytes(), "image/png"), 201)
		if again.body["url"] != url {
			t.Fatalf("second upload: %s", again.raw)
		}
		obj, err := backend.GetObject("docver-assets", sha+".png", nil)
		if err != nil {
			t.Fatalf("not in the bucket: %v", err)
		}
		obj.Contents.Close()
		if !strings.Contains(obj.Metadata["Cache-Control"], "immutable") {
			t.Fatalf("object metadata: %v", obj.Metadata)
		}
	})

	t.Run("references and lint", func(t *testing.T) {
		e.want(e.call("POST", "/sets", dan, map[string]any{"editing": "reviewed", "kind": "fix", "title": "Pics", "slug": "pics"}), 201)
		head := func() string {
			b, _ := e.bot.Branch(ctx, "design", "pics", "feature/initial")
			return b.Commit.ID
		}
		doc := "---\ndoc_type: fix\ntitle: Fix\n---\n# Fix\n\n![Flow](" + url + ")\n"
		f := e.want(e.call("GET", "/sets/pics/files/fix.md?ref=feature/initial", dan, nil), 200)
		e.want(e.call("POST", "/sets/pics/commits", dan, map[string]any{"branch": "feature/initial", "base_commit": head(), "message": "Picture",
			"changes": []map[string]any{{"op": "put", "path": "fix.md", "content": doc, "blob_sha": f.body["blob_sha"]}}}), 201)
		sha := strings.TrimSuffix(url[strings.LastIndex(url, "/")+1:], ".png")
		a := e.want(e.call("GET", "/assets/"+sha, reader, nil), 200)
		if !strings.Contains(a.raw, `"set":"pics","path":"fix.md"`) {
			t.Fatalf("refs: %s", a.raw)
		}
		ghost := "https://design.example/a/" + strings.Repeat("ab", 32) + ".png"
		e.want(e.call("POST", "/sets/pics/commits", dan, map[string]any{"branch": "feature/initial", "base_commit": head(), "message": "Ghost",
			"changes": []map[string]any{{"op": "put", "path": "problem.md", "content": "---\ndoc_type: problem\ntitle: P\n---\n![x](" + ghost + ")\n"}}}), 201)
		c := e.want(e.call("GET", "/sets/pics/changes/1", dan, nil), 200)
		if !strings.Contains(c.raw, "isn't stored") {
			t.Fatalf("lint of an unknown image: %s", c.raw)
		}
	})

	t.Run("MCP upload_image", func(t *testing.T) {
		c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp/docs",
			HTTPClient: &http.Client{Transport: bearer(e.token(public, "dan@example.com", "docs-write"))}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		r, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "upload_image", Arguments: map[string]any{
			"data": base64.StdEncoding.EncodeToString(pngBuf.Bytes()), "mime": "image/png", "alt": "Flow chart"}})
		if err != nil || r.IsError {
			t.Fatalf("upload_image: %v %v", err, r)
		}
		out := r.Content[0].(*mcp.TextContent).Text
		if !strings.Contains(out, url) || !strings.Contains(out, "![Flow chart]") {
			t.Fatalf("upload_image: %s", out)
		}
	})
}
