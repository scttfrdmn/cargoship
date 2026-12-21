package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

// TestBatchRestore_DoesntNameAFileTheManifestHolds pins #2646's review,
// item 1. The warning named every restore temporary file in the directories
// a restore writes to, as one a stopped run left, said none was a restored
// file, and told the user to delete it. #2619 let a sync store such a file,
// so the manifest of an upload made before the fix can hold one, and a
// restore of it put it at its path, under its name. The warning then named
// the user's own file. Any name the manifest holds is left out, wherever it
// holds it: the 24 hex digits are random, so one under that name elsewhere
// holds the same bytes.
func TestBatchRestore_DoesntNameAFileTheManifestHolds(t *testing.T) {
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	held := restoreTempPrefix + "0123456789abcdef01234567.tmp"           // a file of the upload, at the top
	moved := restoreTempPrefix + "89abcdef0123456789abcdef.tmp"          // one it holds in old/
	stale := "sub/" + restoreTempPrefix + "fedcba9876543210fedcba98.tmp" // one it doesn't hold
	files := []framedFile{
		{"a.txt", []byte("cargoship-test 2646 a\n")},
		{"sub/b.txt", []byte("cargoship-test 2646 b\n")},
		{held, []byte("cargoship-test 2646: an upload stored a stopped restore's temporary file\n")},
		{"old/" + moved, []byte("cargoship-test 2646: and another\n")},
	}
	m := framedManifest(key, files, nil, nil)

	tests := []struct {
		name     string
		targets  []string
		existing ExistingFilePolicy
	}{
		// A rerun that keeps what an earlier restore wrote, the held file
		// among them.
		{"its file is restored", []string{"a.txt", "sub/b.txt", held}, ExistingSkip},
		// One of other files, into a destination an earlier restore of the
		// whole upload wrote to.
		{"its file isn't restored", []string{"a.txt", "sub/b.txt"}, ExistingRefuse},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dest := t.TempDir()
			there := map[string][]byte{held: files[2].content, moved: files[3].content, stale: []byte("cargoship-test 2646")}
			for rel, b := range there {
				p := filepath.Join(dest, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
				require.NoError(t, os.WriteFile(p, b, 0o600))
			}
			var warned bytes.Buffer
			se := NewSelectiveExtractor(m, &rangeDownloader{object: plainTarZst(t, files), honorRange: true}, 0)
			se.SetExisting(tt.existing)
			se.warn = &warned

			stats, err := se.BatchRestore(restoreCtx(t), tt.targets, dest)
			require.NoError(t, err)
			assert.Zero(t, stats.Failed, "%v", stats.Errors)
			said := warned.String()
			assert.Contains(t, said, "1 temporary file(s) of a restore or download", "only the one it doesn't hold")
			assert.Contains(t, said, fmt.Sprintf("%q", filepath.Join(dest, filepath.FromSlash(stale))))
			assert.NotContains(t, said, held, "a file the manifest holds isn't named")
			assert.NotContains(t, said, moved, "nor one it holds under the same name elsewhere")
			assert.NotContains(t, said, "none is a restored file")
			for rel, b := range there {
				got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
				require.NoError(t, err)
				assert.Equal(t, b, got, "%s is left as it is", rel)
			}
		})
	}
}

// heldBody serves the first half of object, then holds the read until ctx
// ends, and fails it with cut, or ctx's error when cut is nil, as a GET
// cancelled mid-body does.
type heldBody struct {
	ctx     context.Context
	r       io.Reader
	cut     error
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
	if b.cut != nil {
		return 0, b.cut
	}
	return 0, b.ctx.Err()
}

func (b *heldBody) Close() error { return nil }

// heldDownloader is a ChunkDownloader whose body is a heldBody.
type heldDownloader struct {
	object  []byte
	cut     error
	blocked chan struct{}
}

func (d *heldDownloader) GetObject(ctx context.Context, _ *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput,
	error) {
	return &s3.GetObjectOutput{Body: &heldBody{ctx: ctx, r: bytes.NewReader(d.object[:len(d.object)/2]), cut: d.cut,
		blocked: d.blocked}}, nil
}

// TestBatchRestore_ACancelledRestoreLeavesNoTemporaryFile guards what #2619's
// signal handling relies on: a restore whose context is cancelled as it
// writes a file removes that file's temporary file, and counts the file as
// the cancellation's (RestoreStats.Canceled, #2646 review).
//
// The second round of that review, item 5: a body cut as the context is
// cancelled can fail with an error that isn't context.Canceled, as
// io.ErrUnexpectedEOF, "http2: response body closed", or a decoder's or
// tar's above them. The file wasn't counted, so restore exited 1 and said it
// failed on its own, for a Ctrl-C. A failure recorded once the context is
// cancelled counts as the cancellation's now.
func TestBatchRestore_ACancelledRestoreLeavesNoTemporaryFile(t *testing.T) {
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	a := framedFile{"a.txt", bytes.Repeat([]byte("cargoship-test 2619 cancelled|"), 64<<10)}
	m := framedManifest(key, []framedFile{a}, nil, nil)
	for _, tc := range []struct {
		name string
		cut  error
	}{
		{"with the cancellation", nil},
		{"cut short", io.ErrUnexpectedEOF},
		{"closed", errors.New("http2: response body closed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &heldDownloader{object: plainTarZst(t, []framedFile{a}), cut: tc.cut, blocked: make(chan struct{})}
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
			require.Eventually(t, func() bool { return len(tempsIn2619(t, dest)) == 1 }, restoreDeadline/2,
				10*time.Millisecond, "the file is being written")
			cancel()
			res := <-done

			require.NoError(t, res.err)
			assert.Equal(t, int64(1), res.stats.Failed)
			assert.Equal(t, int64(1), res.stats.Canceled, "it failed for the cancellation: %v", res.stats.Errors)
			assert.Empty(t, tempsIn2619(t, dest), "its temporary file is removed")
			assert.NoFileExists(t, filepath.Join(dest, a.name))
		})
	}
}

// TestNoteFailure_CountsTheCancellations pins RestoreStats.Canceled (#2646
// review): the files that failed with context.Canceled, however wrapped,
// and no others.
func TestNoteFailure_CountsTheCancellations(t *testing.T) {
	se := NewSelectiveExtractor(&Manifest{}, nil, 0)
	stats := &RestoreStats{}
	se.noteFailure(stats, 2, fmt.Errorf("chunk-0: %w", fmt.Errorf("get: %w", context.Canceled)))
	se.noteFailure(stats, 1, errors.New("c.txt: checksum mismatch (cargoship-test 2646)"))
	se.noteFailure(stats, 1, fmt.Errorf("d.txt: %w", context.DeadlineExceeded))
	se.noteFailure(stats, 1, nil)
	assert.Equal(t, int64(5), stats.Failed)
	assert.Equal(t, int64(2), stats.Canceled)

	// The second round of the review: once the restore's context is
	// cancelled, any failure counts, whatever its error, and none before it
	// does, so a failure of its own before the signal keeps exit 1.
	var cancelled atomic.Bool
	stats = &RestoreStats{canceled: cancelled.Load}
	se.noteFailure(stats, 1, errors.New("c.txt: checksum mismatch (cargoship-test 2646)"))
	cancelled.Store(true)
	se.noteFailure(stats, 2, fmt.Errorf("chunk-0: %w", io.ErrUnexpectedEOF))
	se.noteFailure(stats, 1, nil)
	assert.Equal(t, int64(4), stats.Failed)
	assert.Equal(t, int64(3), stats.Canceled)

	// The third round, item 3: a failure of the file's own never counts,
	// however the context stands, and whatever it is joined or wrapped with.
	own := map[string]error{
		"a checksum mismatch": &integrityError{errors.New("checksum mismatch for a.txt: stored object does not match manifest")},
		"a size mismatch":     checkMemberSize(&tar.Header{Size: 1}, &FileEntry{Path: "a.txt", Size: 2}, "chunk-0"),
		"a truncated object":  truncatedObjectError("chunk-0", 1, 2),
		"not in its frame":    fmt.Errorf("a.txt: %w in chunk-0 (truncated or mismatched chunk)", errNotInFrame),
		"a path refused":      fmt.Errorf("%w %q: path escapes destination", errRefusingToRestore, "../a.txt"),
		"a refusal as it is written": &aliasedWriteError{fmt.Errorf("%w a.txt: Windows opens that name as the 8.3 "+
			"short name of b.txt", errRefusingToRestore)},
		"a downgrade refused": fmt.Errorf("read chunk-0: %w", ErrManifestDowngrade),
		"its storage refused": fmt.Errorf("read chunk-0: %w", ErrDataStoredOver),
		"a check that failed": &ManifestUncheckedError{Err: errors.New("cargoship-test 2646: HEAD 503")},
		"one beside the cancellation": errors.Join(&integrityError{errors.New("frame checksum mismatch")},
			context.Canceled),
	}
	for name, err := range own {
		t.Run(name, func(t *testing.T) {
			require.True(t, ownFailure(err), "%v", err)
			stats := &RestoreStats{canceled: func() bool { return true }}
			se.noteFailure(stats, 1, err)
			assert.Equal(t, int64(1), stats.Failed)
			assert.Zero(t, stats.Canceled, "%v is never the cancellation's", err)
		})
	}
	// A check the cancellation stopped is the cancellation's.
	stopped := &ManifestUncheckedError{Err: fmt.Errorf("HEAD chunk-0: %w", context.Canceled)}
	stats = &RestoreStats{canceled: func() bool { return true }}
	se.noteFailure(stats, 1, stopped)
	assert.Equal(t, int64(1), stats.Canceled, "%v", stopped)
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

// cancelsAsItServes is a ChunkDownloader that cancels the restore's context
// as it serves each object, then serves it whole, as a GET answered just as
// the signal lands is.
type cancelsAsItServes struct {
	*rangeDownloader
	cancel context.CancelFunc
}

func (d *cancelsAsItServes) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput,
	error) {
	d.cancel()
	return d.rangeDownloader.GetObject(ctx, in, opts...)
}

// TestBatchRestore_AnIntegrityFailureIsNeverTheSignals pins the #2646
// review's third round, item 3. A failure recorded once the restore's
// context was cancelled counted as the cancellation's, whatever its error, so
// a checksum mismatch found just after a Ctrl-C made restore exit 130, to be
// run again with --skip-existing, the integrity failure only in the cause.
// An integrity failure, a refusal of what is at the destination or of the
// data's storage, never counts as the cancellation's.
func TestBatchRestore_AnIntegrityFailureIsNeverTheSignals(t *testing.T) {
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	a := framedFile{"a.txt", []byte("cargoship-test 2646 the stored bytes\n")}
	m := framedManifest(key, []framedFile{a}, nil, nil)
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	other := sha256.Sum256([]byte("cargoship-test 2646 the bytes the manifest records\n"))
	m.Files[0].Checksum = hex.EncodeToString(other[:])
	ctx, cancel := context.WithCancel(restoreCtx(t))
	defer cancel()
	d := &cancelsAsItServes{rangeDownloader: &rangeDownloader{object: plainTarZst(t, []framedFile{a}), honorRange: true},
		cancel: cancel}

	stats, err := NewSelectiveExtractor(m, d, 0).BatchRestore(ctx, []string{a.name}, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Failed)
	require.NotEmpty(t, stats.Errors)
	assert.Contains(t, stats.Errors[0], "checksum mismatch", "the restore read the object and found it doesn't match")
	assert.Zero(t, stats.Canceled, "a checksum mismatch is never the cancellation's")
}
