package sources

import (
	"context"
	"io"
	"os"

	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
)

// realGCS reads Cloud Storage with the service's own identity (Application Default Credentials).
type realGCS struct{ c *storage.Client }

func newGCS(ctx context.Context) (GCS, error) {
	c, err := storage.NewClient(ctx)
	if err != nil {
		return nil, err
	}
	return &realGCS{c}, nil
}

func (g *realGCS) List(ctx context.Context, bucket, prefix string) ([]Object, error) {
	var out []Object
	it := g.c.Bucket(bucket).Objects(ctx, &storage.Query{Prefix: prefix})
	for {
		a, err := it.Next()
		if err == iterator.Done {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, Object{a.Name, a.Size})
	}
}

func (g *realGCS) Download(ctx context.Context, bucket, name, dest string, limit int64) error {
	r, err := g.c.Bucket(bucket).Object(name).NewReader(ctx)
	if err != nil {
		return err
	}
	defer r.Close()
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, limit+1))
	if err == nil && n > limit {
		err = ErrTooBig
	}
	if err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
