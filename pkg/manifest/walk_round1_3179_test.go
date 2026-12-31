package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// zstdOf is raw, a tar stream, compressed as a .tar.zst chunk.
func zstdOf(t *testing.T, raw []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	zw, err := zstd.NewWriter(&out)
	require.NoError(t, err)
	_, err = zw.Write(raw)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return out.Bytes()
}

// tarMember writes f to tw as a regular file.
func tarMember(t *testing.T, tw *tar.Writer, f framedFile) {
	t.Helper()
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.content)),
		Typeflag: tar.TypeReg}))
	_, err := tw.Write(f.content)
	require.NoError(t, err)
	require.NoError(t, tw.Flush())
}

// checksumOf is the hex SHA-256 of b, as a manifest records a checksum.
func checksumOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// doubtingChunk is a .tar.zst chunk of data/a.txt, b, c and d, and the
// manifest of them. b's header, of type typeflag, claims none of b's bytes,
// which are a tar of the tree, as the manifest records b's size: a header
// for data/c.txt, of c's size and other bytes. Only d records its checksum,
// and the chunk none (from before #271), so nothing else proves a file.
func doubtingChunk(t *testing.T, typeflag byte) ([]byte, *Manifest, []framedFile) {
	t.Helper()
	a := framedFile{"data/a.txt", []byte("cargoship-test 3179 a, before the member")}
	c := framedFile{"data/c.txt", []byte("cargoship-test 3179 c, the file itself")}
	notC := framedFile{"data/c.txt", []byte("cargoship-test 3179 X, in the member b")}
	d := framedFile{"data/d.txt", []byte("cargoship-test 3179 d, which records its checksum")}
	require.Len(t, notC.content, len(c.content), "the header inside the member gives c's size")

	var inner bytes.Buffer // a tar of the tree, with no end of archive
	tarMember(t, tar.NewWriter(&inner), notC)
	b := framedFile{"data/b.txt", inner.Bytes()}

	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	tarMember(t, tw, a)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: b.name, Mode: 0o644, Size: 0, Typeflag: typeflag}))
	require.NoError(t, tw.Flush())
	raw.Write(b.content) // under b's header, which claims none of it
	tarMember(t, tw, c)
	tarMember(t, tw, d)
	require.NoError(t, tw.Close())

	files := []framedFile{a, b, c, d}
	m := framedManifest(walkKey, files, nil, nil)
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256 // the chunk records no checksum: it can't prove a file
	m.Files[3].Checksum = checksumOf(d.content)
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), 1
	return zstdOf(t, raw.Bytes()), m, files
}

// TestBatchRestore_PastAMemberOfTheWrongSizeOnlyProvedFilesAreRestored pins
// the #3179 review, round 1, 1. A member whose header's size disagrees with
// the manifest fails alone (#3165), and the tar reader then skips it by that
// size: the header the walk just doubted. Here the header's size is the
// corrupt part (0, where the member is a tar of the tree, as the manifest
// records its size), so the skip lands inside the member, on a header for
// data/c.txt, of c's size and other bytes. c records no checksum (#548), and
// the chunk none either (from before #271), so nothing proves them, and they
// were restored as c. Now c fails, named with the member that broke the
// walk's trust, and d, which records its checksum, is still restored.
func TestBatchRestore_PastAMemberOfTheWrongSizeOnlyProvedFilesAreRestored(t *testing.T) {
	object, m, files := doubtingChunk(t, tar.TypeReg)
	a, b, c, d := files[0], files[1], files[2], files[3]
	stats, dest := walkRestore(t, m, object, a.name, b.name, c.name, d.name)
	assert.Equal(t, int64(2), stats.Restored, "a and d are restored: %v", stats.Errors)
	assert.Equal(t, int64(2), stats.Failed, "b and c fail: %v", stats.Errors)
	require.Len(t, stats.Errors, 2, "%v", stats.Errors)
	assert.Contains(t, stats.Errors[0], `data/b.txt in chunk "`+walkKey+`": the archive holds 0 bytes`)
	assert.Equal(t, `data/c.txt: not restored: data/b.txt's size in chunk "`+walkKey+`" disagreed with the manifest, `+
		"so what follows can't be trusted", stats.Errors[1])
	assertRestored(t, dest, a, d)
	assertAbsent(t, dest, b.name, c.name)
	noTempFiles(t, filepath.Join(dest, "data"))
}

// TestBatchRestore_TheDuplicatesOfAnOriginalThatFailsItsChecksumFailWithIt
// pins the #3179 review, round 1, 2, of an original whose member, read in
// full, doesn't match its checksum: it failed alone (#3165), before its
// duplicate was matched, and the duplicate was then said to be missing from
// the chunk. It is of the content the original records, so it fails with it,
// named, and the chunk's other file is restored.
func TestBatchRestore_TheDuplicatesOfAnOriginalThatFailsItsChecksumFailWithIt(t *testing.T) {
	shared := bytes.Repeat([]byte("cargoship-test 3179 shared "), 100)
	stored := bytes.Repeat([]byte("cargoship-test 3179 SHARED "), 100) // what the chunk holds for it
	other := []byte("cargoship-test 3179 the chunk's other file")
	object := plainTarZst(t, []framedFile{{dedupOrig, stored}, {dedupOther, other}})
	m := framedManifest(walkKey, []framedFile{{dedupOrig, shared}, {dedupOther, other}}, nil, nil)
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	m.Chunks[0].Checksum = checksumOf(object) // which proves dedupOther, which records none
	m.Files[0].Checksum = checksumOf(shared)
	m.Files = append(m.Files, FileEntry{Path: dedupDup, Size: int64(len(shared)), S3Key: walkKey, IsDuplicate: true,
		DuplicateOfHash: checksumOf(shared), Checksum: checksumOf(shared), OriginalS3Key: walkKey})
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), 1

	stats, dest := walkRestore(t, m, object, dedupOrig, dedupOther, dedupDup)
	assert.Equal(t, int64(1), stats.Restored, "the other file is restored: %v", stats.Errors)
	assert.Equal(t, int64(2), stats.Failed, "%v", stats.Errors)
	require.Len(t, stats.Errors, 2, "%v", stats.Errors)
	assert.Contains(t, stats.Errors[0], "checksum mismatch for "+dedupOrig)
	assert.True(t, strings.HasPrefix(stats.Errors[1], dedupDup+": same content as "+dedupOrig+", which failed: "+
		"checksum mismatch for "+dedupOrig), stats.Errors[1])
	for _, e := range stats.Errors {
		assert.NotContains(t, e, "missing from chunk")
	}
	assertRestored(t, dest, framedFile{dedupOther, other})
	assertAbsent(t, dest, dedupOrig, dedupDup)
}

// obstructingDownloader is d, which makes a directory at at, or a file with
// file, once, as the restore fetches its first object: after the restore's
// check of the destination, as another process may.
type obstructingDownloader struct {
	d    S3Downloader
	at   string
	file bool
	once sync.Once
	err  error
}

// GetObject makes the directory, then gets the object from d.
func (o *obstructingDownloader) GetObject(ctx context.Context, in *s3.GetObjectInput,
	opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	o.once.Do(func() {
		if !o.file {
			o.err = os.MkdirAll(o.at, 0o700)
			return
		}
		if o.err = os.MkdirAll(filepath.Dir(o.at), 0o700); o.err == nil {
			o.err = os.WriteFile(o.at, []byte("cargoship-test 3179 a file in the way"), 0o600)
		}
	})
	if o.err != nil {
		return nil, o.err
	}
	return o.d.GetObject(ctx, in, opts...)
}

// TestBatchRestore_AnOriginalRefusedForItsPathStillGivesItsDuplicates pins
// the #3179 review, round 1, 2, of an original refused for what is at its
// path, before its member is read: a directory made there after the
// restore's check of the destination. The refusal stopped the walk, and
// the duplicate and the chunk's other file failed with it. It fails alone
// now, and its member, whose bytes may be fine, is spooled for the
// duplicate, which its content hash proves, as for an original not asked
// for.
func TestBatchRestore_AnOriginalRefusedForItsPathStillGivesItsDuplicates(t *testing.T) {
	fx := newDedupFixture(t, false)
	dest := t.TempDir()
	dl := &obstructingDownloader{d: &rangeDownloader{object: fx.object, honorRange: true},
		at: filepath.Join(dest, filepath.FromSlash(dedupOrig))}
	stats, err := NewSelectiveExtractor(fx.m, dl, 0).SetVerify(true).
		BatchRestore(restoreCtx(t), []string{dedupOrig, dedupOther, dedupDup}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(2), stats.Restored, "the duplicate and the other file are restored: %v", stats.Errors)
	assert.Equal(t, int64(1), stats.Failed, "%v", stats.Errors)
	require.Len(t, stats.Errors, 1, "%v", stats.Errors)
	assert.Contains(t, stats.Errors[0], "refusing to restore "+dedupOrig+": destination path is a directory")
	got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(dedupDup)))
	require.NoError(t, err)
	assert.Equal(t, fx.shared, got, "the duplicate holds the original's bytes")
	_, err = os.Stat(filepath.Join(dest, filepath.FromSlash(dedupOther)))
	assert.NoError(t, err, "the chunk's other file is restored")
	for _, dir := range []string{dest, filepath.Join(dest, "b"), filepath.Join(dest, "c")} {
		noTempFiles(t, dir)
	}
}

// stoppedWalkChunk is a .tar.zst chunk of files under dir: a file, then one
// whose header claims far more bytes than the stream holds (#985), then n
// files inside what it claims, which a walk that skips it never reaches. It
// returns the chunk and its files, in order.
func stoppedWalkChunk(t *testing.T, dir string, n int) ([]byte, []framedFile) {
	t.Helper()
	file := func(i int) framedFile {
		return framedFile{fmt.Sprintf("%s/f%02d.txt", dir, i), []byte(fmt.Sprintf("cargoship-test 3179 %s %02d", dir, i))}
	}
	files := []framedFile{file(0), {dir + "/bad.txt", []byte("cargoship-test 3179 the header claims 1 TiB")}}
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	tarMember(t, tw, files[0])
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: files[1].name, Mode: 0o644, Size: 1 << 40, Typeflag: tar.TypeReg}))
	raw.Write(files[1].content)
	raw.Write(make([]byte, 512-len(files[1].content)%512))
	var rest bytes.Buffer
	rw := tar.NewWriter(&rest)
	for i := 1; i <= n; i++ {
		files = append(files, file(i))
		tarMember(t, rw, files[len(files)-1])
	}
	require.NoError(t, rw.Close())
	raw.Write(rest.Bytes())
	return zstdOf(t, raw.Bytes()), files
}

// TestBatchRestore_AStoppedWalkTakesOneErrorEntry pins the #3179 review,
// round 1, 3. A walk a broken stream stops recorded one entry of
// RestoreStats.Errors for each file it left (#3165), so one such chunk
// filled the entries' cap (maxRecordedErrors), and another chunk's failure,
// a second broken chunk's or a GET that fails, was never recorded: the user
// didn't learn why those files failed. A stopped walk records one entry
// now, with its cause, the count of the files it left, and a few of their
// names. Failed still counts every file.
func TestBatchRestore_AStoppedWalkTakesOneErrorEntry(t *testing.T) {
	const left = 25 // each, more than the cap
	keys := []string{"chunk-0.tar.zst", "chunk-1.tar.zst"}
	const gone = "chunk-2.tar.zst" // its GET fails
	objects := map[string][]byte{}
	m := &Manifest{Version: ManifestVersion, UploadID: "20261231-3179", Bucket: "test-bucket", Prefix: "backups",
		Region: "us-east-1", CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256}
	var targets []string
	add := func(id int, key string, files []framedFile) {
		m.Chunks = append(m.Chunks, ChunkEntry{ID: id, S3Key: key, FileCount: len(files), CreatedAt: time.Now(),
			UploadedAt: time.Now()})
		for _, f := range files {
			m.Chunks[id].FilePaths = append(m.Chunks[id].FilePaths, f.name)
			m.Files = append(m.Files, FileEntry{Path: f.name, Size: int64(len(f.content)), ModTime: time.Now(),
				ChunkID: id, S3Key: key, Checksum: checksumOf(f.content)})
			targets = append(targets, f.name)
		}
	}
	for i, key := range keys {
		object, files := stoppedWalkChunk(t, strings.TrimSuffix(key, ".tar.zst"), left)
		objects[m.Prefix+"/"+key] = object
		add(i, key, files)
	}
	add(2, gone, []framedFile{{"chunk-2/f00.txt", []byte("cargoship-test 3179 a file of the chunk that is gone")}})
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), len(m.Chunks)

	stats, err := NewSelectiveExtractor(m, &fakeDownloader{objects: objects}, 0).SetVerify(true).
		BatchRestore(restoreCtx(t), targets, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(2), stats.Restored, "each broken chunk's first file: %v", stats.Errors)
	assert.Equal(t, int64(2*(1+left)+1), stats.Failed, "every other file is counted")
	assert.Zero(t, stats.FailedUnnamed(len(stats.Errors)), "each failed file has its reason: %v", stats.Errors)
	require.Len(t, stats.Errors, 5, "each chunk's bad file, each stopped walk, and the GET: %v", stats.Errors)
	joined := strings.Join(stats.Errors, "\n")
	for _, key := range keys {
		dir := strings.TrimSuffix(key, ".tar.zst")
		assert.Contains(t, joined, dir+`/bad.txt in chunk "`+key+`": the archive holds 1099511627776 bytes`)
		assert.Contains(t, joined, fmt.Sprintf(`tar read of chunk %q: unexpected EOF: %d file(s) not restored, among `+
			"them %s/f01.txt, %s/f02.txt, %s/f03.txt", key, left, dir, dir, dir))
	}
	assert.Contains(t, joined, "NoSuchKey: "+m.Prefix+"/"+gone, "the GET's failure is recorded too")
}
