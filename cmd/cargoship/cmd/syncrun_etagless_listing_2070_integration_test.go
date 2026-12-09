//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// etaglessListings2070 is base on a store whose listings give no ETags, as an
// S3-compatible store's or a proxy's in front of S3 may (#2070): each object
// a ListObjectsV2 returns has its ETag dropped. A HEAD still gives one.
func etaglessListings2070(base *s3.Client) *s3.Client {
	strip := middleware.InitializeMiddlewareFunc("etaglessListings2070", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		if l, ok := out.Result.(*s3.ListObjectsV2Output); ok && err == nil {
			for i := range l.Contents {
				l.Contents[i].ETag = nil
			}
		}
		return out, md, err
	})
	return s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(strip, middleware.After)
		})
	})
}

// etaglessRole2070 is a write-only writer's role (fleetRoleS3) on
// etaglessListings2070's store. With head set it may HEAD its manifest
// objects, as the write-only policy lets it (manifestObjectsOnly), and read
// no object, as a writer that can't decrypt its manifests can't use them;
// otherwise it may do neither.
func etaglessRole2070(e *uploadEmulator, head bool) *s3.Client {
	base := etaglessListings2070(e.s3)
	if !head {
		return fleetRoleS3(base, "writers/w1", nil)
	}
	c := fleetRoleS3(base, "writers/w1", manifestObjectsOnly("writers/w1"))
	deny := middleware.InitializeMiddlewareFunc("noReads2070", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if _, ok := in.Parameters.(*s3.GetObjectInput); ok {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// balancedOnAnETaglessStore2070 is writeOnlyPackedWriter's writer on
// etaglessRole2070's store, whose v1 a `cargoship balance --execute` then
// rewrote. before is v1's manifest as stored before the balance, and key its
// manifest's key.
func balancedOnAnETaglessStore2070(t *testing.T, e *uploadEmulator, head bool) (p syncRunParams,
	want map[string]string, v1, key string, before []byte) {
	t.Helper()
	p, want, v1 = writeOnlyPackedWriter(t, e)
	p.s3Client = etaglessRole2070(e, head)
	key = p.prefix + "/uploads/" + v1 + "/" + manifest.ManifestFileNameGZ
	before = e.object(t, key)
	out, err := e.balance(t, p.prefix, v1, nil, "--execute")
	require.NoError(t, err, out)
	require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated the cached chunk:\n%s", out)
	return p, want, v1, key, before
}

// TestRunOneSync_AManifestPutBackOnAStoreWhoseListingsGiveNoETagsIsAFullVersion
// pins #2070, #2005 review F1's put-back on a store whose listings give no
// ETags. A record of v1, which a balance rewrote, listed its manifest with
// the listing's ETag, "", and a manifest put back over it since was listed
// with "" too: the two were taken for the same object, the cycle built on
// the cache, and the dataset didn't restore (a HeadObject 404 on the chunk
// the balance vacated), then or at the next expiry. A "" is no ETag: the
// record holds the ETag a HEAD gives of the manifest, where the role may
// HEAD it, and a later HEAD is compared with it. Where it may not, the
// sizes tell the put-back from the balance's manifest.
func TestRunOneSync_AManifestPutBackOnAStoreWhoseListingsGiveNoETagsIsAFullVersion(t *testing.T) {
	for _, c := range []struct {
		name    string
		head    bool // the role may HEAD its manifests
		expired bool // the cycles that record v1 re-validate an expired entry
	}{
		{"HEAD allowed", true, false},
		{"HEAD allowed, recorded at an expiry", true, true},
		// With no HEAD, a cycle that checks the record can't tell the
		// manifest from the one recorded (the next test), so v1 is recorded
		// within the entry's age, by one cycle.
		{"HEAD denied", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, want, v1, key, before := balancedOnAnETaglessStore2070(t, e, c.head)
			require.NotEqual(t, len(before), len(e.object(t, key)), "the put-back's size isn't the balance's manifest's")
			cycles := 1
			if c.head {
				cycles = 2
			}
			for i := range cycles {
				if c.expired {
					expireEntry(t, p)
				}
				res, err := runOneSync(ctx, p)
				require.NoError(t, err)
				t.Logf("cycle %d: warning: %s; note: %s", i+1, heartbeatWarning(res), res.CacheNote)
				require.Equal(t, deltaSourceCache, res.DeltaSource, "cycle %d: the balance rewrote v1: it is built on", i+1)
				require.True(t, res.NoChanges)
				require.Equal(t, []string{v1}, rewritesOf(t, p))
			}
			if c.head {
				assert.Equal(t, etagOf(t, e, key), strings.Trim(rewriteRecords(p)[v1].Manifests[key], `"`),
					"the record holds the ETag a HEAD gave of the manifest")
			}

			e.putObject(t, key, string(before))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("the cycle after the put-back: warning: %s; note: %s", w, res.CacheNote)
			assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the manifest isn't the one recorded")
			assert.Contains(t, w, "has a manifest that isn't one this writer recorded of it then: "+key)
			assert.Contains(t, w, "uploads every file again as a full version of the dataset")
			assertDatasetRestores(t, e, p.prefix, want)
			assert.Empty(t, rewritesOf(t, p), "the full version clears the record")
		})
	}
}

// TestRunOneSync_ARewriteOnAStoreThatGivesNoETagsFailsClosed pins #2070's
// fail-closed side. On a store whose listings give no ETags, with a role
// that may not HEAD its manifests, the first cycle that checks the record of
// v1, which a balance rewrote, can't tell its manifest from one of the same
// size put over the one recorded: it was taken for the one recorded, as any
// manifest of that size would be. It uploads a full version instead, saying
// the store gives no ETags, and the dataset restores. That cycle is the one
// after the record, within the entry's age or at an expiry, or the expiry
// that records it, which checks the record it made (recordFirstSight).
func TestRunOneSync_ARewriteOnAStoreThatGivesNoETagsFailsClosed(t *testing.T) {
	for _, c := range []struct {
		name          string
		recordExpired bool // the cycle that records v1 re-validates an expired entry
		checkExpired  bool // the cycle after it does
		says          string
	}{
		{"within the entry's age", false, false, "that this writer can't tell from the one it recorded of it then"},
		{"at an expiry", false, true, "listing gives no ETag of the manifest of upload "},
		{"at the expiry that records it", true, false, "that this writer can't tell from the one it recorded of it then"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, want, v1, key, _ := balancedOnAnETaglessStore2070(t, e, false)
			if c.recordExpired {
				expireEntry(t, p)
			} else {
				res, err := runOneSync(ctx, p)
				require.NoError(t, err)
				t.Logf("the cycle that records v1: warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
				require.Equal(t, deltaSourceCache, res.DeltaSource, "the balance rewrote v1: it is built on")
				require.True(t, res.NoChanges)
				require.Equal(t, []string{v1}, rewritesOf(t, p))
				if c.checkExpired {
					expireEntry(t, p)
				}
			}
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("the cycle that checks the record: warning: %s; note: %s", w, res.CacheNote)
			require.Equal(t, manifest.SyncTypeFull, res.SyncType, "the manifest can't be told from one put over it")
			assert.Contains(t, w, c.says)
			assert.Contains(t, w, "listing gives no ETag")
			if c.checkExpired {
				assert.Contains(t, w, v1)
			} else {
				assert.Contains(t, w, key)
				assert.Contains(t, w, "a HEAD of it was denied")
			}
			assert.Contains(t, w, "an endpoint in front of it that drops them")
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// TestRunOneSync_APruneThatCompactsARecordedBalancedVersionCutsTheChainOnAStoreWhoseListingsGiveNoETags
// pins #2070 on #2051's case. The record of v3, which a balance rewrote,
// listed its manifest with the listing's ETag, "", and after a `dataset
// prune` compacted v3, the compaction's manifest was listed with "" too. The
// chain check took the compaction's manifest for the one recorded, so it saw
// no compaction, took v2, which the prune removed, for deleted, and uploaded
// a full version. A "" is no ETag: the compaction's manifest is told from
// the one recorded by a HEAD where the role may make one, and by size where
// it may not, and the backup is of the size recorded, so the chain is cut at
// v3, and the cycle builds on the dataset.
func TestRunOneSync_APruneThatCompactsARecordedBalancedVersionCutsTheChainOnAStoreWhoseListingsGiveNoETags(t *testing.T) {
	for _, c := range []struct {
		name string
		head bool // the role may HEAD its manifests
	}{
		{"HEAD allowed", true},
		{"HEAD denied", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, want, _ := writeOnlyPackedWriter(t, e)
			p.s3Client = etaglessRole2070(e, c.head)
			src := p.sourcePath
			want["b.dat"] = randomText(t, 5<<20+1<<19)
			touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
			v2 := res.Result.UploadID
			// v3 replaces b.dat again, so the dataset reads nothing of v2's.
			want["b.dat"], want["c.dat"] = randomText(t, 5<<20+1<<19), randomText(t, 5<<20+1<<19)
			touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
			touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
			v3 := res.Result.UploadID

			out, err := e.balance(t, p.prefix, v3, nil, "--execute")
			require.NoError(t, err, out)
			require.Contains(t, out, "Deleted 1 of 1 vacated chunk(s)", "the balance vacated v3's chunk:\n%s", out)
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.Equal(t, deltaSourceCache, res.DeltaSource, "the balance rewrote v3: it is built on")
			require.True(t, res.NoChanges)
			require.Equal(t, []string{v3}, rewritesOf(t, p), "a cycle within the entry's age recorded the rewrite")

			pruneWriter(t, e, p, 1)
			require.Empty(t, e.keysUnder(t, p.prefix, v2), "the prune removed v2, which the dataset reads nothing of")
			key := p.prefix + "/uploads/" + v3 + "/" + manifest.ManifestFileNameGZ
			require.Contains(t, e.keysUnder(t, p.prefix, v3), key+preCompactBackupSuffix, "the prune compacted v3")
			assertDatasetRestores(t, e, p.prefix, want)

			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("warning: %s; note: %s", w, res.CacheNote)
			assert.Equal(t, deltaSourceCache, res.DeltaSource)
			assert.True(t, res.NoChanges, "the compaction explains v2's absence: the cycle builds on the dataset")
			assert.NotContains(t, w, "chains through")
			assert.NotContains(t, w, "full version")
			assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no full version")
			assert.Equal(t, []string{v3}, entryChain(t, p), "the chain as the prune left it is recorded")
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// TestRunOneSync_ACompactionMarkedWhileListingsGaveETagsIsHeldToItsRecordByHEAD
// pins #2070 on #2054's mark. A cycle recorded v3's compaction
// (Rewrite.Compacted) while the store's listings gave ETags, and v4 built on
// v3. The listings then gave none, as a proxy put in front of the store
// gives none, and v2, which the compaction explains, was deleted. The chain
// check held each manifest listed of v3 to the record by the listing's ETag,
// "", so it found the compaction gone and uploaded a full version, warning
// that the dataset might not restore. Where the role may HEAD its
// manifests, a HEAD's ETag is the listing's, so the mark cuts the chain,
// and a backup put back over the compaction still isn't it. Where it may
// not, the mark can't be held to the record, and the warning says so.
func TestRunOneSync_ACompactionMarkedWhileListingsGaveETagsIsHeldToItsRecordByHEAD(t *testing.T) {
	for _, c := range []struct {
		name    string
		head    bool // the role may HEAD its manifests
		putBack bool // the backup is stored over the compaction again
	}{
		{"HEAD allowed", true, false},
		{"HEAD allowed, the backup put back", true, true},
		{"HEAD denied", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v2, v3, key := keptCompaction2051(t, e, true)
			want["d.dat"] = randomText(t, 5<<20+1<<19)
			touchFile(t, p.sourcePath, "d.dat", want["d.dat"], time.Now().Add(-time.Hour))
			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
			chain := entryChain(t, p)
			require.Len(t, chain, 4, "v4 builds on v3, v2 and v1")
			require.Equal(t, v3, chain[1])
			rec := rewriteRecords(p)[v3]
			require.True(t, rec.Compacted, "the cycle recorded v3's compaction")
			require.Equal(t, etagOf(t, e, key), strings.Trim(rec.Manifests[key], `"`), "while the listing gave its ETag")

			p.s3Client = etaglessRole2070(e, c.head)
			if c.putBack {
				e.putObject(t, key, string(e.object(t, key+preCompactBackupSuffix)))
			}
			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2, "--yes",
				"--allow-dependents", "--region", testRegion)
			require.NoError(t, err, out)
			n := len(deletionTestVersions(t, e, p.prefix))
			res, err = runOneSync(context.Background(), p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("warning: %s; note: %s; chain %v", w, res.CacheNote, entryChain(t, p))
			switch {
			case c.head && !c.putBack:
				assert.True(t, res.NoChanges, "the compaction recorded explains v2's absence: the cycle builds on it")
				assert.NotContains(t, w, "chains through")
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n, "no full version")
				assert.Equal(t, chain[:2], entryChain(t, p), "the chain is cut at the compaction")
			default:
				assert.False(t, res.NoChanges)
				assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
				assert.Contains(t, w, "chains through upload "+v2)
			}
			if !c.head {
				assert.Contains(t, w, "Upload "+v3+", which this writer recorded as compacted")
				assert.Contains(t, w, "can't tell its manifest at "+key+" from one written over the compaction")
				assert.Contains(t, w, "listing gives no ETag of it, and a HEAD of it was denied")
				assert.Contains(t, w, "an endpoint in front of it that drops them")
			}
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}
