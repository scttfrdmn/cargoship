package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_NamesTheTemporaryFilesAStoppedRunLeft pins #2619's second
// part. A restore or download stopped as it wrote a file left the file's
// temporary file, .cargoship-restore-<hex>.tmp, and a rerun into the same
// directory said nothing of it, so a later upload or sync of the directory
// stored it. A restore names those in the directories it writes to, before
// it writes anything, and leaves them: one may be a restore's running there
// now.
func TestBatchRestore_NamesTheTemporaryFilesAStoppedRunLeft(t *testing.T) {
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	files := []framedFile{
		{"a.txt", []byte("cargoship-test 2619 a\n")},
		{"sub/b.txt", []byte("cargoship-test 2619 b\n")},
	}
	m := framedManifest(key, files, nil, nil)
	dest := t.TempDir()
	stale := []string{
		restoreTempPrefix + "0123456789abcdef01234567.tmp",
		"sub/" + restoreTempPrefix + "89abcdef0123456789abcdef.tmp",
	}
	// Not a restore's temporary file, or not where this restore writes.
	others := []string{
		restoreTempPrefix + "notes.txt",
		restoreTempPrefix + "0123.tmp",
		"elsewhere/" + restoreTempPrefix + "0123456789abcdef01234567.tmp",
	}
	for _, rel := range append(append([]string(nil), stale...), others...) {
		p := filepath.Join(dest, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test 2619: a stopped restore's bytes"), 0o600))
	}
	var warned bytes.Buffer
	se := NewSelectiveExtractor(m, &rangeDownloader{object: plainTarZst(t, files), honorRange: true}, 0)
	se.warn = &warned

	stats, err := se.BatchRestore(restoreCtx(t), []string{"a.txt", "sub/b.txt"}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(2), stats.Restored, "the restore goes on: %v", stats.Errors)
	said := warned.String()
	assert.Contains(t, said, "2 temporary file(s) of a restore or download")
	for _, rel := range stale {
		p := filepath.Join(dest, filepath.FromSlash(rel))
		assert.Contains(t, said, fmt.Sprintf("%q", p), "named")
		assert.FileExists(t, p, "and left as it is")
	}
	for _, rel := range others {
		assert.NotContains(t, said, filepath.FromSlash(rel), "not named")
	}

	t.Run("many", func(t *testing.T) {
		dest := t.TempDir()
		for i := range maxStaleTempsNamed + 2 {
			name := fmt.Sprintf("%s%024x.tmp", restoreTempPrefix, i)
			require.NoError(t, os.WriteFile(filepath.Join(dest, name), nil, 0o600))
		}
		var warned bytes.Buffer
		se := NewSelectiveExtractor(m, &rangeDownloader{object: plainTarZst(t, files), honorRange: true}, 0)
		se.warn = &warned
		_, err := se.BatchRestore(restoreCtx(t), []string{"a.txt"}, dest)
		require.NoError(t, err)
		said := warned.String()
		assert.Contains(t, said, fmt.Sprintf("%d temporary file(s)", maxStaleTempsNamed+2))
		assert.Equal(t, maxStaleTempsNamed, strings.Count(said, restoreTempPrefix), "it names %d", maxStaleTempsNamed)
		assert.Contains(t, said, " and 2 more.", "and counts the rest")
	})

	t.Run("none there", func(t *testing.T) {
		var warned bytes.Buffer
		se := NewSelectiveExtractor(m, &rangeDownloader{object: plainTarZst(t, files), honorRange: true}, 0)
		se.warn = &warned
		stats, err := se.BatchRestore(restoreCtx(t), []string{"a.txt", "sub/b.txt"}, t.TempDir())
		require.NoError(t, err)
		assert.Equal(t, int64(2), stats.Restored, "%v", stats.Errors)
		assert.Empty(t, warned.String())
	})
}

// heldBody serves the first half of object, then holds the read until ctx
// ends, and fails it with ctx's error, as a GET cancelled mid-body does.
type heldBody struct {
	ctx     context.Context
	r       io.Reader
	once    sync.Once
	blocked chan struct{}
}

func (b *heldBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 || !errors.Is(err, io.EOF) {
		return n, err
	}
	b.once.Do(func() { close(b.blocked) })
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *heldBody) Close() error { return nil }

// heldDownloader is a ChunkDownloader whose body is a heldBody.
type heldDownloader struct {
	object  []byte
	blocked chan struct{}
}

func (d *heldDownloader) GetObject(ctx context.Context, _ *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput,
	error) {
	return &s3.GetObjectOutput{Body: &heldBody{ctx: ctx, r: bytes.NewReader(d.object[:len(d.object)/2]),
		blocked: d.blocked}}, nil
}

// TestBatchRestore_ACancelledRestoreLeavesNoTemporaryFile guards what #2619's
// signal handling relies on: a restore whose context is cancelled as it
// writes a file removes that file's temporary file.
func TestBatchRestore_ACancelledRestoreLeavesNoTemporaryFile(t *testing.T) {
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	a := framedFile{"a.txt", bytes.Repeat([]byte("cargoship-test 2619 cancelled|"), 64<<10)}
	m := framedManifest(key, []framedFile{a}, nil, nil)
	d := &heldDownloader{object: plainTarZst(t, []framedFile{a}), blocked: make(chan struct{})}
	se := NewSelectiveExtractor(m, d, 0)
	se.bufferCap = 1 // the chunk streams, so its file is written as it is read
	dest := t.TempDir()
	ctx, cancel := context.WithCancel(restoreCtx(t))
	defer cancel()

	type result struct {
		stats *RestoreStats
		err   error
	}
	done := make(chan result, 1)
	go func() {
		stats, err := se.BatchRestore(ctx, []string{a.name}, dest)
		done <- result{stats, err}
	}()
	<-d.blocked
	require.Eventually(t, func() bool { return len(tempsIn2619(t, dest)) == 1 }, restoreDeadline/2, 10*time.Millisecond,
		"the file is being written")
	cancel()
	res := <-done

	require.NoError(t, res.err)
	assert.Equal(t, int64(1), res.stats.Failed)
	assert.Contains(t, strings.Join(res.stats.Errors, "\n"), context.Canceled.Error())
	assert.Empty(t, tempsIn2619(t, dest), "its temporary file is removed")
	assert.NoFileExists(t, filepath.Join(dest, a.name))
}

// tempsIn2619 is the restore temporary files in dir.
func tempsIn2619(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var temps []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), restoreTempPrefix) {
			temps = append(temps, e.Name())
		}
	}
	return temps
}

// TestIsRestoreTemp pins the names #2619's warning takes for a restore's
// temporary files: createAtomic's form, and no other.
func TestIsRestoreTemp(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{".cargoship-restore-0123456789abcdef01234567.tmp", true},
		{".cargoship-restore-0123456789ABCDEF01234567.tmp", false},
		{".cargoship-restore-0123456789abcdef0123456.tmp", false},
		{".cargoship-restore-0123456789abcdef012345678.tmp", false},
		{".cargoship-restore-0123456789abcdefg1234567.tmp", false},
		{".cargoship-restore-0123456789abcdef01234567.txt", false},
		{"cargoship-restore-0123456789abcdef01234567.tmp", false},
		{".cargoship-case-probe-0123456789abcdef01234567-Aa", false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, isRestoreTemp(tt.name), tt.name)
	}
}
