package cmd

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestEmptyFullVersion pins when #1894's check applies: a cycle of an empty
// source whose version would be a full version that continues a dataset
// holding files. Any other cycle keeps its warning as it is.
func TestEmptyFullVersion(t *testing.T) {
	dataset := &manifest.Manifest{UploadID: "u-1894", Files: []manifest.FileEntry{{Path: "/src/a.txt"}}}
	cached := previousManifestResolution{source: deltaSourceNone, identity: dataset}
	local := []manifest.FileInfo{{Path: "/src/a.txt"}}
	for _, tc := range []struct {
		name     string
		prev     previousManifestResolution
		previous *manifest.Manifest
		local    []manifest.FileInfo
	}{
		{name: "an incremental", prev: cached, previous: dataset},
		{name: "a first version", prev: previousManifestResolution{source: deltaSourceNone}},
		{name: "a source with files", prev: cached, local: local},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := emptyFullVersion(syncRunParams{trackDeletes: true}, tc.prev, expiredCheck{}, false, tc.previous,
				tc.local, "the warning as it was")
			require.NoError(t, err)
			assert.Equal(t, "the warning as it was", got)
		})
	}

	// #1929 review round 4: a dataset of no files, emptied, gets a full
	// version of none, which records nothing, so the cycle writes nothing.
	// Its warning said the cycle starts a new dataset, or uploads every file
	// again, so it says nothing, and refuses nothing.
	none := &manifest.Manifest{UploadID: "u-empty", DatasetID: "ds-empty"}
	for _, tc := range []struct {
		name string
		prev previousManifestResolution
	}{
		{name: "continued", prev: previousManifestResolution{source: deltaSourceNone, identity: none}},
		{name: "a gone cached version", prev: previousManifestResolution{source: deltaSourceCache, identity: none,
			gone: "upload u-empty, the version the cache builds on, was deleted"}},
		{name: "left by drop_encryption", prev: previousManifestResolution{source: deltaSourceNone, identity: none,
			dropped: none}},
	} {
		for _, trackDeletes := range []bool{false, true} {
			got, err := emptyFullVersion(syncRunParams{sourcePath: "/src", trackDeletes: trackDeletes}, tc.prev,
				expiredCheck{}, false, nil, nil, "a full version's claim")
			require.NoError(t, err, "%s, track_deletes %t", tc.name, trackDeletes)
			assert.Empty(t, got, "%s, track_deletes %t: the cycle writes nothing", tc.name, trackDeletes)
		}
	}

	// #1929 review round 3: an entry at an older schema names the dataset
	// alone (#1586), with no upload and no files, so whether the dataset
	// holds files isn't known. It isn't left alone as a dataset of none.
	older := previousManifestResolution{source: deltaSourceNone, identity: &manifest.Manifest{DatasetID: "ds-1894",
		VersionOrdinal: 2}, note: "manifestcache: entry schema 3, want 4 (ignoring)"}
	p := syncRunParams{sourcePath: "/src"}
	got, err := emptyFullVersion(p, older, expiredCheck{}, false, nil, nil, "a full version's claim")
	require.NoError(t, err)
	assert.Equal(t, "this cycle would upload a full version of the dataset since this source's manifest cache entry "+
		"is at an older schema, so it names only dataset ds-1894, and not its files (manifestcache: entry schema 3, "+
		"want 4 (ignoring)), but the source holds no files, and a full version of none records nothing, so the cycle "+
		"writes nothing, and the dataset still holds every file it holds now", got,
		"without track_deletes, a warning in place of the claim")

	p.trackDeletes = true
	_, err = emptyFullVersion(p, older, expiredCheck{}, false, nil, nil, "")
	assert.ErrorContains(t, err, "refusing to upload a full version of /src that continues dataset ds-1894: the "+
		"source holds no files")
	assert.ErrorContains(t, err, "is at an older schema, so it names only dataset ds-1894")
	assert.ErrorContains(t, err, "delete the dataset's versions with `cargoship delete`")

	// #1929 review: a version the cache builds on that can't be built on is
	// said as checkCachedParent says it, not as one fixed cause.
	gone := cached
	gone.source, gone.gone = deltaSourceCache, "the record of the versions this writer found rewritten can't be used"
	_, err = emptyFullVersion(p, gone, expiredCheck{}, false, nil, nil, "")
	assert.ErrorContains(t, err, "The cycle would upload a full version since the record of the versions this writer "+
		"found rewritten can't be used. Check")
	assert.NotContains(t, err.Error(), "was deleted")

	// #1929 review round 3: an expired entry's cause is why it couldn't be
	// re-validated, as expiredCheck.warning says it. A listing S3 denied is
	// fixed with the policy that lets the writer list its prefix, and a later
	// cycle then builds on the entry: a delete is not the way.
	expired := cached
	expiry := expiredCheck{entry: dataset, denied: errors.New("api error AccessDenied: cargoship-test 1929")}
	got, err = emptyFullVersion(syncRunParams{sourcePath: "/src", bucket: "b", prefix: "p"}, expired, expiry, false,
		nil, nil, "")
	require.NoError(t, err)
	assert.Contains(t, got, "since the manifest cache entry for this source, as of upload u-1894, had expired, and "+
		"listing s3://b/p/uploads/ to check it was denied (api error AccessDenied: cargoship-test 1929). Give this "+
		"writer's role the policy `cargoship ghostship iam-policy --write-only` prints")
	_, err = emptyFullVersion(syncRunParams{sourcePath: "/src", bucket: "b", prefix: "p", trackDeletes: true}, expired,
		expiry, false, nil, nil, "")
	assert.ErrorContains(t, err, "Give this writer's role the policy `cargoship ghostship iam-policy --write-only` "+
		"prints")
	assert.NotContains(t, err.Error(), "cargoship delete", "the policy is the way, not a delete")

	// Data objects gone are named. The full version that would record them
	// isn't written, so nothing says what it does.
	expiry = expiredCheck{entry: dataset, named: 2, missing: []string{"p/uploads/u-1894/k"},
		unstamped: []string{"u-1893"}}
	_, err = emptyFullVersion(syncRunParams{sourcePath: "/src", bucket: "b", prefix: "p", trackDeletes: true}, expired,
		expiry, false, nil, nil, "")
	assert.ErrorContains(t, err, "had expired, and 1 of the 2 data objects it names is no longer in s3://b/p "+
		"(p/uploads/u-1894/k)")
	assert.ErrorContains(t, err, "delete the dataset's versions with `cargoship delete`")
	assert.NotContains(t, err.Error(), "The full version records them", "it records nothing")
	assert.NotContains(t, err.Error(), "couldn't be re-validated", "it says why")
}

// TestRewriteLostCause_IsWhatTheWarningsSayFirst keeps #1929's cause of a
// rewritten version's lost objects the opening of both warnings that say
// it, which spell it out rather than build on it.
func TestRewriteLostCause_IsWhatTheWarningsSayFirst(t *testing.T) {
	r := manifestcache.Rewrite{UploadID: "u-1929", At: time.Unix(0, 0), Files: 2,
		Objects: []string{"p/uploads/u-1929/k", "p/uploads/u-1929/l"}}
	gone := []string{"p/uploads/u-1929/k"}
	p := syncRunParams{bucket: "b", prefix: "p"}
	cause := rewriteLostCause(r, gone)
	assert.True(t, strings.HasPrefix(rewriteLostWarning(p, r, gone, false), cause+". "), "rewriteLostWarning")
	assert.True(t, strings.HasPrefix(rewriteLostWarning(p, r, gone, true), cause+". "), "of an ancestor (#1802)")
	assert.True(t, strings.HasPrefix(prunedRewriteLostWarning(p, r, gone), cause+", and its manifest is gone"),
		"prunedRewriteLostWarning")
}

// TestEmptyFullCause pins what #1894's refusal says of each other cause of a
// full version, and what drop_encryption's says of a dataset that holds
// files (#1929 review round 4).
func TestEmptyFullCause(t *testing.T) {
	dataset := &manifest.Manifest{UploadID: "u-1894", DatasetID: "ds-1894", SourcePath: "/elsewhere",
		Files: []manifest.FileEntry{{Path: "/src/a.txt"}}}
	p := syncRunParams{sourcePath: "/src", trackDeletes: true}
	for _, tc := range []struct {
		name      string
		prev      previousManifestResolution
		otherRoot bool
		want      string
	}{
		{"another root", previousManifestResolution{identity: dataset}, true, "upload u-1894, the version it would " +
			"build on, records its source root as /elsewhere, and this cycle records /src, so a version built on it " +
			"would record two roots"},
		{"legacy chunks", previousManifestResolution{identity: dataset, legacy: true}, false, "the version chain " +
			"of upload u-1894 has chunks at the \"//\" keys cargoship wrote before #1012"},
		// #2139 review: a chunked version that records "/p" didn't store its
		// chunks at "//" keys.
		{"a chunked version that records /p", previousManifestResolution{identity: dataset, legacy: true,
			legacyClause: (&legacyChunksError{uploadID: "u-2132", prefix: "/p", bucket: "b", readPrefix: "p",
				held: true}).chainClause()}, false, "the version chain of upload u-1894 has a chunked version, " +
			"upload u-2132, that records the prefix \"/p\", which a release before v0.44.0 saved for an upload to " +
			"s3://b//p, and `create upload` before v0.45.0 for --prefix /p (#2132), which a cycle doesn't build on " +
			"(#1642)"},
		{"an entry changed between reads", previousManifestResolution{identity: dataset, note: "cargoship-test 1929"},
			false, "this source's manifest cache entry, as of upload u-1894, couldn't be used (cargoship-test 1929)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := emptyFullVersion(p, tc.prev, expiredCheck{}, tc.otherRoot, nil, nil, "")
			assert.ErrorContains(t, err, "refusing to upload a full version of /src in place of upload u-1894")
			assert.ErrorContains(t, err, "The cycle would upload a full version since "+tc.want)
			assert.ErrorContains(t, err, "delete the dataset's versions with `cargoship delete`")
		})
	}

	dropped := previousManifestResolution{dropped: dataset}
	_, err := emptyFullVersion(p, dropped, expiredCheck{}, false, nil, nil, "")
	assert.ErrorContains(t, err, "refusing to start a new dataset of /src with a full version, as drop_encryption "+
		"on this watch path asks, with weaker encryption than upload u-1894, the newest version of dataset ds-1894")
	p.trackDeletes = false
	got, err := emptyFullVersion(p, dropped, expiredCheck{}, false, nil, nil, "it started a new dataset")
	require.NoError(t, err)
	assert.Contains(t, got, "so the cycle writes nothing, and dataset ds-1894, which drop_encryption leaves as it "+
		"is, still holds every file it holds now")
	assert.NotContains(t, got, "started")
}

// TestExpiredCheckWhy pins each cause expiredCheck.why gives of an entry
// that couldn't be re-validated, and the one it says the full version fixes
// (#1929 review round 3).
func TestExpiredCheckWhy(t *testing.T) {
	p := syncRunParams{bucket: "b", prefix: "p"}
	for _, tc := range []struct {
		name      string
		c         expiredCheck
		why, next string
	}{
		{"denied", expiredCheck{denied: errors.New("AccessDenied")},
			"listing s3://b/p/uploads/ to check it was denied (AccessDenied)", ""},
		{"unread", expiredCheck{unread: errors.New("kms:Decrypt")},
			"this writer can't read the manifests of its versions to check that the dataset restores (kms:Decrypt)",
			"The full version starts one, so the next expiry can be checked"},
		{"missing, unjudged", expiredCheck{named: 3, missing: []string{"k1", "k2"}, unjudged: []string{"u-1"}},
			"2 of the 3 data objects it names are no longer in s3://b/p (k1, k2); the manifest of upload u-1, which " +
				"held them, is gone too", ""},
		{"gone", expiredCheck{gone: []string{"u-1", "u-2"}},
			"the manifest of uploads u-1, u-2, which a restore of it reads, are gone", ""},
		{"replaced", expiredCheck{replaced: []string{"u-1"}},
			"the manifest of upload u-1, which a restore of it reads, has been replaced since this writer recorded it", ""},
		{"unstamped", expiredCheck{unstamped: []string{"u-1"}},
			"the entry records no size and ETag of the manifest of upload u-1",
			"The full version records them, so the next expiry can be checked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			why, next := tc.c.why(p)
			assert.Contains(t, why, tc.why)
			assert.Equal(t, tc.next, next)
		})
	}
	why, _ := expiredCheck{gone: []string{"u-1"}, replaced: []string{"u-2"}}.why(p)
	assert.Contains(t, why, "is gone, and the manifest of upload u-2", "the causes are joined")
}
