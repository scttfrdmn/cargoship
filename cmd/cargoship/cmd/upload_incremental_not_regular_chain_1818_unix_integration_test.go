//go:build integration && unix

package cmd

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestUpload_IncrementalChecksTheCopyALinkLeavesStanding pins #1818 review
// round 3 with #1805. A path the chain records that is now a link or a FIFO is
// kept out of the change set, with a note that the previous version's copy
// stands. When that copy is from a version before --prev-manifest's, #1805's
// check of the data objects the plan stands on (chainSkipsStored) didn't see
// it, since only files found unchanged were checked. So with its object gone,
// the note said a copy stood that no restore can read. It is checked as a
// skipped file's is: the run compares with the files --prev-manifest itself
// records, which don't hold the path, and the warning names the path, of
// which no stored copy remains.
func TestUpload_IncrementalChecksTheCopyALinkLeavesStanding(t *testing.T) {
	for _, tc := range []struct {
		name     string
		swap     func(t *testing.T, b string)
		skipNote string
	}{
		{"a link", func(t *testing.T, b string) {
			t.Helper()
			outside := filepath.Join(t.TempDir(), "outside.txt")
			require.NoError(t, os.WriteFile(outside, []byte("cargoship-test 1818 chain b\n"), 0o600))
			require.NoError(t, os.Remove(b))
			require.NoError(t, os.Symlink(outside, b))
		}, ": symbolic link (not followed)"},
		{"a FIFO", func(t *testing.T, b string) {
			t.Helper()
			require.NoError(t, os.Remove(b))
			require.NoError(t, unix.Mkfifo(b, 0o600))
		}, ": not a regular file (p---------)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "not-regular-chain-1818-" + strings.ReplaceAll(tc.name, " ", "-")
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1818 chain a\n", "b.txt": "cargoship-test 1818 chain b\n"})
			b := filepath.Join(src, "b.txt")
			_, err := e.upload(t, src, prefix)
			require.NoError(t, err)
			v1 := e.newUploadID(t, prefix)
			touchFile(t, src, "a.txt", "cargoship-test 1818 chain a, v2\n", time.Now().Add(-time.Hour))
			_, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
			require.NoError(t, err)
			v2 := e.newUploadID(t, prefix, v1)
			require.Equal(t, []string{"a.txt"}, e.ownFiles(t, prefix, v2), "b.txt's copy is v1's")
			var bKeys []string
			for _, k := range e.keys(t, prefix+"/uploads/"+v1) {
				if strings.HasSuffix(k, "/b.txt") {
					bKeys = append(bKeys, k)
				}
			}
			require.Len(t, bKeys, 1, "v1 stores b.txt as its own object")
			e.deleteKeys(t, bKeys...)
			tc.swap(t, b)

			res, stderr, err := e.incrementalJSON1818(t, src, prefix, v2)
			require.NoError(t, err, "stderr: %s", stderr)
			assert.NotContains(t, stderr, "the previous version's copy stands", "v1's copy of b.txt isn't stored")
			assert.Contains(t, stderr, bKeys[0], "the warning names the object that isn't stored")
			assert.Contains(t, stderr, "A version before upload "+v2+" records the copy of 1 path(s) kept out for not being "+
				"regular files, and s3://"+e.bucket+"/"+bKeys[0])
			assert.Contains(t, stderr, "Comparing with the files upload "+v2+" itself records instead")
			assert.Contains(t, stderr, "1 path(s) are no longer regular files and can't be uploaded again; the copy a version "+
				"before upload "+v2+" recorded for each isn't stored, so no stored copy of them remains: "+strconv.Quote(b))
			assert.NotContains(t, stderr, "file(s) are unchanged since a version before upload",
				"no regular file was skipped on the chain's word")
			assert.Contains(t, stderr, "Skipping "+strconv.Quote(b)+tc.skipNote, "v2's own files don't hold b.txt")
			assert.True(t, res.Unchanged, "nothing else changed since v2")
			assert.ElementsMatch(t, []string{v1, v2}, versionsUnder(t, e, prefix), "no version is written")
		})
	}
}

// TestUpload_ANoChangeIncrementalChecksALinksOwnCopy pins #1818 review round
// 4's I1. A path --prev-manifest's own files record that is now a link or a
// FIFO is kept out of the change set, with a note that the version's copy
// stands. #1746's check of the version's own data objects ran only once the
// scan found changes, so with that copy's object gone and nothing else
// changed, the run said the copy stood, and "No changes", and exited 0, every
// run, while no stored copy of the path remained. The check runs before that
// exit now, refuses, and names the path, which can't be uploaded again.
func TestUpload_ANoChangeIncrementalChecksALinksOwnCopy(t *testing.T) {
	for _, tc := range []struct {
		name string
		swap func(t *testing.T, b string)
	}{
		{"a link", func(t *testing.T, b string) {
			t.Helper()
			outside := filepath.Join(t.TempDir(), "outside.txt")
			require.NoError(t, os.WriteFile(outside, []byte("cargoship-test 1818 r4 b\n"), 0o600))
			require.NoError(t, os.Remove(b))
			require.NoError(t, os.Symlink(outside, b))
		}},
		{"a FIFO", func(t *testing.T, b string) {
			t.Helper()
			require.NoError(t, os.Remove(b))
			require.NoError(t, unix.Mkfifo(b, 0o600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "no-change-own-copy-1818-" + strings.ReplaceAll(tc.name, " ", "-")
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1818 r4 a\n", "b.txt": "cargoship-test 1818 r4 b\n"})
			b := filepath.Join(src, "b.txt")
			_, err := e.upload(t, src, prefix)
			require.NoError(t, err)
			v1 := e.newUploadID(t, prefix)
			bKey := e.ownObjectOf1818(t, prefix, v1, "b.txt")
			e.deleteKeys(t, bKey)
			tc.swap(t, b)

			_, stderr, err := e.incrementalJSON1818(t, src, prefix, v1)
			require.Error(t, err, "no stored copy of b.txt remains. stderr: %s", stderr)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Contains(t, err.Error(), "upload "+v1+", the version this upload builds on (--prev-manifest), is missing 1 "+
				"of the 2 data objects its manifest names under its own uploads/"+v1+"/ ("+bKey+" among them)")
			assert.Contains(t, err.Error(), "1 path(s) are no longer regular files and can't be uploaded again; the copy upload "+
				v1+" recorded for each isn't stored, so no stored copy of them remains: "+strconv.Quote(b))
			assert.NotContains(t, stderr, "the previous version's copy stands", "it isn't stored")
			assert.Equal(t, []string{v1}, versionsUnder(t, e, prefix), "no version is written")
		})
	}
}
