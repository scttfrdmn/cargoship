package pipeline

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// foldingStore is a bucket whose keys can be folded: with foldKeys, "p//k" and
// "p/k" are one object (as on stores that collapse "//"); with foldBodies, the
// keys are distinct but share one body (as the test emulator stores them).
type foldingStore struct {
	mu         sync.Mutex
	etags      map[string]string
	bodies     map[string][]byte
	foldKeys   bool
	foldBodies bool
	deleted    []string
}

func (f *foldingStore) fold(key string) string {
	for strings.Contains(key, "//") {
		key = strings.ReplaceAll(key, "//", "/")
	}
	return strings.TrimPrefix(key, "/")
}

func (f *foldingStore) metaKey(key string) string {
	if f.foldKeys {
		return f.fold(key)
	}
	return key
}

func (f *foldingStore) bodyKey(key string) string {
	if f.foldKeys || f.foldBodies {
		return f.fold(key)
	}
	return key
}

func (f *foldingStore) put(key, etag string, body []byte) {
	f.etags[f.metaKey(key)] = etag
	f.bodies[f.bodyKey(key)] = body
}

func (f *foldingStore) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	etag, ok := f.etags[f.metaKey(aws.ToString(in.Key))]
	if !ok {
		return nil, &types.NotFound{}
	}
	return &s3.HeadObjectOutput{ETag: aws.String(etag), ContentLength: aws.Int64(int64(len(f.bodies[f.bodyKey(aws.ToString(in.Key))])))}, nil
}

func (f *foldingStore) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.etags[f.metaKey(aws.ToString(in.Key))]; !ok {
		return nil, &types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(f.bodies[f.bodyKey(aws.ToString(in.Key))]))}, nil
}

func (f *foldingStore) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := aws.ToString(in.Key)
	f.deleted = append(f.deleted, key)
	delete(f.etags, f.metaKey(key))
	delete(f.bodies, f.bodyKey(key))
	return &s3.DeleteObjectOutput{}, nil
}

// TestRemoveLegacyManifests pins #1171: balance --execute on a pre-#1012
// archive left the old manifest at "p//uploads/<id>/", naming the chunks it
// had just deleted.
func TestRemoveLegacyManifests(t *testing.T) {
	const (
		current = "backups/uploads/u1/manifest.json.gz"
		legacy  = "backups//uploads/u1/manifest.json.gz"
	)
	newBody, oldBody := []byte("the rebalanced manifest"), []byte("the old manifest")

	t.Run("S3 keeps the keys apart", func(t *testing.T) {
		f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}}
		f.put(legacy, "old", oldBody)
		f.put(current, "new", newBody)
		restored := false
		removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
			func(context.Context) error { restored = true; return nil })
		if err != nil {
			t.Fatal(err)
		}
		if len(removed) != 1 || removed[0] != legacy {
			t.Errorf("removed = %v, want [%s]", removed, legacy)
		}
		if restored {
			t.Error("the stored manifest was intact, yet it was stored again")
		}
		if _, ok := f.etags[current]; !ok {
			t.Error("the current manifest is gone")
		}
	})

	t.Run("a store that folds the keys into one object", func(t *testing.T) {
		f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}, foldKeys: true}
		f.put(current, "new", newBody)
		removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
			func(context.Context) error { t.Error("restore called"); return nil })
		if err != nil {
			t.Fatal(err)
		}
		if len(removed) != 0 || len(f.deleted) != 0 {
			t.Errorf("deleted %v: the legacy key IS the current manifest on this store", f.deleted)
		}
	})

	t.Run("a store that shares the bodies", func(t *testing.T) {
		f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}, foldBodies: true}
		f.put(legacy, "old", oldBody)
		f.put(current, "new", newBody)
		restored := false
		removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
			func(context.Context) error {
				restored = true
				f.put(current, "new", newBody)
				return nil
			})
		if err != nil {
			t.Fatal(err)
		}
		if len(removed) != 1 {
			t.Errorf("removed = %v", removed)
		}
		if !restored {
			t.Error("deleting the legacy key emptied the stored manifest, and it was not stored again")
		}
	})

	t.Run("no legacy copy", func(t *testing.T) {
		f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}}
		f.put(current, "new", newBody)
		removed, err := RemoveLegacyManifests(context.Background(), f, "b", "backups", "u1", current,
			func(context.Context) error { t.Error("restore called"); return nil })
		if err != nil || len(removed) != 0 || len(f.deleted) != 0 {
			t.Errorf("removed %v, deleted %v, err %v", removed, f.deleted, err)
		}
	})

	t.Run("the stored manifest is missing", func(t *testing.T) {
		f := &foldingStore{etags: map[string]string{}, bodies: map[string][]byte{}}
		f.put(legacy, "old", oldBody)
		if _, err := RemoveLegacyManifests(context.Background(), f, "b", "backups/", "u1", current,
			func(context.Context) error { return nil }); err == nil {
			t.Error("removed the legacy manifest with no current one to replace it")
		}
		if len(f.deleted) != 0 {
			t.Errorf("deleted %v", f.deleted)
		}
	})
}
