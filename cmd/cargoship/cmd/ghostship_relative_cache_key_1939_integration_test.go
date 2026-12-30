//go:build integration

package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// relativeDataset1939 stores what an agent at v0.51.1 left of watch path
// "src", given relative, for writer w1 under s3://bucket/ro: a version of a
// 4-file source that records the root as written, and a manifest cache entry
// in cache keyed by the root as written (#1939). It returns the source
// directory, which is under the working directory, the writer's prefix, the
// version, and the key the entry is under.
func relativeDataset1939(t *testing.T, e *uploadEmulator, cache string) (src, prefix string, v1 *manifest.Manifest,
	legacy manifestcache.Key) {
	t.Helper()
	ctx := context.Background()
	parent := uncleanRootTree(t)
	src = filepath.Join(parent, "src")
	for _, rel := range []string{"c.txt", "d.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, rel), []byte("cargoship-test 1939 "+rel+"\n"), 0o600))
	}
	prefix = pipeline.WriterPrefix("ro", "w1")
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: prefix, sourcePath: "src", region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin"}
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, res.Result.UploadID)
	require.NoError(t, err)
	require.Len(t, v1.Files, 4)
	v1.SourcePath = "src" // as v0.51.1 recorded a root given relative
	require.NoError(t, v1.UploadToS3(ctx, e.s3, true))

	store, err := manifestcache.NewStore(cache)
	require.NoError(t, err)
	legacy = manifestcache.Key{Bucket: e.bucket, Prefix: prefix, SourcePath: "src", WriterID: "w1"}
	require.NoError(t, store.Save(legacy, v1, "0.51.1"), "keyed as v0.51.1 keyed it: by the watch path as written")
	return src, prefix, v1, legacy
}

// TestGhostshipRun_ARelativeWatchPathKeepsItsDatasetAfterTheUpgrade pins
// #1939, a regression since v0.51.1. v0.51.1 keyed a writer's manifest cache
// entry by the watch path as written, so "src" stayed "src", and #1717 backs
// the path up by its absolute path, which keys the entry too. After the
// upgrade a writer that can't read its manifests found no entry, and its
// cycle took the first-cycle path: a full version in a new dataset, with
// every file uploaded again, and nothing said. With 3 of the source's 4 files
// gone, as on a partial mount, the new dataset's newest version restored 1
// file. The entry is found under the key v0.51.1 gave it now, and moved to
// the absolute one, so the cycle continues the dataset.
func TestGhostshipRun_ARelativeWatchPathKeepsItsDatasetAfterTheUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, src string)
		args   []string
		// changed: the cycle writes a version; a full version, since the one
		// it builds on records the root as written (#1803).
		changed bool
		// refused: the cycle is refused, and writes nothing.
		refused bool
	}{
		{
			// The full version of the 1 file left is checked against the
			// dataset it continues (#1923), and refused. It started a new
			// dataset, whose newest version restored 1 file.
			name: "3 of the 4 files gone and 1 changed",
			change: func(t *testing.T, src string) {
				for _, rel := range []string{"a.txt", "sub/b.txt", "c.txt"} {
					require.NoError(t, os.Remove(filepath.Join(src, filepath.FromSlash(rel))))
				}
				touchFile(t, src, "d.txt", "cargoship-test 1939 d, v2\n", time.Now().Add(-time.Hour))
			},
			refused: true,
		},
		{
			name: "3 of the 4 files gone and 1 changed, the cap raised",
			change: func(t *testing.T, src string) {
				for _, rel := range []string{"a.txt", "sub/b.txt", "c.txt"} {
					require.NoError(t, os.Remove(filepath.Join(src, filepath.FromSlash(rel))))
				}
				touchFile(t, src, "d.txt", "cargoship-test 1939 d, v2\n", time.Now().Add(-time.Hour))
			},
			// The full version of the 1 file left is refused against the
			// dataset (#1923) unless the cap is raised; it is, so this pins
			// which dataset it continues.
			args:    []string{"--max-delete-percent", "100"},
			changed: true,
		},
		{
			name: "fully mounted, 1 changed",
			change: func(t *testing.T, src string) {
				touchFile(t, src, "d.txt", "cargoship-test 1939 d, v2\n", time.Now().Add(-time.Hour))
			},
			changed: true,
		},
		{name: "fully mounted, unchanged", change: func(*testing.T, string) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			cache := t.TempDir()
			src, prefix, v1, legacy := relativeDataset1939(t, e, cache)
			tc.change(t, src)

			writeOnlyEndpoint(t, prefix)
			out, err := runGhostship(t, append([]string{"run", "src", "s3://" + e.bucket + "/ro", "--writer-id", "w1",
				"--once", "--ignore-budget", "--region", testRegion, "--manifest-cache-dir", cache}, tc.args...)...)
			t.Log(out)
			vs := deletionTestVersions(t, e, prefix)
			if tc.refused {
				var capErr *manifest.DeletionCapError
				require.ErrorAs(t, err, &capErr, "a full version without 3 of the dataset's 4 files: %s", out)
				assert.Equal(t, 4, capErr.PreviousFiles, "checked against the dataset the entry names")
				assert.Len(t, vs, 1, "no version is written")
			} else {
				require.NoError(t, err, out)
			}
			switch {
			case tc.refused:
			case !tc.changed:
				assert.Len(t, vs, 1, "nothing is uploaded again:\n%s", out)
			default:
				require.Len(t, vs, 2, out)
				v2 := vs[1]
				assert.Equal(t, v1.DatasetID, v2.DatasetID, "the cycle continues the dataset")
				assert.Equal(t, v1.VersionOrdinal+1, v2.VersionOrdinal)
				assert.Equal(t, manifest.SyncTypeFull, v2.SyncType, "a full version, in place of one built on a root "+
					"recorded as written (#1803)")
				assert.Contains(t, out, "records its source root as src", "and says why")
				assert.NotContains(t, out, "starts a new dataset")
			}

			store, err := manifestcache.NewStore(cache)
			require.NoError(t, err)
			abs := legacy
			abs.SourcePath = src
			_, err = store.LoadIdentity(abs)
			assert.NoError(t, err, "the entry is under the absolute path now")
			_, err = store.LoadIdentity(legacy)
			assert.True(t, errors.Is(err, manifestcache.ErrNotFound), "and only there: %v", err)
		})
	}
}

// TestGhostshipRun_ANewDatasetOfAWriteOnlyWriterIsNamed pins #1939's third
// item: a writer that can't read the manifests under its prefix, with no
// manifest cache entry for the watch path, starts a new dataset of it, as
// after its entry was lost. It did that without a word, so a lost entry
// forked the dataset unseen. The heartbeat says so, and why. A writer with
// nothing stored has nothing to fork, and a cycle that continues the dataset
// says nothing of it. #3062: the writer, as one whose policy is from before
// v0.51.0, can list its prefix but read none of its manifests, so it can't
// check how the versions stored there are encrypted either. With no key it
// goes ahead, and the heartbeat says that too, and what its role lacks.
func TestGhostshipRun_ANewDatasetOfAWriteOnlyWriterIsNamed(t *testing.T) {
	clearCache := func(t *testing.T, cache string) {
		require.NoError(t, os.RemoveAll(cache), "the cache directory cleared")
	}
	for _, tc := range []struct {
		name, why string
		lose      func(t *testing.T, cache string)
		args      []string
	}{
		{name: "the entry lost", why: "its manifest cache has no entry for this watch path", lose: clearCache},
		{name: "the entry unreadable", why: "its manifest cache entry for this watch path can't be used, nor read " +
			"for the dataset it names", lose: func(t *testing.T, cache string) {
			entries, err := filepath.Glob(filepath.Join(cache, "*.json"))
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.NoError(t, os.WriteFile(entries[0], []byte("{"), 0o600))
		}},
		{name: "no manifest cache", why: "it keeps no manifest cache (--no-manifest-cache)", lose: clearCache,
			args: []string{"--no-manifest-cache"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := pipeline.WriterPrefix("ro", "w1")
			writeOnlyEndpoint(t, prefix)
			src := writeSourceTree(t, files1782)
			cache := filepath.Join(t.TempDir(), "cache")
			cycle := func(change string) (fleet.SourceStatus, []*manifest.Manifest) {
				t.Helper()
				if change != "" {
					touchFile(t, src, "a.txt", change, time.Now().Add(-time.Hour))
				}
				out, err := runGhostship(t, append([]string{"run", src, "s3://" + e.bucket + "/ro", "--writer-id", "w1",
					"--once", "--ignore-budget", "--region", testRegion, "--manifest-cache-dir", cache}, tc.args...)...)
				require.NoError(t, err, out)
				t.Log(out)
				if tc.args != nil {
					// #2630: --no-manifest-cache leaves the --manifest-cache-dir
					// unused, and says so.
					assert.Equal(t, 1, strings.Count(out, manifestCacheDirIgnored), "the ignored directory is named once:\n%s", out)
					assert.NoDirExists(t, cache, "the cache is off: nothing is written there")
				}
				st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, prefix)
				require.NoError(t, err)
				require.True(t, found, "the cycle must write a heartbeat")
				require.Len(t, st.Sources, 1)
				assert.True(t, st.Sources[0].OK)
				return st.Sources[0], deletionTestVersions(t, e, prefix)
			}

			ss, vs := cycle("")
			require.Len(t, vs, 1)
			assert.Empty(t, ss.Warning, "nothing is stored under the prefix, so there is nothing to fork")

			tc.lose(t, cache)
			ss, vs = cycle("cargoship-test 1939 a, v2\n")
			require.Len(t, vs, 2)
			assert.NotEqual(t, vs[0].DatasetID, vs[1].DatasetID, "a new dataset")
			assert.Equal(t, manifest.SyncTypeFull, vs[1].SyncType)
			assert.Contains(t, ss.Warning, "this writer can't read its manifests under s3://"+e.bucket+"/"+prefix+
				", and "+tc.why+", so this cycle starts a new dataset", "the heartbeat says so, and why")
			assert.NotContains(t, ss.Warning, "S3 denied this writer the listing", "it lists its prefix")
			assert.Contains(t, ss.Warning, "it couldn't check any version of the watch path stored under its prefix, s3://"+e.bucket+"/"+
				prefix+", for stronger encryption than its config names: S3 refused this writer the plaintext manifest "+
				"of 1 upload stored there. It refuses only for what it can show, so it went ahead (#3001, #3062)")
			assert.Contains(t, ss.Warning, "S3 refuses that read to a writer policy made before v0.51.0, which has no "+
				"s3:GetObject on its manifests (#1561)", "#3062: and what its role lacks")

			ss, vs = cycle("cargoship-test 1939 a, v3\n")
			require.Len(t, vs, 3)
			if tc.args == nil {
				assert.Equal(t, vs[1].DatasetID, vs[2].DatasetID, "the next cycle continues the new dataset")
				assert.Empty(t, ss.Warning, "and says nothing of it")
			} else {
				assert.NotEqual(t, vs[1].DatasetID, vs[2].DatasetID, "without a cache every cycle starts one")
				assert.Contains(t, ss.Warning, tc.why, "and says so")
			}
		})
	}
}

// TestGhostshipRun_NoEntryToMoveInACacheItCantWrite pins #1961's review, M1:
// the move took the absolute key's entry lock, which creates a lock file,
// before it looked for an entry under the key as written. With the entry
// gone and a cache directory the agent can't write, the cycle of a
// write-only writer with a relative watch path was refused, saying it "could
// not move the manifest cache entry" of an entry that didn't exist. The same
// writer with an absolute watch path got the new-dataset warning, and with
// nothing to move so does the relative one now.
func TestGhostshipRun_NoEntryToMoveInACacheItCantWrite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		relative bool
	}{
		{name: "a relative watch path", relative: true},
		{name: "an absolute watch path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			cache := t.TempDir()
			src, prefix, v1, legacy := relativeDataset1939(t, e, cache)
			touchFile(t, src, "d.txt", "cargoship-test 1939 d, v2\n", time.Now().Add(-time.Hour))
			store, err := manifestcache.NewStore(cache)
			require.NoError(t, err)
			require.NoError(t, store.Delete(legacy), "the entry is gone")
			require.NoError(t, os.Chmod(cache, 0o500))
			t.Cleanup(func() { _ = os.Chmod(cache, 0o700) })
			writeOnlyEndpoint(t, prefix)

			path := src
			if tc.relative {
				path = "src"
			}
			out, err := runGhostship(t, "run", path, "s3://"+e.bucket+"/ro", "--writer-id", "w1", "--once",
				"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", cache)
			t.Log(out)
			require.NoError(t, err, "nothing to move, so nothing refuses the cycle: %s", out)
			assert.NotContains(t, out, "could not move")
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2, out)
			assert.NotEqual(t, v1.DatasetID, vs[1].DatasetID, "no entry, so a new dataset")
			st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, prefix)
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, st.Sources, 1)
			assert.Contains(t, st.Sources[0].Warning, "its manifest cache has no entry for this watch path, so this "+
				"cycle starts a new dataset", "the heartbeat says so, as for an absolute watch path")
			assert.NotContains(t, st.Sources[0].Warning, "could not move")
		})
	}
}

// TestGhostshipRun_AReadingWriterWithARelativeWatchPathKeepsItsDataset pins
// #1939's second item for a writer that can read its manifests: it finds the
// dataset in S3 by its source root, which is made absolute on both sides,
// so the root v0.51.1 recorded as written still matches (#1939 checked it:
// it has no gap). Its cycle with a change continues the dataset.
func TestGhostshipRun_AReadingWriterWithARelativeWatchPathKeepsItsDataset(t *testing.T) {
	e := newUploadEmulator(t)
	cache := t.TempDir()
	src, prefix, v1, _ := relativeDataset1939(t, e, cache)
	touchFile(t, src, "d.txt", "cargoship-test 1939 d, v2\n", time.Now().Add(-time.Hour))

	out, err := runGhostship(t, "run", "src", "s3://"+e.bucket+"/ro", "--writer-id", "w1", "--once", "--ignore-budget",
		"--region", testRegion, "--manifest-cache-dir", cache)
	require.NoError(t, err, out)
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2, out)
	assert.Equal(t, v1.DatasetID, vs[1].DatasetID, "the cycle continues the dataset")
	assert.Equal(t, v1.VersionOrdinal+1, vs[1].VersionOrdinal)
}

// TestGhostshipRun_AnEntryThatIsntMovedIsNamed pins #1939's move where it
// can't be made. A writer that can't read its manifests would start a new
// dataset without the entry, so when moving it fails, the cycle is refused,
// naming the entry and why, until it can be moved. A writer that reads its
// manifests doesn't need it: it finds the dataset in S3, and the failure is
// a note. A file under the key as written that isn't an entry is left, and
// named, and the cycle starts a new dataset, as the heartbeat says.
func TestGhostshipRun_AnEntryThatIsntMovedIsNamed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		writeOnly bool
		notEntry  bool // the file under the key as written isn't an entry; otherwise its move fails
	}{
		{name: "the move fails, a write-only writer", writeOnly: true},
		{name: "the move fails, a reading writer"},
		{name: "not an entry, a write-only writer", writeOnly: true, notEntry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			cache := t.TempDir()
			src, prefix, v1, legacy := relativeDataset1939(t, e, cache)
			touchFile(t, src, "d.txt", "cargoship-test 1939 d, v2\n", time.Now().Add(-time.Hour))
			store, err := manifestcache.NewStore(cache)
			require.NoError(t, err)
			abs := legacy
			abs.SourcePath = src
			blocker := store.EntryPath(abs) + ".tmp" // a directory where the move writes its temp file
			if tc.notEntry {
				require.NoError(t, os.WriteFile(store.EntryPath(legacy), []byte("{truncated"), 0o600))
			} else {
				require.NoError(t, os.Mkdir(blocker, 0o700))
			}
			if tc.writeOnly {
				writeOnlyEndpoint(t, prefix)
			}
			run := func() (string, error) {
				return runGhostship(t, "run", "src", "s3://"+e.bucket+"/ro", "--writer-id", "w1", "--once",
					"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", cache)
			}
			out, err := run()
			t.Log(out)
			vs := deletionTestVersions(t, e, prefix)
			const named = "could not move the manifest cache entry of watch path src, which an agent before " +
				"v0.52.0 keyed by the path as written"
			switch {
			case tc.notEntry:
				require.NoError(t, err, out)
				assert.Contains(t, out, named)
				assert.Contains(t, out, "not an entry for the key it is stored under")
				require.Len(t, vs, 2)
				assert.NotEqual(t, v1.DatasetID, vs[1].DatasetID, "no entry, so a new dataset")
				st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, prefix)
				require.NoError(t, err)
				require.True(t, found)
				require.Len(t, st.Sources, 1)
				assert.Contains(t, st.Sources[0].Warning, "so this cycle starts a new dataset", "the heartbeat says so")
				after, rErr := os.ReadFile(store.EntryPath(legacy))
				require.NoError(t, rErr)
				assert.Equal(t, "{truncated", string(after), "the file is left as it was")
			case tc.writeOnly:
				require.Error(t, err, out)
				assert.Contains(t, err.Error(), named)
				assert.Contains(t, err.Error(), "so it is refused until the entry can be moved")
				assert.Len(t, vs, 1, "no new dataset is started")
				_, err = store.LoadIdentity(legacy)
				assert.NoError(t, err, "the entry stays under the key as written")

				require.NoError(t, os.Remove(blocker))
				out, err = run()
				require.NoError(t, err, out)
				vs = deletionTestVersions(t, e, prefix)
				require.Len(t, vs, 2, out)
				assert.Equal(t, v1.DatasetID, vs[1].DatasetID, "once it is moved, the cycle continues the dataset")
			default:
				require.NoError(t, err, out)
				assert.Contains(t, out, named, "a note")
				require.Len(t, vs, 2)
				assert.Equal(t, v1.DatasetID, vs[1].DatasetID, "the dataset is found in S3")
			}
		})
	}
}
