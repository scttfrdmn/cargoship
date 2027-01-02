package manifest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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

// refusedAsAlias is how a restore refuses a stored LONGFI~1.TXT where
// LongFileName.txt is, as its 8.3 short name (#2071 step 3).
const refusedAsAlias = `refusing to restore LONGFI~1.TXT: Windows opens that name as the 8.3 short name of ` +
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
		Files: []FileEntry{{Path: "/src/LONGFI~1.TXT", Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "/src/other.txt", Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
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
			assert.Contains(t, stats.Errors[0], refusedAsAlias)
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
// rest of its chunk restores. That holds too for files with no checksum of
// their own, which wait for their chunk's proof and are published after it
// (#978; #2105 review, nit).
func TestBatchRestore_AShortNameOfAFileMadeDuringTheRestore(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("held=%v", held), func(t *testing.T) {
			m, client := shortNameChunk(t)
			if held {
				m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
				sum := sha256.Sum256(client.chunks[m.Chunks[0].S3Key])
				m.Chunks[0].Checksum = hex.EncodeToString(sum[:])
			}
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
			se := NewSelectiveExtractor(m, writer, 0)
			if held {
				require.NotNil(t, se.restoreProof(m.Chunks[0].S3Key, []*FileEntry{&m.Files[0]}), "the files wait for the proof")
			}
			stats, err := se.BatchRestore(ctx, []string{"/src/other.txt", "/src/LONGFI~1.TXT"}, dest)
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
			assert.Contains(t, stats.Errors[0], refusedAsAlias)
			noTempFiles(t, dest)
		})
	}
}

// TestBatchRestore_NothingIsWrittenThroughAMountPoint pins what #2105 item 5
// rests on. A volume mounted in a directory under the destination is a
// reparse point there (IO_REPARSE_TAG_MOUNT_POINT), as a junction is.
// Lstat reports that as neither a directory nor a symlink, so the restore's
// parent check refuses to write under it; os.Root, which opens no path
// through a reparse point whose target is absolute, would refuse next. So a
// pair of names under it, which the probe at the destination's top didn't
// check, can't merge: the restore writes nothing under it, and those files
// fail. A junction stands for the volume here, since mounting one needs an
// administrator; a junction that can't be made fails the test, so a Smoke
// run that passes it has run it.
func TestBatchRestore_NothingIsWrittenThroughAMountPoint(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("a junction, and a volume mounted in a directory, are Windows'")
	}
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files: []FileEntry{{Path: "/src/ok.txt", Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "/src/sub/LongFileName.txt", Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
	dest, target := t.TempDir(), t.TempDir()
	out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dest, "sub"), target).CombinedOutput()
	require.NoError(t, err, "mklink /J: %s", out)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	stats, err := NewSelectiveExtractor(m, client, 0).SetExisting(ExistingOverwrite).BatchRestore(ctx,
		[]string{"/src/ok.txt", "/src/sub/LongFileName.txt"}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "ok.txt: %v", stats.Errors)
	assert.Equal(t, int64(1), stats.Failed, "the file under the junction")
	require.Len(t, stats.Errors, 1)
	assert.Contains(t, stats.Errors[0], "refusing to restore under sub: path component is not a directory")
	entries, rerr := os.ReadDir(target)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "nothing is written through the junction")
}

// TestCheckExisting_LeavesStep3sRefusalsToIt pins #2105 items 2 and 3 on
// every platform: the existing-file policy takes no entry #2071 step 3
// refuses for a file of its name, as what its path opens is another file's.
// A file really named LONGFI~1.TXT stands here for the one an alias opens.
func TestCheckExisting_LeavesStep3sRefusalsToIt(t *testing.T) {
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, root.WriteFile("LONGFI~1.TXT", []byte("x"), 0o600))
	m := &Manifest{Version: ManifestVersion, SourcePath: "/src", Files: []FileEntry{{Path: "/src/LONGFI~1.TXT"}}}
	entries := []*FileEntry{&m.Files[0]}
	aliased := map[int]error{0: assert.AnError}

	skip := NewSelectiveExtractor(m, &mockS3Client{}, 0).SetExisting(ExistingSkip)
	kept, refused, err := skip.checkExisting(root, dest, entries, nil)
	require.NoError(t, err)
	assert.Equal(t, map[int]bool{0: true}, kept, "a file of its name is kept")
	assert.Empty(t, refused)
	kept, refused, err = skip.checkExisting(root, dest, entries, aliased)
	require.NoError(t, err)
	assert.Empty(t, kept, "step 3 fails it, so it isn't counted kept")
	assert.Equal(t, aliased, refused, "step 3's refusal stands")

	refuse := NewSelectiveExtractor(m, &mockS3Client{}, 0).SetExisting(ExistingRefuse)
	_, _, err = refuse.checkExisting(root, dest, entries, nil)
	require.ErrorIs(t, err, ErrExistingFiles, "a file of its name refuses the restore")
	_, refused, err = refuse.checkExisting(root, dest, entries, aliased)
	assert.NoError(t, err, "step 3 fails it alone, naming the file its alias opens")
	assert.Equal(t, aliased, refused)
}

// TestCheckExisting_AnAliasStep3DidntAsk pins #2105 review's L2 on every
// platform. Step 3 asks only a volume the probe finds makes short names, but
// a volume that stopped making them keeps the ones it made. So where step 3
// refused nothing, a stored LONGFI~1.TXT whose name opens the
// LongFileName.txt there was kept under --skip-existing, and refused the
// whole restore under the default policy. The write-time check is asked of
// what a path opens, and refuses it, so it fails alone under each. A file
// really named LONGFI~1.TXT, and a check that refuses it, stand here for the
// alias Windows opens; the real check is TestCheckExisting_WhatAnAliasOpens.
func TestCheckExisting_AnAliasStep3DidntAsk(t *testing.T) {
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, root.WriteFile("LONGFI~1.TXT", []byte("x"), 0o600))
	m := &Manifest{Version: ManifestVersion, SourcePath: "/src", Files: []FileEntry{{Path: "/src/LONGFI~1.TXT"},
		{Path: "/src/plain.txt"}}}
	require.NoError(t, root.WriteFile("plain.txt", []byte("x"), 0o600))
	entries := []*FileEntry{&m.Files[0], &m.Files[1]}
	opensAnother := &aliasedWriteError{errors.New(refusedAsAlias)}
	extractor := func(policy ExistingFilePolicy, asked *[]string) *SelectiveExtractor {
		se := NewSelectiveExtractor(m, &mockS3Client{}, 0).SetExisting(policy)
		se.atWrite = func(_ *os.Root, rel string) error {
			*asked = append(*asked, rel)
			if rel == "LONGFI~1.TXT" {
				return opensAnother
			}
			return nil
		}
		return se
	}

	var asked []string
	kept, refused, err := extractor(ExistingSkip, &asked).checkExisting(root, dest, entries, nil)
	require.NoError(t, err)
	assert.Equal(t, map[int]bool{1: true}, kept, "plain.txt is kept, and the alias isn't")
	assert.Equal(t, map[int]error{0: opensAnother}, refused, "the alias fails alone")
	assert.Equal(t, []string{"LONGFI~1.TXT", "plain.txt"}, asked, "each path that opens something is asked")

	asked = nil
	_, refused, err = extractor(ExistingRefuse, &asked).checkExisting(root, dest, entries[:1], nil)
	require.NoError(t, err, "the alias doesn't refuse the restore")
	assert.Equal(t, map[int]error{0: opensAnother}, refused, "it fails alone")
	_, _, err = extractor(ExistingRefuse, &asked).checkExisting(root, dest, entries, nil)
	require.ErrorIs(t, err, ErrExistingFiles, "plain.txt is there, and the default refuses it")
	assert.Contains(t, err.Error(), "1 file(s) already exist at the destination and would be replaced (plain.txt)")
}

// TestCheckExisting_WhatAnAliasOpens pins L2 through the real write-time
// check: on a Windows volume that gave LongFileName.txt the alias
// LONGFI~1.TXT, with step 3 not asked, as on a volume that stopped making
// short names, a stored LONGFI~1.TXT is refused, naming the file it opens,
// and not kept. Elsewhere the name opens nothing there.
func TestCheckExisting_WhatAnAliasOpens(t *testing.T) {
	dest := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dest, "LongFileName.txt"), []byte("x"), 0o600))
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	m := &Manifest{Version: ManifestVersion, SourcePath: "/src", Files: []FileEntry{{Path: "/src/LONGFI~1.TXT"}}}
	se := NewSelectiveExtractor(m, &mockS3Client{}, 0).SetExisting(ExistingSkip)
	kept, refused, err := se.checkExisting(root, dest, []*FileEntry{&m.Files[0]}, nil)
	require.NoError(t, err)
	if !aliasOf(t, dest) {
		assert.Empty(t, kept, "nothing of that name is there")
		assert.Empty(t, refused)
		return
	}
	assert.Empty(t, kept, "no file of its name is there to keep")
	require.Len(t, refused, 1)
	assert.ErrorContains(t, refused[0], refusedAsAlias)
}

// TestNoteGroupFailure_CountsEachRefusalAlone pins #2105 item 4's count on
// every platform: of a chunk's files that weren't restored, each refused as
// it was written is counted alone, with its own reason, and the rest with
// what failed them.
func TestNoteGroupFailure_CountsEachRefusalAlone(t *testing.T) {
	se := &SelectiveExtractor{}
	one, two, rest := errors.New("refused one"), errors.New("refused two"), errors.New("the chunk's end")

	stats := &RestoreStats{}
	se.noteGroupFailure(stats, 5, &writeRefusals{refused: []error{one, two}, rest: rest})
	assert.Equal(t, int64(5), stats.Failed)
	assert.Equal(t, []string{"refused one", "refused two", "the chunk's end"}, stats.Errors)

	stats = &RestoreStats{}
	se.noteGroupFailure(stats, 1, &writeRefusals{refused: []error{one}})
	assert.Equal(t, int64(1), stats.Failed)
	assert.Equal(t, []string{"refused one"}, stats.Errors, "nothing else failed")

	stats = &RestoreStats{}
	se.noteGroupFailure(stats, 3, rest)
	assert.Equal(t, int64(3), stats.Failed)
	assert.Equal(t, []string{"the chunk's end"}, stats.Errors)
}

// TestAliasRefusal_AndItsErrors pins, on every platform, the refusal steps 3
// and the write-time check give (#2105), and the errors that carry a
// write-time refusal: each wraps what it refuses with, and a chunk's
// refusals read as each one, then what failed the rest, if anything.
func TestAliasRefusal_AndItsErrors(t *testing.T) {
	// A volume that makes no short names can keep the ones it made, so the
	// remedy is a destination with nothing there to alias (#2116 review, nit).
	const tail = "; restore it to a new or empty directory, or on Linux or macOS"
	for _, tc := range []struct {
		name, rel, alias, opened string
		isDir                    bool
		want                     string
	}{
		{"a file it names", "LONGFI~1.TXT", "LONGFI~1.TXT", "LongFileName.txt", false, refusedAsAlias + tail},
		{"a file it can't name", "d/LONGFI~1.TXT", "LONGFI~1.TXT", "", false,
			"refusing to restore d/LONGFI~1.TXT: Windows opens that name as the 8.3 short name of another file in its " +
				"directory, which the restore would replace" + tail},
		{"a directory it names", "LONGDI~1/a.txt", "LONGDI~1", "LongDirName", true,
			`refusing to restore LONGDI~1/a.txt: Windows opens the directory name "LONGDI~1" as the 8.3 short name of ` +
				`"LongDirName" in its directory, which the restore would write into` + tail},
		{"a directory it can't name", "LONGDI~1/a.txt", "LONGDI~1", "", true,
			`refusing to restore LONGDI~1/a.txt: Windows opens the directory name "LONGDI~1" as the 8.3 short name of ` +
				`another directory in its directory, which the restore would write into` + tail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.EqualError(t, aliasRefusal(tc.rel, tc.alias, tc.opened, tc.isDir), tc.want)
		})
	}

	inner := errors.New("refused")
	var err error = &aliasedWriteError{inner}
	assert.ErrorIs(t, err, inner, "it wraps the refusal")
	assert.EqualError(t, err, "refused")
	var aliased *aliasedWriteError
	assert.ErrorAs(t, fmt.Errorf("publish: %w", err), &aliased, "it is found through a wrap")

	one, two := &aliasedWriteError{errors.New("refused one")}, &aliasedWriteError{errors.New("refused two")}
	assert.EqualError(t, &writeRefusals{refused: []error{one, two}}, "refused one\nrefused two")
	assert.EqualError(t, &writeRefusals{refused: []error{one}, rest: errors.New("the chunk's end")},
		"refused one\nthe chunk's end")
}

// TestAliasedAtWrite pins the check #2105 item 4 adds as a file is
// published. On Windows, to a volume that gave LongFileName.txt and
// LongDirName the aliases LONGFI~1.TXT and LONGDI~1, a write through either
// alias is refused, with the name it opens; a name that opens nothing, or
// itself, isn't. Elsewhere nothing is refused.
func TestAliasedAtWrite(t *testing.T) {
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, root.WriteFile("LongFileName.txt", []byte("x"), 0o600))
	require.NoError(t, root.Mkdir("LongDirName", 0o700))
	require.NoError(t, root.WriteFile("GENUIN~1.TXT", []byte("x"), 0o600))
	for _, rel := range []string{"plain.txt", "LONGFI~2.TXT", "GENUIN~1.TXT", "genuin~1.txt", "LongDirName/LONGFI~1.TXT",
		"NEWDIR~1/x.txt"} {
		assert.NoError(t, aliasedAtWrite(root, rel), "%s opens nothing, or itself", rel)
	}
	if !aliasOf(t, dest) {
		assert.NoError(t, aliasedAtWrite(root, "LONGFI~1.TXT"), "the volume gave no alias")
		return
	}
	err = aliasedAtWrite(root, "LONGFI~1.TXT")
	var aliased *aliasedWriteError
	require.ErrorAs(t, err, &aliased)
	assert.ErrorContains(t, err, refusedAsAlias)
	err = aliasedAtWrite(root, "LONGDI~1/a.txt")
	require.ErrorAs(t, err, &aliased)
	assert.ErrorContains(t, err, `refusing to restore LONGDI~1/a.txt: Windows opens the directory name "LONGDI~1" as `+
		`the 8.3 short name of "LongDirName" in its directory, which the restore would write into`)
}
