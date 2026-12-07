package cmd

import (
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
	cached := previousManifestResolution{source: deltaSourceNone, identity: dataset, note: "entry at an older schema"}
	local := []manifest.FileInfo{{Path: "/src/a.txt"}}
	for _, tc := range []struct {
		name     string
		prev     previousManifestResolution
		previous *manifest.Manifest
		local    []manifest.FileInfo
	}{
		{name: "an incremental", prev: cached, previous: dataset},
		{name: "a first version", prev: previousManifestResolution{source: deltaSourceNone}},
		{name: "a dataset of no files", prev: previousManifestResolution{source: deltaSourceNone,
			identity: &manifest.Manifest{UploadID: "u-empty"}}},
		{name: "a source with files", prev: cached, local: local},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := emptyFullVersion(syncRunParams{trackDeletes: true}, tc.prev, expiredCheck{}, false, tc.previous,
				tc.local, "the warning as it was")
			require.NoError(t, err)
			assert.Equal(t, "the warning as it was", got)
		})
	}

	p := syncRunParams{sourcePath: "/src"}
	got, err := emptyFullVersion(p, cached, expiredCheck{}, false, nil, nil, "a full version's claim")
	require.NoError(t, err)
	assert.Equal(t, "this cycle would upload a full version of the dataset since this source's manifest cache entry, "+
		"as of upload u-1894, couldn't be used (entry at an older schema), but the source holds no files, and a full "+
		"version of none records nothing, so the cycle writes nothing, and the dataset still holds every file it holds "+
		"now", got, "without track_deletes, a warning in place of the claim")

	p.trackDeletes = true
	_, err = emptyFullVersion(p, cached, expiredCheck{}, false, nil, nil, "")
	assert.ErrorContains(t, err, "refusing to upload a full version of /src in place of upload u-1894: the source "+
		"holds no files")
	assert.ErrorContains(t, err, "couldn't be used (entry at an older schema)")

	// #1929 review: a version the cache builds on that can't be built on is
	// said as checkCachedParent says it, not as one fixed cause.
	gone := cached
	gone.source, gone.gone = deltaSourceCache, "the record of the versions this writer found rewritten can't be used"
	_, err = emptyFullVersion(p, gone, expiredCheck{}, false, nil, nil, "")
	assert.ErrorContains(t, err, "The cycle would upload a full version since the record of the versions this writer "+
		"found rewritten can't be used. Check")
	assert.NotContains(t, err.Error(), "was deleted")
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
	assert.True(t, strings.HasPrefix(rewriteLostWarning(p, r, gone), cause+". "), "rewriteLostWarning")
	assert.True(t, strings.HasPrefix(prunedRewriteLostWarning(p, r, gone), cause+", and its manifest is gone"),
		"prunedRewriteLostWarning")
}
