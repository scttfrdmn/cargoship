package manifest

import (
	"archive/tar"
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_AMemberOfTheWrongShapeStopsAWalkNothingProves pins the
// #3179 review, round 3. A wanted member whose header disagrees with the
// manifest, in its size or its type, may have desynced the stream: the tar
// reader skips it by that header. In a chunk where nothing proves every
// file, as here (only d records its checksum, and the chunk none, from
// before #271), a file past it could then be restored with another's
// bytes. Round 2 failed alone each unproved file past such a member, which
// took a check of members not asked for too. The walk stops there now, as
// it did before #3165, in one entry that names the files it left, b among
// them, and a, before it, is restored.
func TestBatchRestore_AMemberOfTheWrongShapeStopsAWalkNothingProves(t *testing.T) {
	for _, tc := range []struct {
		name     string
		typeflag byte
		why      string
	}{
		{"its size", tar.TypeReg, `data/b.txt in chunk "` + walkKey + `": the archive holds 0 bytes but the manifest records`},
		{"its type", tar.TypeDir, `data/b.txt in chunk "` + walkKey + `": its member is of tar type "5", not a regular file`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			object, m, files := doubtingChunk(t, tc.typeflag)
			a, b, c, d := files[0], files[1], files[2], files[3]
			stats, dest := walkRestore(t, m, object, a.name, b.name, c.name, d.name)
			assert.Equal(t, int64(1), stats.Restored, "a, before b, is restored: %v", stats.Errors)
			assert.Equal(t, int64(3), stats.Failed, "%v", stats.Errors)
			require.Len(t, stats.Errors, 1, "one entry for the stopped walk: %v", stats.Errors)
			assert.True(t, strings.HasPrefix(stats.Errors[0], tc.why), stats.Errors[0])
			assert.True(t, strings.HasSuffix(stats.Errors[0], ": 3 file(s) not restored: data/b.txt, data/c.txt, "+
				"data/d.txt"), stats.Errors[0])
			assertRestored(t, dest, a)
			assertAbsent(t, dest, b.name, c.name, d.name)
			noTempFiles(t, dest+"/data")
		})
	}
}

// TestBatchRestore_PastADesyncAHeldFileFailsItsChunksProof pins the rule
// round 3 rests on: in a chunk whose proof covers every file it doesn't
// check by its own checksum, a member of the wrong size fails alone, and a
// desync it causes can only make the files past it fail their proof,
// loudly. Here b's stored header claims none of its bytes, a tar of the
// tree, so the walk past it finds a header for c, of c's size and other
// bytes. c, which records no checksum, is held for the chunk's proof, which
// the stored chunk fails, so c is discarded, never published, as a is.
func TestBatchRestore_PastADesyncAHeldFileFailsItsChunksProof(t *testing.T) {
	object, m, files := doubtingChunk(t, tar.TypeReg)
	a, b, c, d := files[0], files[1], files[2], files[3]
	m.Chunks[0].Checksum = checksumOf(plainTarZst(t, files)) // the chunk as it was uploaded
	stats, dest := walkRestore(t, m, object, a.name, b.name, c.name, d.name)
	assert.Equal(t, int64(1), stats.Restored, "d, which records its checksum: %v", stats.Errors)
	assert.Equal(t, int64(3), stats.Failed, "%v", stats.Errors)
	require.Len(t, stats.Errors, 2, "%v", stats.Errors)
	assert.Contains(t, stats.Errors[0], `data/b.txt in chunk "`+walkKey+`": the archive holds 0 bytes`)
	assert.Contains(t, stats.Errors[1], `chunk checksum mismatch in "`+walkKey+`"`)
	assert.Contains(t, stats.Errors[1], "2 file(s) not restored: data/a.txt, data/c.txt")
	assertRestored(t, dest, d)
	assertAbsent(t, dest, a.name, b.name, c.name)
	noTempFiles(t, dest+"/data")
}

// TestBatchRestore_AChecksumMismatchFailsAloneInAChunkNothingProves pins
// that the walk round 3 stops at a member of the wrong shape goes on past
// one whose checksum doesn't match: its size and type are right, so the
// stream is in sync. Nothing proves a, and the chunk records no checksum,
// so the chunk isn't one whose every file is proved.
func TestBatchRestore_AChecksumMismatchFailsAloneInAChunkNothingProves(t *testing.T) {
	object := plainTarZst(t, walkFiles)
	m := walkManifest(object, true)
	m.Chunks[0].Checksum = "" // from before #271: it proves nothing
	m.Files[1].Checksum = strings.Repeat("0", 64)
	stats, dest := walkRestore(t, m, object, "data/a.txt", "data/b.txt", "data/c.txt")
	assert.Equal(t, int64(2), stats.Restored, "a and c are restored: %v", stats.Errors)
	assert.Equal(t, int64(1), stats.Failed, "%v", stats.Errors)
	require.Len(t, stats.Errors, 1, "%v", stats.Errors)
	assert.Contains(t, stats.Errors[0], `checksum mismatch for data/b.txt in chunk "`+walkKey+`"`)
	assertRestored(t, dest, walkFiles[0], walkFiles[2])
	assertAbsent(t, dest, "data/b.txt")
}

// TestBatchRestore_AWantedMemberOfAnotherTypeFailsAlone pins the #3179
// review, round 3, finding 4. A wanted member whose header is of a type with
// no data, here a directory's, of the size the manifest records, was read
// for that size, which the tar reader gives none of: "truncated archive",
// a read error, which stopped the walk. It is a member that doesn't match
// the manifest now, and in a chunk whose every file records its checksum,
// it fails alone, and the walk goes on.
func TestBatchRestore_AWantedMemberOfAnotherTypeFailsAlone(t *testing.T) {
	a, b, c := walkFiles[0], walkFiles[1], walkFiles[2]
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	tarMember(t, tw, a)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: b.name, Mode: 0o755, Size: int64(len(b.content)),
		Typeflag: tar.TypeDir})) // a header with no data, whatever size it claims
	require.NoError(t, tw.Flush())
	tarMember(t, tw, c)
	require.NoError(t, tw.Close())
	object := zstdOf(t, raw.Bytes())
	m := walkManifest(object, false)

	stats, dest := walkRestore(t, m, object, a.name, b.name, c.name)
	assert.Equal(t, int64(2), stats.Restored, "a and c are restored: %v", stats.Errors)
	assert.Equal(t, int64(1), stats.Failed, "%v", stats.Errors)
	require.Len(t, stats.Errors, 1, "%v", stats.Errors)
	assert.Equal(t, fmt.Sprintf(`data/b.txt in chunk %q: its member is of tar type "5", not a regular file, as the `+
		"manifest records it (the chunk is corrupt)", walkKey), stats.Errors[0])
	assertRestored(t, dest, a, c)
	assertAbsent(t, dest, b.name)
	noTempFiles(t, dest+"/data")
}
