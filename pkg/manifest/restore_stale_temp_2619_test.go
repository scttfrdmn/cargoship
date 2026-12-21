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
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/klauspost/compress/zstd"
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
	object := plainTarZst(t, []framedFile{a})
	for _, tc := range []struct {
		name string
		cut  error
		// trusted is whether the manifest records the chunk's size.
		trusted bool
	}{
		{"with the cancellation", nil, false},
		{"cut short", io.ErrUnexpectedEOF, false},
		{"closed", errors.New("http2: response body closed"), false},
		// The fourth round, item 3: a body a cancellation ends cleanly, as
		// HTTP/1 through a proxy can, short of the chunk's recorded size,
		// failed as a truncated object, an integrity failure, so download
		// exited 1 for a Ctrl-C.
		{"ended cleanly short of its size", io.EOF, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := framedManifest(key, []framedFile{a}, nil, nil)
			if tc.trusted {
				sum := sha256.Sum256(object)
				m.Chunks[0].Checksum, m.Chunks[0].CompressedSize = hex.EncodeToString(sum[:]), int64(len(object))
			}
			d := &heldDownloader{object: object, cut: tc.cut, blocked: make(chan struct{})}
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
// review). A failure counts as the cancellation's only when both hold: the
// restore's context was cancelled as it was recorded, and the files' read
// didn't arrive in full: it was cut (cutReadError, which the body fails
// the read with, s3Body, and the readers pass up), or the cancellation
// stopped them before it (the fifth round). Every other failure is the
// files' own, whenever it is recorded, whatever its error's shape: the cut,
// where it reached the failure, decides (the sixth round).
func TestNoteFailure_CountsTheCancellations(t *testing.T) {
	se := NewSelectiveExtractor(&Manifest{}, nil, 0)
	var cancelled atomic.Bool
	stats := &RestoreStats{canceled: cancelled.Load}
	se.noteFailure(stats, 2, fmt.Errorf("chunk-0: %w", fmt.Errorf("get: %w", context.Canceled)))
	se.noteFailure(stats, 1, cutIfCut(fmt.Errorf("chunk-1: %w", io.ErrUnexpectedEOF), true))
	assert.Zero(t, stats.Canceled, "none before the context is cancelled")
	cancelled.Store(true)
	se.noteFailure(stats, 2, cutIfCut(fmt.Errorf("chunk-2: %w", io.ErrUnexpectedEOF), true))
	se.noteFailure(stats, 1, nil)
	assert.Equal(t, int64(6), stats.Failed)
	assert.Equal(t, int64(2), stats.Canceled)

	opErr := func(err error) error {
		return fmt.Errorf("S3 GetObject %q: %w", "chunk-0", &smithy.OperationError{ServiceID: "S3", OperationName: "GetObject",
			Err: err})
	}
	short := cutShortBody2646(t)
	cut := map[string]error{
		"the cancellation":                 fmt.Errorf("a.txt: %w", context.Canceled),
		"its GET cancelled":                cutGet(opErr(fmt.Errorf("canceled, %w", context.Canceled))),
		"a body cut":                       cutIfCut(fmt.Errorf("tar read of chunk %q: %w", "chunk-0", io.ErrUnexpectedEOF), true),
		"a body that ended short":          short.body,
		"a decode of it":                   short.decoded,
		"a tar read of it":                 short.tarred,
		"a digest of a cut body":           cutIfCut(&integrityError{errors.New("checksum mismatch for a.txt")}, true),
		"a check the cancellation stopped": &ManifestUncheckedError{Err: fmt.Errorf("HEAD chunk-0: %w", context.Canceled)},
	}
	for name, err := range cut {
		t.Run("cut: "+name, func(t *testing.T) {
			require.Error(t, err)
			stats := &RestoreStats{canceled: func() bool { return true }}
			se.noteFailure(stats, 1, err)
			assert.Equal(t, int64(1), stats.Canceled, "%v is the cancellation's", err)

			stats = &RestoreStats{canceled: func() bool { return false }}
			se.noteFailure(stats, 1, err)
			assert.Zero(t, stats.Canceled, "%v, with the context live, isn't", err)
		})
	}

	// The third to fifth rounds: a failure of the file's own never counts,
	// however the context stands, and whatever it is joined or wrapped with.
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	_, _, direct := se.writeDirectObject(strings.NewReader("ab"), &FileEntry{Path: "d.txt", Size: 3}, root, "d.txt", false)
	var framed bytes.Buffer
	tw := tar.NewWriter(&framed)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "f.txt", Mode: 0o644, Size: 3}))
	_, err = tw.Write([]byte("abc"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	_, frame := se.writeFrameFile(framed.Bytes(), 0, &FileEntry{Path: "f.txt", Size: 2, ArchiveOffset: 512, S3Key: "chunk-0"},
		root, ".")
	_, corrupt := io.ReadAll(zstdReader2646(t, strings.NewReader("cargoship-test 2646: not a zstd frame, at all")))
	_, badHeader := tar.NewReader(bytes.NewReader(bytes.Repeat([]byte("x"), 1024))).Next()
	apiErr := func(code string) error {
		return opErr(&smithy.GenericAPIError{Code: code, Message: "cargoship-test 2646"})
	}
	timeout := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	refusedPath := fmt.Errorf("%w %q: path escapes destination", errRefusingToRestore, "../a.txt")
	own := map[string]error{
		"a checksum mismatch":              &integrityError{errors.New("checksum mismatch for a.txt: stored object does not match manifest")},
		"a size mismatch":                  checkMemberSize(&tar.Header{Size: 1}, &FileEntry{Path: "a.txt", Size: 2}, "chunk-0"),
		"a whole object short of its size": truncatedObjectError("chunk-0", 1, 2),
		"a direct object's size":           direct,
		"a frame's tar header size":        frame,
		"not in its frame":                 fmt.Errorf("a.txt: %w in chunk-0 (truncated or mismatched chunk)", errNotInFrame),
		"a path refused":                   refusedPath,
		"a refusal as it is written": &aliasedWriteError{fmt.Errorf("%w a.txt: Windows opens that name as the 8.3 "+
			"short name of b.txt", errRefusingToRestore)},
		"a downgrade refused": fmt.Errorf("read chunk-0: %w", ErrManifestDowngrade),
		"its storage refused": fmt.Errorf("read chunk-0: %w", ErrDataStoredOver),
		"a check that failed": &ManifestUncheckedError{Err: errors.New("cargoship-test 2646: HEAD 503")},
		"one beside the cancellation": errors.Join(&integrityError{errors.New("frame checksum mismatch")},
			context.Canceled),
		"an S3 AccessDenied":                  cutGet(apiErr("AccessDenied")),
		"an S3 NoSuchKey":                     cutGet(fmt.Errorf("S3 GetObject %q: %w", "chunk-0", &s3types.NoSuchKey{})),
		"an S3 InvalidObjectState":            cutGet(fmt.Errorf("S3 GetObject %q: %w", "chunk-0", &s3types.InvalidObjectState{})),
		"an S3 error beside the cancellation": errors.Join(apiErr("AccessDenied"), context.Canceled),
		"a corrupt zstd frame":                fmt.Errorf("tar read of chunk %q: %w", "chunk-0", corrupt),
		"a bad tar header":                    fmt.Errorf("tar read of chunk %q: %w", "chunk-0", badHeader),
		"the safety limit":                    (&limitedBody{max: 1, what: "chunk object chunk-0"}).exceeded(),
		"a file not found":                    errors.New("a.txt: not found in manifest"),
		// The fifth round: a timeout is never the signal's, nor a body read
		// in full that tar finds truncated, nor a refusal of a cut read.
		"a deadline":                        fmt.Errorf("d.txt: %w", context.DeadlineExceeded),
		"its GET timed out":                 cutGet(opErr(fmt.Errorf("operation error: %w", context.DeadlineExceeded))),
		"its body timed out":                fmt.Errorf("read S3 body: %w", timeout),
		"a timeout beside the cancellation": errors.Join(timeout, context.Canceled),
		"a truncation read in full":         fmt.Errorf("tar read of chunk %q: %w", "chunk-0", io.ErrUnexpectedEOF),
		"a closed body, read in full":       fmt.Errorf("tar read of chunk %q: %v", "chunk-0", errors.New("http2: response body closed")),
		"a path refused, read cut":          cutIfCut(refusedPath, true),
		"its storage refused, read cut":     cutIfCut(fmt.Errorf("read chunk-0: %w", ErrDataStoredOver), true),
	}
	for name, err := range own {
		t.Run("own: "+name, func(t *testing.T) {
			require.Error(t, err)
			stats := &RestoreStats{canceled: func() bool { return true }}
			se.noteFailure(stats, 1, err)
			assert.Equal(t, int64(1), stats.Failed)
			assert.Zero(t, stats.Canceled, "%v is never the cancellation's", err)
		})
	}
}

// shortBody2646 is what a read of a chunk whose body ends, cleanly, short of
// the size the manifest records gives (openChunkStream's limitedBody), as a
// GET a cancellation cut can: read as it is, decoded, and read as a tar,
// each holding the body's cut, as the decoder and tar pass it up (s3Body,
// the sixth round).
type shortBody2646 struct{ body, decoded, tarred error }

// cutShortBody2646 reads a chunk whose body ends halfway, cleanly, through
// openChunkStream, as it is, decoded, and as a tar.
func cutShortBody2646(t *testing.T) shortBody2646 {
	t.Helper()
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	a := framedFile{"a.txt", bytes.Repeat([]byte("cargoship-test 2646 short|"), 4<<10)}
	object := plainTarZst(t, []framedFile{a})
	m := framedManifest(key, []framedFile{a}, nil, nil)
	sum := sha256.Sum256(object) // with a checksum, its size is trusted
	m.Chunks[0].Checksum, m.Chunks[0].CompressedSize = hex.EncodeToString(sum[:]), int64(len(object))
	se := NewSelectiveExtractor(m, &halfBody2646{object: object}, 0)
	read := func(as func(io.Reader) io.Reader) error {
		body, _, err := se.openChunkStream(restoreCtx(t), key)
		require.NoError(t, err)
		defer func() { _ = body.Close() }()
		_, err = io.ReadAll(as(body))
		require.Error(t, err)
		return err
	}
	var s shortBody2646
	s.body = read(func(r io.Reader) io.Reader { return r })
	s.decoded = read(func(r io.Reader) io.Reader { return zstdReader2646(t, r) })
	s.tarred = read(func(r io.Reader) io.Reader { return &tarRead2646{tr: tar.NewReader(zstdReader2646(t, r))} })
	return s
}

// tarRead2646 reads the first member of a tar.
type tarRead2646 struct {
	tr   *tar.Reader
	next bool
}

func (r *tarRead2646) Read(p []byte) (int, error) {
	if !r.next {
		if _, err := r.tr.Next(); err != nil {
			return 0, err
		}
		r.next = true
	}
	return r.tr.Read(p)
}

// halfBody2646 is a ChunkDownloader that serves the first half of object,
// then ends the body cleanly, with no size reported.
type halfBody2646 struct{ object []byte }

func (d *halfBody2646) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(d.object[:len(d.object)/2]))}, nil
}

// zstdReader2646 is a zstd decoder of r.
func zstdReader2646(t *testing.T, r io.Reader) io.Reader {
	t.Helper()
	d, err := zstd.NewReader(r)
	require.NoError(t, err)
	t.Cleanup(d.Close)
	return d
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
