package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestResumeIndexUnchanged_2369 pins the identity check of the #2369 review
// directly (review round 2, first nit). A rename over a stored file gives
// it another status change time too, so a rename test passes against a skip
// that compares no identity wherever the platform records one. Here only the
// identity the scan recorded differs from the one the re-read saw, and each
// skip decision that asks unchanged is checked: a stored chunk's
// (storedChunkFor), a direct file's (storedDirectFile), and the tier a
// stored file keeps (storedTier).
func TestResumeIndexUnchanged_2369(t *testing.T) {
	ctx := context.Background()
	sum := sha256Hex([]byte("abc"))
	const directKey = "p/uploads/u/files/b"
	sel := &StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard, HotDays: 30, ColdDays: 90, ArchiveDays: 180}

	for _, tc := range []struct {
		name    string
		scanned string
		want    bool
	}{
		{"the file the re-read read", "id-read", true},
		{"another file at its size and mtime", "id-other", false},
		{"a scan that recorded no identity", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lister := &fakeClassLister{pages: [][]types.Object{
				{{Key: aws.String("p/uploads/u/shard-0/chunk-0.tar.zst"), StorageClass: types.ObjectStorageClassDeepArchive}},
			}}
			p, f := resumedPipeline(lister, sel)
			ix := p.resumeIdx
			chunked := ix.entries[chunkFileKey(f.Path, 0)]
			chunked.Checksum = sum
			ix.entries[chunkFileKey(f.Path, 0)] = chunked
			mode := uint32(0o600)
			direct := manifest.FileEntry{Path: "/src/b", Size: 3, ModTime: f.ModTime, S3Key: directKey, Mode: &mode,
				Checksum: sum}
			ix.entries[chunkFileKey(direct.Path, 0)] = direct
			ix.matched = map[string]recheckStat{
				chunkFileKey(chunked.Path, 0): {id: identityHash("id-read")},
				chunkFileKey(direct.Path, 0):  {id: identityHash("id-read")},
			}

			assert.Equal(t, tc.want, ix.unchanged(chunked, tc.scanned), "unchanged")
			f.Metadata = map[string]string{sourceIDKey: tc.scanned}
			_, ok := ix.storedChunkFor([]chunking.File{f})
			assert.Equal(t, tc.want, ok, "storedChunkFor")
			_, ok = ix.storedDirectFile(chunking.File{Path: direct.Path, Size: direct.Size, ModTime: direct.ModTime,
				Metadata: map[string]string{sourceIDKey: tc.scanned}}, directKey)
			assert.Equal(t, tc.want, ok, "storedDirectFile")
			s := &ScannerStage{config: &ScannerConfig{TierSelector: sel, TierChunkingStrategy: "tier-aware"}, pipeline: p}
			_, ok = s.storedTier(ctx, f.Path, f.Size, f.ModTime, tc.scanned, false)
			assert.Equal(t, tc.want, ok, "storedTier")

			// An entry with no checksum (--no-file-checksums) is judged by its
			// size and mtime alone, whatever the identity.
			chunked.Checksum = ""
			assert.True(t, ix.unchanged(chunked, tc.scanned), "no checksum")
		})
	}

	// One the re-read didn't find at its checksum is stored again.
	p, f := resumedPipeline(&fakeClassLister{}, nil)
	e := p.resumeIdx.entries[chunkFileKey(f.Path, 0)]
	e.Checksum = sum
	assert.False(t, p.resumeIdx.unchanged(e, "id-read"), "not matched")
}

// TestRecheckStored_AChangeAsItIsReadIsStoredAgain_2369 pins the re-read's
// check that the file didn't change while it read it (checkUnchanged, review
// round 2, first nit): its bytes have the checksum, but its modification or
// status change time moved between the open and the end of the read, so what
// it read may not be what the file holds. It is counted as changed, and
// stored again.
func TestRecheckStored_AChangeAsItIsReadIsStoredAgain_2369(t *testing.T) {
	old := []byte("cargoship-test 2369 changed as it is re-read\n")
	mtime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		// ctime is whether the change shows only in the status change time.
		ctime bool
		// change changes the file at path, from a re-reader's goroutine, so
		// it returns its error rather than fail the test.
		change func(path string) error
	}{
		{"its modification time moves", false, func(path string) error {
			return os.Chtimes(path, mtime, mtime.Add(time.Second))
		}},
		{"its status changes, with its times kept", true, func(path string) error {
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			before := statusChangeTime(info)
			// A coarse kernel clock can give a change made at once the same
			// time: change it until its status change time moves.
			for range 200 {
				if err := os.Chtimes(path, mtime, mtime); err != nil {
					return err
				}
				if info, err = os.Stat(path); err != nil {
					return err
				}
				if !statusChangeTime(info).Equal(before) {
					return nil
				}
				time.Sleep(5 * time.Millisecond)
			}
			return errors.New("the status change time never moved")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "f.dat")
			writeBytes(old)(t, path)
			require.NoError(t, os.Chtimes(path, mtime, mtime))
			if tc.ctime && statusChangeTime(statOf(t, path)).IsZero() {
				t.Skip("no status change time on this platform (statusChangeTime)")
			}
			e := wholeEntry(old, sha256Hex(old))(filepath.ToSlash(path))
			e.ModTime = mtime
			p := recheckPipeline(dir, e)
			var changeErr error
			p.recheckReadHook = func(name string, r io.Reader) io.Reader {
				changeErr = tc.change(filepath.FromSlash(name))
				return r
			}
			out := captureStdout2004(t, func() { p.recheckStored(context.Background(), newSMBMounts()) })
			require.NoError(t, changeErr)
			_, matched := p.resumeIdx.matched[chunkFileKey(e.Path, 0)]
			assert.False(t, matched, "a file that changed as it was read isn't taken as stored")
			assert.Contains(t, out, "Re-read 1 file (")
			assert.Contains(t, out, "1 changed, which this run stores again")
		})
	}
}

// TestRecheckStored_StoppedMidReadSaysNothing_2369 is the review's case of a
// run stopped while it re-reads (round 2, first nit): one file read, and the
// next cut short. TestRecheckStored_StoppedReadsNothing_2369 stops it before
// anything is read, which says nothing whether or not the re-read checks for
// a stop. It says nothing here either: not that it read one file and found
// none changed. The run reports the interruption.
func TestRecheckStored_StoppedMidReadSaysNothing_2369(t *testing.T) {
	old := []byte("cargoship-test 2369 stopped mid-read\n")
	dir := t.TempDir()
	var entries []manifest.FileEntry
	for _, name := range []string{"a.dat", "b.dat"} {
		path := filepath.Join(dir, name)
		writeBytes(old)(t, path)
		e := wholeEntry(old, sha256Hex(old))(filepath.ToSlash(path))
		e.ModTime = statOf(t, path).ModTime()
		entries = append(entries, e)
	}
	p := recheckPipeline(dir, entries...)
	p.config.ArchiverWorkers = 1 // a.dat, then b.dat
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.recheckReadHook = func(name string, r io.Reader) io.Reader {
		if strings.HasSuffix(name, "/b.dat") {
			cancel()
		}
		return r
	}
	var out string
	errOut := captureStderr(t, func() {
		out = captureStdout2004(t, func() { p.recheckStored(ctx, newSMBMounts()) })
	})
	assert.Empty(t, out, "a re-read cut short says nothing, and certainly not \"none changed\"")
	assert.Empty(t, errOut)
	_, ok := p.resumeIdx.matched[chunkFileKey(entries[1].Path, 0)]
	assert.False(t, ok, "the file the stop cut short isn't taken as stored")
}

// TestRecheckStored_TakesAFileThatIsNoLongerOneAsGone_2369 pins the review's
// second nit of round 2. A stored file that is now a symbolic link, a
// directory or a FIFO, or one with a link, or a file, where a directory on
// its path was, was refused by the re-read's open, and the run warned that
// it couldn't re-read it, "so this run stores it again instead of trusting
// it". The scan skips each of these, so nothing stores it: it is treated as
// a file that is gone, with no warning.
func TestRecheckStored_TakesAFileThatIsNoLongerOneAsGone_2369(t *testing.T) {
	old := []byte("cargoship-test 2369 no longer a file\n")
	for _, tc := range []struct {
		name string
		// replace changes the stored file at path, in sub of dir.
		replace func(t *testing.T, dir, sub, path string)
	}{
		{"now a symbolic link", func(t *testing.T, dir, _, path string) {
			target := filepath.Join(dir, "target.dat")
			require.NoError(t, os.Rename(path, target))
			symlinkOrSkip(t, target, path)
		}},
		{"now a directory", func(t *testing.T, _, _, path string) {
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Mkdir(path, 0o700))
		}},
		{"now a FIFO", func(t *testing.T, _, _, path string) {
			require.NoError(t, os.Remove(path))
			makeFIFO(t, path)
		}},
		{"a directory on its path is now a symbolic link", func(t *testing.T, dir, sub, _ string) {
			moved := filepath.Join(dir, "moved")
			require.NoError(t, os.Rename(sub, moved))
			symlinkOrSkip(t, moved, sub)
		}},
		{"a directory on its path is now a file", func(t *testing.T, dir, sub, _ string) {
			require.NoError(t, os.Rename(sub, filepath.Join(dir, "moved")))
			writeBytes(old)(t, sub)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sub := filepath.Join(dir, "sub")
			require.NoError(t, os.Mkdir(sub, 0o700))
			path := filepath.Join(sub, "f.dat")
			writeBytes(old)(t, path)
			e := wholeEntry(old, sha256Hex(old))(filepath.ToSlash(path))
			e.ModTime = statOf(t, path).ModTime()
			tc.replace(t, dir, sub, path)
			p := recheckPipeline(dir, e)
			var out string
			errOut := captureStderr(t, func() {
				out = captureStdout2004(t, func() { p.recheckStored(context.Background(), newSMBMounts()) })
			})
			assert.Empty(t, errOut, "no warning: the scan skips it, so the run doesn't store it again")
			assert.Empty(t, out, "it read nothing, and says nothing")
			_, ok := p.resumeIdx.matched[chunkFileKey(e.Path, 0)]
			assert.False(t, ok)
		})
	}
}

// symlinkOrSkip makes link a symbolic link to target, or skips the test
// where the platform, or the user, can't make one.
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink: %v", err)
		}
		require.NoError(t, err)
	}
}

// TestRecheckReason_2369 pins the review's second nit of round 2: the
// warning names the file, and quoted the whole of an error that named it
// too, so the path was printed twice. The reason is the error without it.
func TestRecheckReason_2369(t *testing.T) {
	full := filepath.Join(t.TempDir(), "a \"b\".dat")
	root := filepath.Dir(full)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"a path error for the file", &fs.PathError{Op: "openat", Path: full, Err: fs.ErrPermission},
			fs.ErrPermission.Error()},
		{"a refusal that names the file", reparsePointError(full, ioReparseTagDedup),
			fmt.Sprintf("%q", "it is a deduplicated file (Windows Data Deduplication), which cargoship can't read "+
				"safely; upload it from a copy on a volume without deduplication")},
		{"an error for the source root keeps its path", fmt.Errorf("open source root %q: %w", root,
			&fs.PathError{Op: "open", Path: root, Err: fs.ErrNotExist}),
			fmt.Sprintf("%q", fmt.Sprintf("open source root %q: open %s: %s", root, root, fs.ErrNotExist))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := recheckReason(tc.err, full)
			assert.Equal(t, tc.want, got)
			if tc.name != "an error for the source root keeps its path" {
				assert.NotContains(t, got, root, "the warning names the file itself")
			}
		})
	}
}
