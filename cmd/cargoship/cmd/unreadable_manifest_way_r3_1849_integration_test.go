//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// syncedVersions1849 syncs src to prefix n times, changing a file between
// syncs, and returns the upload IDs, oldest first: each builds on the one
// before.
func syncedVersions1849(t *testing.T, e *uploadEmulator, src, prefix string, n int) []string {
	t.Helper()
	require.NoError(t, e.sync(t, src, prefix))
	ids := syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 1)
	for i := 2; i <= n; i++ {
		touchFile(t, src, "a.txt", fmt.Sprintf("cargoship-test 1849 r3 a, v%d\n", i), time.Now().Add(-time.Duration(n-i+1)*time.Minute))
		require.NoError(t, e.sync(t, src, prefix))
		ids = append(ids, e.newUploadID(t, prefix, ids...))
	}
	return ids
}

// asANewerFormat1849 rewrites upload id's manifest as a newer major format
// version that changes the type of a field, files, could write it.
func asANewerFormat1849(t *testing.T, e *uploadEmulator, prefix, id string) {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	data, err := json.Marshal(m)
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(data, &raw))
	raw["version"] = "3.0"
	raw["files"] = map[string]any{"a.txt": map[string]any{"size": 1}}
	e.putRawManifest(t, prefix, id, raw)
}

// TestSync_ADamagedManifestAndANewerCargoshipsThatBuildsOnIt is the
// reviewer's probe 1 of #1849's review round 3, end to end. v1's manifest is
// damaged, a newer cargoship wrote v2's on v1, and v3 builds on v2. The way
// said of v2 "It isn't damaged, so don't remove it", then that v1's "can be
// removed by hand, which gives up its version": that gives up v2 and v3,
// and neither was named. v2 is written here as a newer major format that
// changes the type of a field (I2), which read as damaged, so its way was
// its removal. The way now names v2 and v3 as what removing v1's may also
// give up, and says to run the newer cargoship first.
func TestSync_ADamagedManifestAndANewerCargoshipsThatBuildsOnIt(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1849 r3 a\n", "b.txt": "cargoship-test 1849 r3 b\n"})
	const prefix = "unreadable-probe1-1849"
	v := syncedVersions1849(t, e, src, prefix, 3)
	asANewerFormat1849(t, e, prefix, v[1])
	damageManifest1849(t, e, prefix, v[0])

	err := e.sync(t, src, prefix)
	require.Error(t, err)
	t.Log(err)
	msg := err.Error()
	assert.ErrorIs(t, err, manifest.ErrNeedsNewerCargoship, "a newer format isn't damaged")
	// #3166 review round 9: the way on, to upgrade, is the listing's, once.
	assert.Contains(t, msg, "A newer cargoship wrote the manifest of upload "+v[1]+". It isn't damaged, so don't "+
		"remove it. Remove the damaged manifest here only after upgrading: the upgraded cargoship reads the whole "+
		"chain, so its refusal names every version the removal gives up.")
	assert.Equal(t, 1, strings.Count(msg, floor.NewerWayOn), "the way on, once: %s", msg)
	assert.Contains(t, msg, "removing upload "+v[0]+"'s may also give up uploads "+v[1]+", "+v[2]+".")
	assert.NotContains(t, msg, "removing upload "+v[1]+"'s", "the newer cargoship's manifest isn't to be removed")
}

// TestSync_TwoDamagedManifestsInOneChain is the reviewer's probe 2 of
// #1849's review round 3, end to end. v1's and v2's manifests are damaged,
// and v3 builds on v2. Only "removing upload v2's gives up upload v3" was
// said. If v2 is put back from an earlier object version but v1 can't be,
// removing v1's gives up v2 and v3, and neither was named.
func TestSync_TwoDamagedManifestsInOneChain(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1849 r3 a\n", "b.txt": "cargoship-test 1849 r3 b\n"})
	const prefix = "unreadable-probe2-1849"
	v := syncedVersions1849(t, e, src, prefix, 3)
	damageManifest1849(t, e, prefix, v[0])
	damageManifest1849(t, e, prefix, v[1])

	err := e.sync(t, src, prefix)
	require.Error(t, err)
	t.Log(err)
	msg := err.Error()
	assert.Contains(t, msg, "removing upload "+v[1]+"'s gives up upload "+v[2]+".")
	assert.Contains(t, msg, "removing upload "+v[0]+"'s may also give up uploads "+v[1]+", "+v[2])
	assert.Contains(t, msg, "removing upload "+v[1]+"'s may also give up upload "+v[0])
	assert.Contains(t, msg, "Delete refuses on the same grounds; pass --allow-unreadable only once you know none of "+
		"them builds on the upload")
}

// TestSync_TheVersionsAManifestRemovalGivesUpAreNamedNewestFirst pins N1 of
// #1849's review round 3: the versions a removal gives up came in listing
// order, by upload ID, a date and a random suffix, while the way said to
// delete them newest first. They are named newest first, and the way says to
// delete them in the order named.
func TestSync_TheVersionsAManifestRemovalGivesUpAreNamedNewestFirst(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1849 r3 a\n", "b.txt": "cargoship-test 1849 r3 b\n"})
	const prefix = "unreadable-order-1849"
	v := syncedVersions1849(t, e, src, prefix, 5)
	damageManifest1849(t, e, prefix, v[0])

	err := e.sync(t, src, prefix)
	require.Error(t, err)
	t.Log(err)
	assert.Contains(t, err.Error(), fmt.Sprintf("removing upload %s's gives up uploads %s, %s, %s, %s.", v[0], v[4], v[3], v[2], v[1]))
	assert.Contains(t, err.Error(), "delete the versions given up first, in the order named")
}
