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
)

// emptyFull1894 is a writer whose next cycle would upload a full version
// that continues its dataset (#1454), with its source emptied.
type emptyFull1894 struct {
	p        syncRunParams
	root     string // the source, as the refusal names it
	replaced string // the version the full version would replace
	cause    string // part of what the cycle says made it a full version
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
	return emptyFull1894{p: p, root: p.sourcePath, replaced: head, cause: "the version this source's manifest cache builds on"}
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
		cause: "had expired, and couldn't be re-validated"}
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
	const stillHolds = "the dataset still holds every file it holds now"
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
		{name: "an expired entry, track_deletes", setup: expired1894, trackDeletes: true},
		{name: "an expired entry, track_deletes, dry run", setup: expired1894, trackDeletes: true, dryRun: true},
		{name: "an expired entry", setup: expired1894},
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
				assert.ErrorContains(t, err, "refusing to upload a full version of "+c.root+" in place of upload "+
					c.replaced+": the source holds no files")
				assert.ErrorContains(t, err, c.cause, "the refusal names the cause")
				assert.NotContains(t, err.Error(), "uploads every file again")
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
