//go:build unix

package pipeline

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestIncremental_HashReadStaysInTheRoot pins the hash read of the
// incremental scan's third tier to the source root (#1818 review round 3,
// Y12). Since round 1 the second tier's Lstat catches a link at the file's
// own path, so only a link above it, below the root, shows whether the read
// is contained. Here sub is swapped for a link to a directory outside the
// tree, whose a.txt has a.txt's content, between the walk and the read. A
// read by path follows it, and the hash matches, so the file was judged
// unchanged from content outside the tree. Contained, the read is refused,
// and the file goes to the change set, where the scan refuses it too.
func TestIncremental_HashReadStaysInTheRoot(t *testing.T) {
	src := t.TempDir()
	sub := filepath.Join(src, "sub")
	a := filepath.Join(sub, "a.txt")
	write1732(t, a, content1755)
	hash, err := manifest.ComputeContentHash(a)
	require.NoError(t, err)
	prev := &manifest.Manifest{UploadID: "u-1818", SourcePath: src, Files: []manifest.FileEntry{
		{Path: a, Size: int64(len(content1755)), ContentHash: hash, S3Key: "k", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	sc, err := NewIncrementalScanner(prev, "")
	require.NoError(t, err)

	outside := t.TempDir()
	write1732(t, filepath.Join(outside, "a.txt"), content1755)
	require.NoError(t, os.RemoveAll(sub))
	require.NoError(t, os.Symlink(outside, sub))

	assert.True(t, sc.shouldUpload(src, a, filepath.Join("sub", "a.txt")),
		"a file reached through a link below the root isn't read to compare it")
	assert.Zero(t, sc.Stats().FilesSkipped, "nor judged unchanged")
}

// TestContainedReads_StayInTheRoot pins the root of the scan's reads of a
// file it found (#1818 review round 3, Y6): the shard estimate's and the
// compression probe's sample (openSample), the check that a file is still the
// one scanned (stillScanned), and --enable-dedup's hash (addToDedupIndex).
// Here sub, which holds the file the scan found, is moved out of the tree
// between the walk and the read, and a link to it put in its place: the file
// is the same one, so the identity check passes, and only the read's root
// refuses the link below it. With "" for the root, each read followed it.
func TestContainedReads_StayInTheRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func(s *ScannerStage, file chunking.File) error
	}{
		{"openSample", func(s *ScannerStage, file chunking.File) error {
			r, err := s.openSample(file)
			if err == nil {
				_ = r.Close()
			}
			return err
		}},
		{"stillScanned", func(s *ScannerStage, file chunking.File) error {
			if s.stillScanned(file) {
				return nil
			}
			return os.ErrNotExist
		}},
		{"addToDedupIndex", func(s *ScannerStage, file chunking.File) error {
			_, _, _, err := s.addToDedupIndex(manifest.NewFileDeduplicationIndex(), file)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			sub := filepath.Join(src, "sub")
			b := filepath.Join(sub, "b")
			write1818(t, b, "cargoship-test 1818 b\n")
			file := chunkingFile1818(b, scannedIdentity1818(t, src, b))
			s := &ScannerStage{config: &ScannerConfig{RootPath: src}}
			require.NoError(t, tc.read(s, file), "the file the scan found, where it found it")

			moved := filepath.Join(t.TempDir(), "sub")
			require.NoError(t, os.Rename(sub, moved))
			require.NoError(t, os.Symlink(moved, sub))
			require.Error(t, tc.read(s, file), "a file reached through a link below the root isn't read")
		})
	}
}
