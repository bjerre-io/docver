package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/bjerre-io/docver/internal/assets"
	"github.com/bjerre-io/docver/internal/auth"
	"github.com/jackc/pgx/v5"
)

// Images: stored in R2 under their SHA-256, served by the web app at a fixed public URL
// (Cfg.AssetBase + <sha256>.<ext>), never changed or deleted.

type Asset struct {
	SHA256     string    `json:"sha256"`
	Ext        string    `json:"ext"`
	URL        string    `json:"url"`
	Bytes      int       `json:"bytes"`
	Width      int       `json:"width,omitempty"`
	Height     int       `json:"height,omitempty"`
	UploadedBy string    `json:"uploaded_by"`
	At         time.Time `json:"at"`
	Markdown   string    `json:"markdown,omitempty"` // ready to paste: ![alt](url)
	Refs       []struct {
		Set  string `json:"set"`
		Path string `json:"path"`
	} `json:"refs,omitempty"`
}

func (s *Service) assetURL(sha, ext string) string {
	return strings.TrimSuffix(s.Cfg.AssetBase, "/") + "/" + sha + "." + ext
}

// assetRe finds this deployment's image URLs in Markdown.
func (s *Service) assetRe() *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(strings.TrimSuffix(s.Cfg.AssetBase, "/")+"/") + `([0-9a-f]{64})\.(png|jpg|webp|gif|svg)`)
}

// Upload checks an image and stores it once (the same bytes give the same URL).
// alt is only used for the Markdown line.
func (s *Service) Upload(ctx context.Context, who *auth.Who, data []byte, declared, alt string) (*Asset, error) {
	if who == nil || !who.CanWrite {
		return nil, problem(403, "Forbidden", "uploading images needs the Rauthy group docs-write", "gate", "docs-write")
	}
	if s.Assets == nil || s.Cfg.AssetBase == "" {
		return nil, problem(503, "Not configured", "image storage (R2) isn't set up on this server")
	}
	img, err := assets.Check(data, declared)
	if err != nil {
		if strings.Contains(err.Error(), "10 MB") {
			return nil, problem(413, "Too large", err.Error())
		}
		return nil, problem(415, "Unsupported image", err.Error())
	}
	sum := sha256.Sum256(img.Data)
	sha := hex.EncodeToString(sum[:])
	key := sha + "." + img.Ext
	ok, err := s.Assets.Exists(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("image store: %w", err)
	}
	if !ok {
		if err := s.Assets.Put(ctx, key, img.Data, img.Mime); err != nil {
			return nil, fmt.Errorf("image store: %w", err)
		}
	}
	nz := func(n int) *int {
		if n == 0 {
			return nil
		}
		return &n
	}
	if _, err := s.DB.Exec(ctx, `insert into asset (sha256, ext, bytes, width, height, uploaded_by) values ($1, $2, $3, $4, $5, $6)
		on conflict (sha256) do nothing`, sha, img.Ext, len(img.Data), nz(img.Width), nz(img.Height), who.Username); err != nil {
		return nil, err
	}
	a, err := s.GetAsset(ctx, sha)
	if err != nil {
		return nil, err
	}
	alt = strings.NewReplacer("[", "", "]", "", "\n", " ").Replace(strings.TrimSpace(alt))
	if alt == "" {
		alt = "image"
	}
	a.Markdown = fmt.Sprintf("![%s](%s)", alt, a.URL)
	return a, nil
}

// GetAsset returns an image's record and the documents that use it.
func (s *Service) GetAsset(ctx context.Context, sha string) (*Asset, error) {
	var a Asset
	var w, h *int
	err := s.DB.QueryRow(ctx, `select sha256, ext, bytes, width, height, uploaded_by, at from asset where sha256 = $1`, strings.ToLower(sha)).
		Scan(&a.SHA256, &a.Ext, &a.Bytes, &w, &h, &a.UploadedBy, &a.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound("no image " + sha)
	}
	if err != nil {
		return nil, err
	}
	if w != nil {
		a.Width = *w
	}
	if h != nil {
		a.Height = *h
	}
	a.URL = s.assetURL(a.SHA256, a.Ext)
	rows, err := s.DB.Query(ctx, `select s.slug, r.path from asset_ref r join doc_set s on s.id = r.doc_set_id where r.sha256 = $1 order by 1, 2`, a.SHA256)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r struct {
			Set  string `json:"set"`
			Path string `json:"path"`
		}
		if err := rows.Scan(&r.Set, &r.Path); err != nil {
			return nil, err
		}
		a.Refs = append(a.Refs, r)
	}
	return &a, rows.Err()
}

// refreshRefs records which known images a file uses (content nil: the file is gone).
// Run for every file docver commits; images that aren't in asset are left to lint.
func (s *Service) refreshRefs(ctx context.Context, setID int64, path string, content *string) error {
	if s.Cfg.AssetBase == "" {
		return nil
	}
	if _, err := s.DB.Exec(ctx, `delete from asset_ref where doc_set_id = $1 and path = $2`, setID, path); err != nil {
		return err
	}
	if content == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, m := range s.assetRe().FindAllStringSubmatch(*content, -1) {
		if seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		if _, err := s.DB.Exec(ctx, `insert into asset_ref (sha256, doc_set_id, path) select $1, $2, $3
			where exists (select 1 from asset where sha256 = $1) on conflict do nothing`, m[1], setID, path); err != nil {
			return err
		}
	}
	return nil
}

// unknownAssets lists image URLs of this deployment in content that aren't stored.
func (s *Service) unknownAssets(ctx context.Context, content string) ([]string, error) {
	if s.Cfg.AssetBase == "" {
		return nil, nil
	}
	var bad []string
	for _, m := range s.assetRe().FindAllStringSubmatch(content, -1) {
		var ext string
		err := s.DB.QueryRow(ctx, `select ext from asset where sha256 = $1`, m[1]).Scan(&ext)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && ext != m[2] {
			bad = append(bad, m[0])
		} else if err != nil {
			return nil, err
		}
	}
	return bad, nil
}
