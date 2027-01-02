package manifest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVerifyFiles_DirectResultsInManifestOrder pins what VerifyFiles reports
// for a manifest whose files are their own objects, beside one chunk whose
// object is gone, entry by entry and in order, so #3009's index of the entries
// by key changes how they are found and nothing of what is reported:
//   - a file whose object holds other bytes, and one whose object is gone;
//   - a duplicate of a stored file, and a duplicate that is the only entry
//     naming its object (#1617);
//   - the files of a chunk whose object is gone, each taking its failure
//     once (#1113), interleaved in the manifest with the direct files.
func TestVerifyFiles_DirectResultsInManifestOrder(t *testing.T) {
	a, b, c := []byte("contents of a"), []byte("contents of b, longer"), []byte("contents of c")
	dl := &fakeDownloader{objects: map[string][]byte{
		"pfx/obj-a": a, "pfx/obj-b": []byte("not the bytes of b"), "pfx/obj-c": c,
	}}
	m := directManifest([]FileEntry{
		{Path: "a.txt", S3Key: "obj-a", Size: int64(len(a)), Checksum: sha256hex(a), ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: "in-chunk-1.txt", S3Key: "chunk-0.tar.zst", ChunkID: 0, Size: 1},
		{Path: "b.txt", S3Key: "obj-b", Size: int64(len(b)), Checksum: sha256hex(b), ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: "gone.txt", S3Key: "obj-gone", Size: 4, Checksum: sha256hex([]byte("gone")), ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: "dup-of-a.txt", S3Key: "obj-a", Size: int64(len(a)), Checksum: sha256hex(a), IsDuplicate: true, Mode: new(uint32(0o644))},
		{Path: "in-chunk-2.txt", S3Key: "chunk-0.tar.zst", ChunkID: 0, Size: 1},
		{Path: "only-dup-c.txt", S3Key: "obj-c", Size: int64(len(c)), Checksum: sha256hex(c), IsDuplicate: true, Mode: new(uint32(0o644))},
		{Path: "c-twin.txt", S3Key: "obj-c2", Size: int64(len(c)), Checksum: sha256hex(c), ObjectETag: "e", Mode: new(uint32(0o644))},
	})
	m.Chunks = []ChunkEntry{{ID: 0, S3Key: "chunk-0.tar.zst", FileCount: 2}}
	dl.objects["pfx/obj-c2"] = c

	res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
	require.NoError(t, err)
	type row struct {
		Path   string
		Status ChunkVerifyStatus
	}
	var got []row
	for _, f := range res.Files {
		got = append(got, row{f.Path, f.Status})
	}
	// The order is the order of the objects' keys, sorted, then, for one
	// key, the manifest's; then the duplicates.
	assert.Equal(t, []row{
		{"in-chunk-1.txt", ChunkVerifyMissing},
		{"in-chunk-2.txt", ChunkVerifyMissing},
		{"a.txt", ChunkVerifyOK},
		{"b.txt", ChunkVerifyMismatch},
		{"c-twin.txt", ChunkVerifyOK},
		{"gone.txt", ChunkVerifyMissing},
		{"dup-of-a.txt", ChunkVerifyOK},
		{"only-dup-c.txt", ChunkVerifyOK},
	}, got)
	assert.Equal(t, 8, res.TotalFiles, "the duplicates counted too")
}

// directFiles3009 is a manifest of n direct files, each its own object of
// fakeDownloader dl.
func directFiles3009(n int) (*Manifest, *fakeDownloader) {
	dl := &fakeDownloader{objects: make(map[string][]byte, n)}
	files := make([]FileEntry, n)
	for i := range files {
		key := fmt.Sprintf("obj-%07d", i)
		body := []byte(key)
		dl.objects["pfx/"+key] = body
		files[i] = FileEntry{Path: key + ".txt", S3Key: key, Size: int64(len(body)), Checksum: sha256hex(body), ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	return directManifest(files), dl
}

// TestVerifyFiles_DirectIsLinearInItsFiles pins #3009: for each object of a
// direct upload, VerifyFiles looked through every file entry for the ones it
// holds, which is quadratic in the number of files: 20,000 files took 1.0 s
// where 5,000 took 83 ms, and 100,000 didn't finish in 20 s, the bound here.
// With the index of the entries by key, 100,000 take about 0.35 s, and
// 20,000 about 55 ms (BenchmarkVerifyFiles_Direct), so the bound is about 60
// times that. It is a context deadline, which VerifyFiles checks at each
// object.
func TestVerifyFiles_DirectIsLinearInItsFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("verifies 100,000 objects")
	}
	const n = 100_000
	m, dl := directFiles3009(n)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	res, err := NewDeepVerifier(m, dl).VerifyFiles(ctx)
	took := time.Since(start)
	require.NoError(t, err, "%d direct files verified in %s", n, took)
	t.Logf("%d direct files verified in %s", n, took)
	assert.Equal(t, n, res.OK)
	assert.True(t, res.Passed())
}

// BenchmarkVerifyFiles_Direct measures VerifyFiles of a direct upload of
// 20,000 files (#3009).
func BenchmarkVerifyFiles_Direct(b *testing.B) {
	m, dl := directFiles3009(20_000)
	for b.Loop() {
		res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
		if err != nil || !res.Passed() {
			b.Fatalf("verify: %v %+v", err, res)
		}
	}
}
