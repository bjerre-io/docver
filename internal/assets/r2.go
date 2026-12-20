package assets

import (
	"bytes"
	"context"
	"net/url"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Store is where images live, keyed by <sha256>.<ext>. Objects are written once and
// never changed or deleted.
type Store interface {
	Exists(ctx context.Context, key string) (bool, error)
	Put(ctx context.Context, key string, data []byte, mime string) error
}

// S3 is a Store on an S3 API (Cloudflare R2).
type S3 struct {
	c      *minio.Client
	bucket string
}

// NewS3 connects to endpoint (https://<account>.r2.cloudflarestorage.com, or a test
// server's URL) with a key limited to bucket.
func NewS3(endpoint, bucket, keyID, secret string) (*S3, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	c, err := minio.New(u.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(keyID, secret, ""),
		Secure: u.Scheme == "https",
		Region: "auto", // R2
	})
	if err != nil {
		return nil, err
	}
	return &S3{c: c, bucket: bucket}, nil
}

func (s *S3) Exists(ctx context.Context, key string) (bool, error) {
	_, err := s.c.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err == nil {
		return true, nil
	}
	if minio.ToErrorResponse(err).StatusCode == 404 {
		return false, nil
	}
	return false, err
}

func (s *S3) Put(ctx context.Context, key string, data []byte, mime string) error {
	_, err := s.c.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{
		ContentType:  mime,
		CacheControl: "public, max-age=31536000, immutable",
	})
	return err
}
