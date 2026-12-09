package manifest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// aliasRefusal is how a restore refuses a stored LONGFI~1.TXT where
// LongFileName.txt is, as its 8.3 short name (#2071 step 3).
const aliasRefusal = `refusing to restore LONGFI~1.TXT: Windows opens that name as the 8.3 short name of ` +
	`"LongFileName.txt" in its directory, which the restore would replace`

// shortNameChunk is an upload of a file named LONGFI~1.TXT and other.txt,
// from a Linux or macOS source, in one chunk, and a client that serves it.
// LONGFI~1.TXT is stored first, so a refusal of it found as the chunk is
// written must leave the stream going for other.txt.
func shortNameChunk(t *testing.T) (*Manifest, *mockS3Client) {
	t.Helper()
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files: []FileEntry{{Path: "/src/LONGFI~1.TXT", Size: 128, S3Key: key},
			{Path: "/src/other.txt", Size: 128, S3Key: key}}}
	return m, &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
}

// aliasOf reports whether dest's volume opens LONGFI~1.TXT as the
// LongFileName.txt there: whether it gave it that 8.3 short name.
func aliasOf(t *testing.T, dest string) bool {
	t.Helper()
	long, err := os.Stat(filepath.Join(dest, "LongFileName.txt"))
	require.NoError(t, err)
	short, err := os.Stat(filepath.Join(dest, "LONGFI~1.TXT"))
	return err == nil && os.SameFile(long, short)
}

// TestBatchRestore_AShortNameOverAFileThereUnderEachPolicy pins #2105
// items 2 and 3. On a volume that gave LongFileName.txt the alias
// LONGFI~1.TXT, a stored LONGFI~1.TXT was taken for a file of that name
// already there. --skip-existing counted it kept, though no such file is
// there, and the default policy refused the restore, saying LONGFI~1.TXT
// already exists. It fails now under each, as under --overwrite (#2071),
// with the name of the file the alias opens, and that file is kept. The
// rest restores. Where the name opens no other file, both restore.
func TestBatchRestore_AShortNameOverAFileThereUnderEachPolicy(t *testing.T) {
	for _, policy := range []struct {
		name   string
		policy ExistingFilePolicy
	}{{"skip existing", ExistingSkip}, {"the default", ExistingRefuse}} {
		t.Run(policy.name, func(t *testing.T) {
			m, client := shortNameChunk(t)
			dest := t.TempDir()
			there := filepath.Join(dest, "LongFileName.txt")
			require.NoError(t, os.WriteFile(there, []byte("the file there"), 0o600))
			aliased := aliasOf(t, dest)
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			stats, err := NewSelectiveExtractor(m, client, 0).SetExisting(policy.policy).BatchRestore(ctx,
				[]string{"/src/other.txt", "/src/LONGFI~1.TXT"}, dest)
			require.NoError(t, err, "nothing at the destination is named LONGFI~1.TXT")
			if !aliased {
				assert.Equal(t, int64(2), stats.Restored, "the name opens no other file: %v", stats.Errors)
				return
			}
			assert.Zero(t, stats.Skipped, "no file of that name is there to keep")
			assert.Equal(t, int64(1), stats.Restored, "other.txt: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed)
			require.Len(t, stats.Errors, 1)
			assert.Contains(t, stats.Errors[0], aliasRefusal)
			got, rerr := os.ReadFile(there)
			require.NoError(t, rerr)
			assert.Equal(t, "the file there", string(got), "the file there is kept")
		})
	}
}

// writerS3 serves its chunks as mockS3Client does, and runs during each
// GetObject first: another process writing to the destination while the
// restore runs, after it has checked what is there.
type writerS3 struct {
	*mockS3Client
	during func()
}

func (w *writerS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	w.during()
	return w.mockS3Client.GetObject(ctx, in, opts...)
}

// TestBatchRestore_AShortNameOfAFileMadeDuringTheRestore pins #2105 item 4.
// Another process created LongFileName.txt at the destination after the
// restore checked it (#2071 step 3), and the volume gave it the alias
// LONGFI~1.TXT. The stored LONGFI~1.TXT then replaced it, through that
// alias. Each name of that form is checked again as its file is written: the
// file fails now with the name of the one it opens, which is kept, and the
// rest of its chunk restores.
func TestBatchRestore_AShortNameOfAFileMadeDuringTheRestore(t *testing.T) {
	m, client := shortNameChunk(t)
	dest := t.TempDir()
	there := filepath.Join(dest, "LongFileName.txt")
	var aliased bool
	writer := &writerS3{mockS3Client: client, during: func() { // on a restore goroutine: no FailNow
		assert.NoError(t, os.WriteFile(there, []byte("another process's file"), 0o600))
		long, lerr := os.Stat(there)
		short, serr := os.Stat(filepath.Join(dest, "LONGFI~1.TXT"))
		aliased = lerr == nil && serr == nil && os.SameFile(long, short)
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	stats, err := NewSelectiveExtractor(m, writer, 0).BatchRestore(ctx, []string{"/src/other.txt", "/src/LONGFI~1.TXT"}, dest)
	require.NoError(t, err)
	got, rerr := os.ReadFile(there)
	require.NoError(t, rerr)
	assert.Equal(t, "another process's file", string(got), "the other process's file is kept")
	if !aliased {
		assert.Equal(t, int64(2), stats.Restored, "the name opens no other file: %v", stats.Errors)
		return
	}
	assert.Equal(t, int64(1), stats.Restored, "other.txt: %v", stats.Errors)
	assert.Equal(t, int64(1), stats.Failed)
	require.Len(t, stats.Errors, 1)
	assert.Contains(t, stats.Errors[0], aliasRefusal)
}

// TestBatchRestore_NothingIsWrittenThroughAMountPoint pins what #2105 item 5
// rests on. A volume mounted in a directory under the destination is a
// reparse point there (IO_REPARSE_TAG_MOUNT_POINT), as a junction is, and
// os.Root opens no path through one whose target is absolute, as both
// are. So a pair of names under it, which the probe at the destination's
// top didn't check, can't merge: the restore writes nothing under it, and
// those files fail. A junction stands for the volume here, since mounting
// one needs an administrator.
func TestBatchRestore_NothingIsWrittenThroughAMountPoint(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("a junction, and a volume mounted in a directory, are Windows'")
	}
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files: []FileEntry{{Path: "/src/ok.txt", Size: 128, S3Key: key},
			{Path: "/src/sub/LongFileName.txt", Size: 128, S3Key: key}}}
	client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
	dest, target := t.TempDir(), t.TempDir()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dest, "sub"), target).CombinedOutput(); err != nil {
		t.Skipf("can't make a junction: %v: %s", err, out)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	stats, err := NewSelectiveExtractor(m, client, 0).SetExisting(ExistingOverwrite).BatchRestore(ctx,
		[]string{"/src/ok.txt", "/src/sub/LongFileName.txt"}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "ok.txt: %v", stats.Errors)
	assert.Equal(t, int64(1), stats.Failed, "the file under the junction")
	entries, rerr := os.ReadDir(target)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "nothing is written through the junction")
}
