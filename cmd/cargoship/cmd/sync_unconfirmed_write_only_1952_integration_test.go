//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeOnlyOver is a write-only role, as before #1561 (no GetObject or
// HeadObject on its manifests), whose requests go to endpoint.
func writeOnlyOver(e *uploadEmulator, endpoint, prefix string) *s3.Client {
	return fleetRoleS3(s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) }), prefix, nil)
}

// TestRunOneSync_AWriteOnlyWritersUnconfirmedVersionIsBuiltOn pins #1952. A
// writer whose role can't read its own manifests had a manifest write whose
// response was lost after S3 stored it: the read-back that settles it was
// denied, so the cycle said the version "may or may not be stored", and left
// its manifest cache on the version before. The next cycle built on that
// again, and wrote a sibling: a second version of the same ordinal and
// parent, recording the same change, after the pipeline uploaded every
// changed file again. The cycle now records the version it couldn't
// confirm, and the next one lists its key, finds the manifest it sent, and
// builds on it.
func TestRunOneSync_AWriteOnlyWritersUnconfirmedVersionIsBuiltOn(t *testing.T) {
	for _, tc := range []struct {
		name string
		// change makes the second cycle's change in src; nil makes the first
		// cycle the one whose write is lost.
		change func(t *testing.T, src string, want map[string]string)
	}{
		{name: "a deletion-only version", change: func(t *testing.T, src string, want map[string]string) {
			require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
			delete(want, "b.txt")
		}},
		{name: "a pipeline version", change: func(t *testing.T, src string, want map[string]string) {
			want["a.txt"] = "cargoship-test a, changed\n"
			touchFile(t, src, "a.txt", want["a.txt"], time.Now().Add(-time.Hour))
		}},
		{name: "a first, full version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			want := map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"}
			src := writeSourceTree(t, want)
			p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
			p.trackDeletes = true
			var known []string
			if tc.change != nil {
				first, err := runOneSync(ctx, p)
				require.NoError(t, err)
				known = append(known, first.Result.UploadID)
				tc.change(t, src, want)
			}

			lp := newLostManifestProxy(t, e, p.prefix, false, known...)
			lost := p
			lost.s3Client = writeOnlyOver(e, lp.url, p.prefix)
			res, err := runOneSync(ctx, lost)
			key, _, stored, _ := lp.counts()
			require.True(t, stored, "the proxy must have stored the version's manifest")
			require.Error(t, err)
			t.Log(err)
			require.Contains(t, err.Error(), "may or may not be stored")
			v2 := newUploadIn(p.prefix, key, known...)
			require.NotEmpty(t, v2)
			if res != nil && res.Result != nil {
				assert.Equal(t, v2, res.Result.UploadID)
			}
			n := len(deletionTestVersions(t, e, p.prefix))

			next, err := runOneSync(ctx, p)
			require.NoError(t, err)
			t.Logf("pending note: %s; cache note: %s; parent warning: %s", next.PendingNote, next.CacheNote,
				next.ParentWarning)
			assert.True(t, next.NoChanges, "the next cycle builds on the version stored, which has the change")
			assert.Equal(t, v2, next.PrevUploadID)
			assert.Equal(t, deltaSourceCache, next.DeltaSource)
			assert.Contains(t, next.PendingNote, "upload "+v2+", the version the last cycle couldn't confirm it stored, is")
			assert.Empty(t, next.CacheNote, "the agent logs that at INFO, not as a cache problem")
			assert.Empty(t, heartbeatWarning(next))
			assert.Len(t, deletionTestVersions(t, e, p.prefix), n, "no second version of the change")
			assert.False(t, resumableState(v2), "the version is stored, so nothing resumes it")
			assertDatasetRestores(t, e, p.prefix, want)
			// #1952 review M10: the entry records the manifest as listed
			// (#1830), so a manifest replaced since shows.
			listed, ok, err := listedStamp(ctx, e.s3, e.bucket, key)
			require.NoError(t, err)
			require.True(t, ok)
			_, rec, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
			require.NoError(t, err)
			assert.Equal(t, listed.ObjectStamp, rec.Stamps[v2])

			again, err := runOneSync(ctx, p)
			require.NoError(t, err)
			assert.True(t, again.NoChanges)
			assert.Empty(t, again.CacheNote)
			assert.Empty(t, again.PendingNote)
		})
	}
}

// TestRunOneSync_AWriteOnlyWritersUnstoredVersionIsStoredAgain pins the
// other side of #1952: when the manifest of the version the cycle couldn't
// confirm isn't stored, as when the connection closed before S3 stored it,
// the next cycle stores the change again on the version before, once.
func TestRunOneSync_AWriteOnlyWritersUnstoredVersionIsStoredAgain(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	want := map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	want["a.txt"] = "cargoship-test a, changed\n"
	touchFile(t, src, "a.txt", want["a.txt"], time.Now().Add(-time.Hour))

	dp := newDroppedManifestProxy(t, e, p.prefix, 0, false, v1)
	dropped := p
	dropped.s3Client = writeOnlyOver(e, dp.url, p.prefix)
	_, err = runOneSync(ctx, dropped)
	key, puts, _ := dp.counts()
	require.Positive(t, puts, "the proxy must have dropped the version's manifest write")
	require.Error(t, err)
	require.Contains(t, err.Error(), "may or may not be stored")
	v2 := newUploadIn(p.prefix, key, v1)

	next, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("pending note: %s", next.PendingNote)
	require.False(t, next.NoChanges, "the change isn't stored")
	assert.Equal(t, v1, next.PrevUploadID)
	assert.Contains(t, next.PendingNote, "upload "+v2+", the version the last cycle couldn't confirm it stored, isn't")
	assert.Empty(t, heartbeatWarning(next))
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2, "the change is stored once")
	assert.Equal(t, v1, vs[1].PreviousManifestID)
	assertDatasetRestores(t, e, p.prefix, want)

	again, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, again.NoChanges)
	assert.Empty(t, again.CacheNote)
}

// TestRunOneSync_AnotherObjectAtAnUnconfirmedVersionsKeyIsntBuiltOn pins
// #1952's third case: when the object at the key of the version the last
// cycle couldn't confirm isn't the manifest that cycle sent, the writer
// can't read what it is, so it doesn't build on it. The cycle builds on the
// version before, as it did, and its heartbeat warning says the dataset gets
// a second version of the change.
func TestRunOneSync_AnotherObjectAtAnUnconfirmedVersionsKeyIsntBuiltOn(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	touchFile(t, src, "a.txt", "cargoship-test a, changed\n", time.Now().Add(-time.Hour))

	lp := newLostManifestProxy(t, e, p.prefix, false, v1)
	lost := p
	lost.s3Client = writeOnlyOver(e, lp.url, p.prefix)
	_, err = runOneSync(ctx, lost)
	key, _, stored, _ := lp.counts()
	require.True(t, stored, "the proxy must have stored the version's manifest")
	require.ErrorContains(t, err, "may or may not be stored")
	v2 := newUploadIn(p.prefix, key, v1)
	e.putObject(t, key, "cargoship-test 1952 another object")

	next, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", next.ParentWarning)
	require.False(t, next.NoChanges)
	assert.Equal(t, v1, next.PrevUploadID, "an object the writer can't read isn't built on")
	assert.Contains(t, next.ParentWarning, "upload "+v2+", the version the last cycle couldn't confirm it stored, isn't "+
		"built on: the object at s3://"+e.bucket+"/"+key)
	assert.Contains(t, next.ParentWarning, "the dataset gets a second version of them")
}
