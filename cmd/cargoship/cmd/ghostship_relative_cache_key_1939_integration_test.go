//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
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
// #3170 review, round 4, rule C: an entry that doesn't decode, a torn one,
// is damage of a cache's record, and the cycle's Save, with S3's stamp of
// the version it stored, replaces it, and says so in that cycle's
// heartbeat, once; the next cycle continues the new dataset. Round 3 kept
// it, so every cycle started a new dataset, until it was removed. One the
// file system won't give up is kept, and each cycle's heartbeat says so,
// with its file and the way on (round 3, item 4), which `fleet status
// --json` shows.
func TestGhostshipRun_ANewDatasetOfAWriteOnlyWriterIsNamed(t *testing.T) {
	clearCache := func(t *testing.T, cache string) {
		require.NoError(t, os.RemoveAll(cache), "the cache directory cleared")
	}
	const unusable = "its manifest cache entry for this watch path can't be used, nor read for the dataset it names"
	for _, tc := range []struct {
		name, why string
		lose      func(t *testing.T, cache string)
		args      []string
		// entry is set for an entry the cycle finds and can't use: made
		// so by damage, which gives the path of its file, and kept when
		// the cycle keeps it as it is, as it can't read it.
		damage func(t *testing.T, path string)
		kept   bool
	}{
		{name: "the entry lost", why: "its manifest cache has no entry for this watch path", lose: clearCache},
		{name: "the entry unreadable", why: unusable, damage: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
		}},
		{name: "the entry can't be read", why: unusable, kept: true, damage: func(t *testing.T, path string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a mode that refuses its owner a read")
			}
			require.NoError(t, os.Chmod(path, 0o000))
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		}},
		{name: "no manifest cache", why: "it keeps no manifest cache (--no-manifest-cache)", lose: clearCache,
			args: []string{"--no-manifest-cache"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var entry string
			if tc.damage != nil {
				tc.lose = func(t *testing.T, cache string) {
					entries, err := filepath.Glob(filepath.Join(cache, "*.json"))
					require.NoError(t, err)
					require.Len(t, entries, 1)
					entry = entries[0]
					tc.damage(t, entry)
				}
			}
			e := newUploadEmulator(t)
			prefix := pipeline.WriterPrefix("ro", "w1")
			writeOnlyEndpoint(t, prefix)
			src := writeSourceTree(t, files1782)
			cache := filepath.Join(t.TempDir(), "cache")
			var out string
			cycle := func(change string) (fleet.SourceStatus, []*manifest.Manifest) {
				t.Helper()
				if change != "" {
					touchFile(t, src, "a.txt", change, time.Now().Add(-time.Hour))
				}
				var err error
				out, err = runGhostship(t, append([]string{"run", src, "s3://" + e.bucket + "/ro", "--writer-id", "w1",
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
			if entry != "" {
				// #3170 review, round 4, rule C, and round 3, item 4: what the
				// cycle did with the entry is the heartbeat's, which `fleet
				// status --json` shows, with the entry's file.
				said := "replaced the manifest cache entry, " + entry + ", which was damaged"
				if tc.kept {
					said = "kept the manifest cache entry, " + entry + ", as it is, not written over"
				}
				assert.Contains(t, ss.Warning, said, "the heartbeat says what the cycle did with the entry")
				status, _, err := runFleetStatus(t, "s3://"+e.bucket+"/ro", "--json")
				require.NoError(t, err)
				assert.Contains(t, status, jsonText3170(t, said), "and fleet status --json shows it")
				if tc.kept {
					way := "remove it, and the next cycle that reads the store records the entry anew"
					assert.Contains(t, ss.Warning, way, "with the way on")
					assert.Contains(t, status, jsonText3170(t, way))
				}
			}

			ss, vs = cycle("cargoship-test 1939 a, v3\n")
			require.Len(t, vs, 3)
			switch {
			case tc.kept:
				// One it can't read is kept as it is, so each cycle is a miss,
				// and says so, with the way on, until it can be read again.
				assert.NotEqual(t, vs[1].DatasetID, vs[2].DatasetID, "while the entry is kept, every cycle starts one")
				assert.Contains(t, ss.Warning, "kept the manifest cache entry, "+entry+", as it is, not written over")
			case tc.args == nil:
				assert.Equal(t, vs[1].DatasetID, vs[2].DatasetID, "the next cycle continues the new dataset")
				assert.Empty(t, ss.Warning, "and says nothing of it, nor of the replaced entry again")
			default:
				assert.NotEqual(t, vs[1].DatasetID, vs[2].DatasetID, "without a cache every cycle starts one")
				assert.Contains(t, ss.Warning, tc.why, "and says so")
			}
		})
	}
}

// jsonText3170 is s as a JSON string holds it, without its quotes.
func jsonText3170(t *testing.T, s string) string {
	t.Helper()
	data, err := json.Marshal(s)
	require.NoError(t, err)
	return strings.Trim(string(data), `"`)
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

// TestGhostshipRun_RefusesTheEntryOfARelativeWatchPath pins #3170's review,
// finding 5, through the agent: an agent before v0.52.0 keyed the manifest
// cache entry of watch path "src" by the path as written, and #1939 moved it
// to the absolute path's key. #3170 removed the move, and the agent stopped
// looking under that key, so a writer that can't read its manifests found no
// entry, and its cycle stored a full version in a new dataset, beside the one
// the entry names, with every file uploaded again. The agent still looks
// there, and refuses the cycle, exit 1, naming the entry, with the floor's way
// on; it uploads nothing, and leaves the entry where it was, as it was.
func TestGhostshipRun_RefusesTheEntryOfARelativeWatchPath(t *testing.T) {
	for _, writeOnly := range []bool{true, false} {
		name := "a reading writer"
		if writeOnly {
			name = "a write-only writer"
		}
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			cache := t.TempDir()
			src, prefix, _, legacy := relativeDataset1939(t, e, cache)
			store, err := manifestcache.NewStore(cache)
			require.NoError(t, err)
			path := store.EntryPath(legacy)
			before := string(asFloorFile(t, path, "")) // as v0.51.1 wrote it, with no floor
			touchFile(t, src, "d.txt", "cargoship-test 3170 d, v2\n", time.Now().Add(-time.Hour))
			if writeOnly {
				writeOnlyEndpoint(t, prefix)
			}
			stored := e.keys(t, prefix+"/")

			out, err := runGhostship(t, "run", "src", "s3://"+e.bucket+"/ro", "--writer-id", "w1", "--once",
				"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", cache)
			t.Log(out)
			require.Error(t, err, "the cycle went on past the entry as written: %s", out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.ErrorIs(t, err, floor.ErrBelow)
			assert.Contains(t, err.Error(), path+": "+floor.Message, "the refusal names the entry")
			assert.Contains(t, err.Error(), "move each file named here out of the manifest cache directory")
			assert.Equal(t, 1, strings.Count(err.Error(), "move each file named here"), "the way on, once")
			assert.Equal(t, stored, e.keys(t, prefix+"/"), "nothing is uploaded")
			after, rErr := os.ReadFile(path) // #nosec G304 -- the test's own file
			require.NoError(t, rErr, "the entry is where it was")
			assert.Equal(t, before, string(after), "and as it was")
			abs := legacy
			abs.SourcePath = src
			assert.NoFileExists(t, store.EntryPath(abs), "nothing is written under the absolute path's key")
		})
	}
}
