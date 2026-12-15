package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRecheckStored_ARewriteAfterTheReReadIsStoredAgain_2369 pins the #2369
// review's first finding. The re-read ran before the scan and recorded only
// that a file's bytes matched, and the skip, much later, compared the size
// and modification time the scan found. So a file rewritten after the re-read
// reached it, at its size and with its mtime set back, was skipped with the
// bytes the interrupted run stored: in place, or replaced by a rename over
// it, as rsync --times and an editor's atomic save do. The re-read now
// records the identity and status change time of the file it read, and the
// skip requires the file the scan found to be that one, unchanged since: a
// rename gives it another identity, and an in-place rewrite another status
// change time (but on Windows, where CargoShip reads none: #2418).
func TestRecheckStored_ARewriteAfterTheReReadIsStoredAgain_2369(t *testing.T) {
	old := []byte("cargoship-test 2369 the bytes the interrupted run stored\n")
	other := []byte("cargoship-test 2369 rewritten after the re-read, same len\n")[:len(old)]
	mtime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	const chunkKey = "uploads/u/shard-0/chunk-1.tar.zst"
	const directKey = "pfx/uploads/u/files/f.dat"

	for _, mode := range []string{"chunked", "direct"} {
		for _, tc := range []struct {
			name    string
			rewrite func(t *testing.T, path string)
			skipped bool
		}{
			{"unchanged", func(*testing.T, string) {}, true},
			{"rewritten in place", func(t *testing.T, path string) {
				if statusChangeTime(statOf(t, path)).IsZero() {
					t.Skip("no status change time on this platform: an in-place rewrite that sets the mtime back isn't seen")
				}
				writeBytes(other)(t, path)
				require.NoError(t, os.Chtimes(path, mtime, mtime))
			}, false},
			{"replaced by a rename over it", func(t *testing.T, path string) {
				tmp := path + ".tmp"
				writeBytes(other)(t, tmp)
				require.NoError(t, os.Chtimes(tmp, mtime, mtime))
				require.NoError(t, os.Rename(tmp, path))
			}, false},
		} {
			t.Run(mode+", "+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "f.dat")
				writeBytes(old)(t, path)
				require.NoError(t, os.Chtimes(path, mtime, mtime))
				mode0600 := uint32(0o600)
				e := manifest.FileEntry{Path: filepath.ToSlash(path), Size: int64(len(old)), ModTime: mtime,
					S3Key: chunkKey, Checksum: sha256Hex(old)}
				if mode == "direct" {
					e.S3Key, e.Mode = directKey, &mode0600
				}
				p := recheckPipeline(dir, e)
				p.config.Quiet, p.config.S3Prefix, p.config.UploadID = true, "pfx", "u"
				p.resumeIdx = quickRelists(p.resumeIdx)
				ctx := context.Background()
				p.recheckStored(ctx, newSMBMounts())
				require.True(t, p.resumeIdx.unchanged(e, identityOf(t, path)), "the re-read finds the stored bytes")

				// After the re-read reached it: the scan finds the file as it is
				// now, with its size, its mtime set back, and its identity.
				tc.rewrite(t, path)
				now := statOf(t, path)
				require.Equal(t, e.Size, now.Size())
				require.True(t, now.ModTime().Equal(mtime))
				f := chunking.File{Path: e.Path, Size: now.Size(), ModTime: now.ModTime(),
					Metadata: map[string]string{sourceIDKey: identityOf(t, path)}}

				var skipped bool
				var err error
				if mode == "direct" {
					s3 := &writeOnlyS3{sizes: map[string]int64{directKey: e.Size}}
					skipped, err = p.directFileStored(ctx, f, directKey, s3, "b")
				} else {
					s3 := &writeOnlyS3{sizes: map[string]int64{objectKeyFor("pfx", chunkKey): 100}}
					skipped, err = p.alreadyStored(ctx, &Job{Chunk: chunking.Chunk{Files: []chunking.File{f}}}, s3, "b", "pfx")
				}
				require.NoError(t, err)
				assert.Equal(t, tc.skipped, skipped, "the resume skips the file, keeping the bytes the interrupted run stored")
			})
		}
	}
}

func statOf(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info
}

// identityOf is the identity the scan records for the file at path.
func identityOf(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	id, err := openedIdentity(f, newSMBMounts())
	require.NoError(t, err)
	return id
}
