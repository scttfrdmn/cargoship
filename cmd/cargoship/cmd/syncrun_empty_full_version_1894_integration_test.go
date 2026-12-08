//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// emptyFull1894 is a writer whose next cycle would upload a full version
// that continues its dataset (#1454), with its source emptied.
type emptyFull1894 struct {
	p        syncRunParams
	root     string // the source, as the refusal names it
	replaced string // the version the full version would replace
	cause    string // part of what the cycle says made it a full version
	// refusal is how the refusal starts, when it isn't "refusing to upload a
	// full version of <root> in place of upload <replaced>" (#1929 review).
	refusal string
	wrong   string // what the cycle mustn't say made it one
}

// emptySource1894 removes every file under root.
func emptySource1894(t *testing.T, root string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Remove(path)
	}))
}

// otherRoot1894: a version an agent before v0.52.0 recorded of "./src",
// whose next cycle, of "/abs/src", would record a second root (#1803 review
// round 2). A cycle reaches the full version only with a change, so with
// track_deletes.
func otherRoot1894(t *testing.T, e *uploadEmulator) emptyFull1894 {
	t.Helper()
	ctx := context.Background()
	parent := uncleanRootTree(t)
	root := filepath.Join(parent, "src")
	p := fleetCycleParams(t, e, "src", e.s3)
	p.manifestCache = nil // the version is read from S3, as stored
	p.sourcePath = "./src"
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
	require.NoError(t, err)
	m1.SourcePath = "./src" // as written, as a writer before #1782 recorded it
	require.NoError(t, m1.UploadToS3(ctx, e.s3, true))
	p.sourcePath = root
	emptySource1894(t, root)
	return emptyFull1894{p: p, root: root, replaced: v1, cause: "records its source root as ./src, and this cycle records " +
		filepath.ToSlash(root)}
}

// legacy1894: a chain read from S3 whose chunks sit at the pre-#1012 "//"
// keys, which a cycle doesn't build on (#1642).
func legacy1894(t *testing.T, e *uploadEmulator) emptyFull1894 {
	t.Helper()
	src := t.TempDir()
	p := fleetCycleParams(t, e, src, e.s3)
	legacy := legacySlashedVersionAt(t, e, p.prefix, p.sourcePath, "a.txt", "b.txt")
	return emptyFull1894{p: p, root: p.sourcePath, replaced: legacy.UploadID, cause: `chunks at the "//" keys`}
}

// gone1894: a write-only writer whose cached version was deleted (#1561).
func gone1894(t *testing.T, e *uploadEmulator) emptyFull1894 {
	t.Helper()
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1894 a\n", "b.txt": "cargoship-test 1894 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 1894 a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource, "the write-only writer diffs against its cache")
	head := res.Result.UploadID
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+head, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	emptySource1894(t, src)
	return emptyFull1894{p: p, root: p.sourcePath, replaced: head, cause: "upload " + head + ", the version this " +
		"source's manifest cache builds on, is no longer in s3://" + e.bucket + "/" + p.prefix + " (it was deleted)"}
}

// readsFromGone1894: a write-only writer whose cached version reads files
// from a version deleted with --allow-dependents (#1643). #1929 review: the
// cause names that version.
func readsFromGone1894(t *testing.T, e *uploadEmulator) emptyFull1894 {
	t.Helper()
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1894 a\n", "b.txt": "cargoship-test 1894 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 1894 a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource, "the write-only writer diffs against its cache")
	v1, head := first.Result.UploadID, res.Result.UploadID
	// #1891 review round 2: head no longer resolves without v1, so it keeps
	// none of v1's files, and its sync doesn't track deletes.
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v1, "--yes", "--allow-dependents",
		"--allow-dropping-files", "--region", testRegion)
	require.NoError(t, err, out)
	emptySource1894(t, src)
	return emptyFull1894{p: p, root: p.sourcePath, replaced: head, cause: "upload " + head + ", the version this " +
		"source's manifest cache builds on, reads files from upload " + v1 + ", which is no longer in s3://" +
		e.bucket + "/" + p.prefix}
}

// rewrites1894: a write-only writer whose record of the versions it found
// rewritten since it cached them can't be used, as a corrupt one can't
// (#1758): the cycle can't check their data, so it uploads a full version
// (checkRewrites). #1929 review: that was said to be a deletion.
func rewrites1894(t *testing.T, e *uploadEmulator) emptyFull1894 {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1894 a\n", "b.txt": "cargoship-test 1894 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(rewritesRecordPath(t, p), []byte("not json"), 0o600))
	emptySource1894(t, src)
	return emptyFull1894{p: p, root: p.sourcePath, replaced: res.Result.UploadID, cause: "the record of the " +
		"versions this writer found rewritten since it cached them, and built on, can't be used (", wrong: "was deleted"}
}

// drop1894: a writer of a dataset with an encrypted manifest whose config
// drops the encryption with drop_encryption (#1641), so the cycle starts a
// new dataset with a full version. #1929 review: of an empty source that
// writes nothing, while the heartbeat said the cycle started one.
func drop1894(t *testing.T, e *uploadEmulator) emptyFull1894 {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1894 a\n", "b.txt": "cargoship-test 1894 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.enc = syncEncryption{kmsKeyID: e.newKey(t), encryptManifest: true, kmsClient: e.kms}
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	p.enc, p.dropEncryption = syncEncryption{kmsClient: e.kms}, true
	emptySource1894(t, src)
	return emptyFull1894{p: p, root: p.sourcePath, replaced: res.Result.UploadID,
		refusal: "refusing to start a new dataset of " + src + " with a full version, as drop_encryption on this " +
			"watch path asks",
		cause: "with weaker encryption than upload " + res.Result.UploadID + ", the newest version of ",
		wrong: "started a new dataset"}
}

// olderSchema1894: a write-only writer whose manifest cache entry is at an
// older schema, as after a SchemaVersion bump, which names the dataset alone
// (#1586). #1929 review round 3: with no files to go by, the cycle was taken
// for one of a dataset of none, and said nothing.
func olderSchema1894(t *testing.T, e *uploadEmulator) emptyFull1894 {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1894 a\n", "b.txt": "cargoship-test 1894 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 1)
	rewriteCacheEntryField(t, p.manifestCache, "schema_version", manifestcache.SchemaVersion-1)
	emptySource1894(t, src)
	return emptyFull1894{p: p, root: p.sourcePath, replaced: res.Result.UploadID,
		refusal: "refusing to upload a full version of " + src + " that continues dataset " + vs[0].DatasetID,
		cause:   "this source's manifest cache entry is at an older schema, so it names only dataset " + vs[0].DatasetID}
}

// expired1894: a write-only writer whose manifest cache entry expired and
// can't be re-validated, as a data object it names is gone (#1757).
func expired1894(t *testing.T, e *uploadEmulator) emptyFull1894 {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1894 a\n", "b.txt": "cargoship-test 1894 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	expireToAFullVersion(t, e, p)
	emptySource1894(t, src)
	return emptyFull1894{p: p, root: p.sourcePath, replaced: res.Result.UploadID,
		// #1929 review round 3: why it couldn't be, as the warning of a
		// cycle that uploads the full version says it.
		cause: "data objects it names is no longer in s3://" + e.bucket + "/" + p.prefix,
		wrong: "couldn't be re-validated"}
}

// TestRunOneSync_AnEmptySourceOnAFullVersionPath pins #1894. A cycle uploads
// a full version that continues its dataset when the version it would build
// on records another root, when its chain has pre-#1012 "//" chunks, when
// the version its manifest cache builds on is gone, and when its expired
// cache entry can't be re-validated. With allow_empty_source and an empty
// source, that full version records nothing: the cycle reported no changes,
// the dataset kept every file, and the heartbeat said nothing, or that the
// cycle "uploads every file again".
//
//   - With track_deletes, which asks for the files to be recorded deleted,
//     the cycle is refused, dry run included, as `cargoship sync` refuses
//     (refuseEmptyForce), and the refusal names the cause.
//   - Without it, as a drop folder is emptied, the dataset keeping its files
//     is what's meant: the cycle reports no changes, with one warning that
//     names the cause and says the dataset still holds its files.
//
// A chain of two roots is refused by refuseEmptyOnMixedRoots (#1870), and
// stays so.
func TestRunOneSync_AnEmptySourceOnAFullVersionPath(t *testing.T) {
	ctx := context.Background()
	const stillHolds = "still holds every file it holds now"
	for _, tc := range []struct {
		name         string
		setup        func(*testing.T, *uploadEmulator) emptyFull1894
		trackDeletes bool
		dryRun       bool
	}{
		{name: "another root, track_deletes", setup: otherRoot1894, trackDeletes: true},
		{name: "another root, track_deletes, dry run", setup: otherRoot1894, trackDeletes: true, dryRun: true},
		{name: "a legacy chain, track_deletes", setup: legacy1894, trackDeletes: true},
		{name: "a legacy chain", setup: legacy1894},
		{name: "a gone cached version, track_deletes", setup: gone1894, trackDeletes: true},
		{name: "a gone cached version", setup: gone1894},
		{name: "a version it reads files from gone, track_deletes", setup: readsFromGone1894, trackDeletes: true},
		{name: "a version it reads files from gone", setup: readsFromGone1894},
		{name: "a rewrites record that can't be used, track_deletes", setup: rewrites1894, trackDeletes: true},
		{name: "a rewrites record that can't be used", setup: rewrites1894},
		{name: "drop_encryption, track_deletes", setup: drop1894, trackDeletes: true},
		{name: "drop_encryption, track_deletes, dry run", setup: drop1894, trackDeletes: true, dryRun: true},
		{name: "drop_encryption", setup: drop1894},
		{name: "an expired entry, track_deletes", setup: expired1894, trackDeletes: true},
		{name: "an expired entry, track_deletes, dry run", setup: expired1894, trackDeletes: true, dryRun: true},
		{name: "an expired entry", setup: expired1894},
		{name: "an entry at an older schema, track_deletes", setup: olderSchema1894, trackDeletes: true},
		{name: "an entry at an older schema", setup: olderSchema1894},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			c := tc.setup(t, e)
			p := c.p
			p.allowEmptySource, p.trackDeletes, p.maxDeletePercent, p.dryRun = true, tc.trackDeletes, 100, tc.dryRun
			before := len(deletionTestVersions(t, e, p.prefix))

			res, err := runOneSync(ctx, p)
			assert.Len(t, deletionTestVersions(t, e, p.prefix), before, "no version is written")
			if tc.trackDeletes {
				require.Error(t, err, "the files can't be recorded deleted: %+v", res)
				t.Log(err)
				refusal := "refusing to upload a full version of " + c.root + " in place of upload " + c.replaced
				if c.refusal != "" {
					refusal = c.refusal
				}
				assert.ErrorContains(t, err, refusal)
				assert.ErrorContains(t, err, "the source holds no files, and a full version of none records nothing")
				assert.ErrorContains(t, err, c.cause, "the refusal names the cause")
				assert.NotContains(t, err.Error(), "uploads every file again")
				if c.wrong != "" {
					assert.NotContains(t, err.Error(), c.wrong, "it names the cause it has")
				}
				return
			}
			require.NoError(t, err)
			assert.True(t, res.NoChanges)
			w := heartbeatWarning(res)
			t.Log(w)
			assert.Contains(t, w, c.cause, "the warning names the cause")
			assert.Contains(t, w, stillHolds)
			assert.NotContains(t, w, "uploads every file again", "it uploads nothing")
			assert.NotContains(t, w, "This cycle uploads", "it uploads nothing")
			if c.wrong != "" {
				assert.NotContains(t, w, c.wrong, "it names the cause it has")
			}
		})
	}

	t.Run("a chain of two roots, track_deletes", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "writers/w1"
		_, b, _, m2 := mixedChain1870(t, e, prefix)
		emptySource1894(t, b)
		p := fleetCycleParams(t, e, b, e.s3)
		p.manifestCache = nil // the version is read from S3, as stored
		p.allowEmptySource, p.trackDeletes, p.maxDeletePercent = true, true, 100

		res, err := runOneSync(ctx, p)
		require.Error(t, err, "the files can't be recorded deleted: %+v", res)
		assert.ErrorContains(t, err, "refusing to record the files of "+b+" deleted on upload "+m2.UploadID)
		assert.Len(t, deletionTestVersions(t, e, prefix), 2, "no version is written")
	})
}
