package pipeline

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// tearingS3Client stores what each PutObject reads from its body. On the PUTs
// in tearOn it reads half the body, calls change, and reads the rest:
// a writer that rewrites the file in place while it is being uploaded.
type tearingS3Client struct {
	mockS3Client
	change func()
	tearOn map[int]bool

	mu     sync.Mutex
	calls  int
	stored []byte
}

func (c *tearingS3Client) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.mu.Lock()
	c.calls++
	n := c.calls
	c.mu.Unlock()
	var body []byte
	if c.tearOn[n] {
		half := make([]byte, *in.ContentLength/2)
		if _, err := io.ReadFull(in.Body, half); err != nil {
			return nil, err
		}
		c.change()
		rest, err := io.ReadAll(in.Body)
		if err != nil {
			return nil, err
		}
		body = append(half, rest...)
	} else {
		var err error
		if body, err = io.ReadAll(in.Body); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	c.stored = body
	c.mu.Unlock()
	return &s3.PutObjectOutput{ETag: aws.String(`"e"`)}, nil // #3170: as S3 gives one for every PUT
}

// TestDirectUpload_ASameSizeRewriteWithItsMtimeSetBack pins #2235 item 5.
// Direct mode compared only the size and the modification time of a file
// after its PUT (#1015), so a same-size rewrite in place during the PUT,
// whose writer set the mtime back, as rsync --times, a restore or a
// database's own tooling can, went unseen: torn bytes were stored, half old
// and half new, with their own checksum, so `verify --deep` passed them. The
// chunk path compares the status change time too (#2200), which a writer
// can't set back, and so does a PUT now: the file is sent again.
func TestDirectUpload_ASameSizeRewriteWithItsMtimeSetBack(t *testing.T) {
	src := t.TempDir()
	p := filepath.Join(src, "live.db")
	old := bytes.Repeat([]byte("cargoship-test old page\n"), 2)
	newer := bytes.ToUpper(old) // same length, different bytes
	require.NoError(t, os.WriteFile(p, old, 0o600))
	requireChangeTime(t, p) // #2418: on Windows too
	scanned := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(p, scanned, scanned))
	waitForCtimeTick(t, p) // so the rewrite gives it a later one
	scan := chunking.File{Path: p, Size: int64(len(old)), ModTime: scanned}

	client := &tearingS3Client{tearOn: map[int]bool{1: true}, change: func() {
		require.NoError(t, os.WriteFile(p, newer, 0o600))
		require.NoError(t, os.Chtimes(p, scanned, scanned)) // the mtime set back
	}}
	b := &sentBytesBuilder{}
	require.NoError(t, runDirectUpload(t, client, b, src, scan))

	assert.Equal(t, 2, client.calls, "a same-size rewrite during the PUT must send the file again")
	assert.Equal(t, string(newer), string(client.stored), "the stored object is the file as it is, not torn")
	assert.Equal(t, sha256Hex(client.stored), b.checksum, "the recorded checksum is of the stored bytes")
	assert.True(t, b.modTime.Equal(scanned), "the recorded mtime is the one sent (%v)", b.modTime)
}

// TestDirectUpload_AChangeEveryPUTNamesItsChangeTime: a file a same-size
// rewrite tears on every PUT is left out (#1766), and the reason names the
// change time that gave it away (#2235 item 5), as the chunk path's does
// (describeStat, #2200).
func TestDirectUpload_AChangeEveryPUTNamesItsChangeTime(t *testing.T) {
	src := t.TempDir()
	p := filepath.Join(src, "live.db")
	old := bytes.Repeat([]byte("cargoship-test old page\n"), 2)
	require.NoError(t, os.WriteFile(p, old, 0o600))
	requireChangeTime(t, p) // #2418: on Windows too
	scanned := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(p, scanned, scanned))
	waitForCtimeTick(t, p)
	scan := chunking.File{Path: p, Size: int64(len(old)), ModTime: scanned}

	n := 0
	last := openedChangeTime(t, p) // the change time the last rewrite gave
	client := &tearingS3Client{tearOn: map[int]bool{1: true, 2: true, 3: true}, change: func() {
		n++
		body := bytes.Repeat([]byte{byte('a' + n)}, len(old))
		// #2424 review: the PUTs are a retry delay (1 ms) apart, and a
		// coarse clock (NTFS's 15.6 ms tick) stamps rewrites that close
		// alike, so each is made again until its change time is past the
		// last one's. On the uploader's goroutine: assert, not require.
		for deadline := time.Now().Add(10 * time.Second); ; {
			if !assert.NoError(t, os.WriteFile(p, body, 0o600)) || !assert.NoError(t, os.Chtimes(p, scanned, scanned)) {
				return
			}
			c, err := changeTimeAt(p)
			if !assert.NoError(t, err) {
				return
			}
			if c.After(last) {
				last = c
				return
			}
			if !assert.True(t, time.Now().Before(deadline), "the change time never moved past %s", last) {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}}
	b := &sentBytesBuilder{}
	job := runDirectJob(t, client, b, src, scan)
	require.NoError(t, job.Error, "a file that never holds still is left out, which doesn't fail the job")
	skipped := job.SkippedFiles()
	require.Len(t, skipped, 1, "a file torn on every PUT must be left out, not recorded")
	assert.Equal(t, SkipChanged, skipped[0].Reason)
	t.Log(skipped[0].Detail)
	assert.Contains(t, skipped[0].Detail, p+" changed while it was being uploaded (")
	assert.Contains(t, skipped[0].Detail, ", status changed ")
	assert.Contains(t, skipped[0].Detail, "on each of its 3 uploads")
	assert.Zero(t, b.calls, "nothing may be recorded for it")
}
