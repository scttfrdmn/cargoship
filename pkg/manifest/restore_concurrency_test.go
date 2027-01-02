package manifest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// inflightDownloader serves objects and records the most GetObject calls that
// were in progress at once. Each call holds for a moment so that calls the pool
// allows to overlap do overlap.
type inflightDownloader struct {
	objects map[string][]byte
	mu      sync.Mutex
	now     int
	max     int
}

func (d *inflightDownloader) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	d.mu.Lock()
	d.now++
	d.max = max(d.max, d.now)
	d.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	d.mu.Lock()
	d.now--
	d.mu.Unlock()
	data, ok := d.objects[*in.Key]
	if !ok {
		return nil, fmt.Errorf("key not found: %s", *in.Key)
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(data)), ContentLength: ptrInt64(int64(len(data)))}, nil
}

func ptrInt64(v int64) *int64 { return &v }

// TestSetConcurrency_BoundsThePool pins #1173: `download --workers` was bound and
// never read, so the pool was always restoreConcurrency. SetConcurrency bounds
// how many objects BatchRestore fetches at once; 0 keeps the default.
func TestSetConcurrency_BoundsThePool(t *testing.T) {
	var files []FileEntry
	objects := map[string][]byte{}
	var paths []string
	for i := 0; i < 24; i++ {
		body := []byte(fmt.Sprintf("cargoship-test concurrency object %d", i))
		key := fmt.Sprintf("obj-%d", i)
		objects["pfx/"+key] = body
		path := fmt.Sprintf("f%02d.txt", i)
		files = append(files, FileEntry{Path: path, S3Key: key, Size: int64(len(body)), Checksum: sha256hex(body), ObjectETag: "e", Mode: new(uint32(0o644))})
		paths = append(paths, path)
	}

	for _, tc := range []struct {
		workers int
		atMost  int
		above   int
	}{
		{workers: 3, atMost: 3},
		{workers: 1, atMost: 1},
		{workers: 0, atMost: DefaultRestoreConcurrency, above: 3},
	} {
		t.Run(fmt.Sprintf("workers=%d", tc.workers), func(t *testing.T) {
			dl := &inflightDownloader{objects: objects}
			stats, err := NewSelectiveExtractor(directManifest(files), dl, 0).SetConcurrency(tc.workers).
				BatchRestore(restoreCtx(t), paths, t.TempDir())
			require.NoError(t, err)
			require.Equal(t, int64(len(files)), stats.Restored, "reasons: %v", stats.Errors)
			assert.LessOrEqual(t, dl.max, tc.atMost, "more objects in flight than the pool allows")
			if tc.above > 0 {
				assert.Greater(t, dl.max, tc.above, "the default pool ran no wider than a small one")
			}
		})
	}
}
