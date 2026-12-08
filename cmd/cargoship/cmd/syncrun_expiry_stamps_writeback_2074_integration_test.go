//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// listingsWithoutETags2074 is base on a store whose listings give no ETags,
// as an S3-compatible store's or a proxy's in front of S3 may (#2070): each
// object a ListObjectsV2 returns has its ETag dropped.
func listingsWithoutETags2074(base *s3.Client) *s3.Client {
	strip := middleware.InitializeMiddlewareFunc("listingsWithoutETags2074", func(ctx context.Context,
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

// compactedHead2074 is writeOnlyPackedWriter's writer with v2, which
// replaced b.dat, and v3, which replaced it again and added c.dat, so the
// dataset reads nothing of v2's. A `dataset prune --keep-last 1` then
// compacted v3, the head, and emptied v2's root, and no cycle has run since.
// With etagless set, the store's listings give no ETags. key is v3's
// manifest key.
func compactedHead2074(t *testing.T, e *uploadEmulator, etagless bool) (p syncRunParams, want map[string]string,
	v3, key string) {
	t.Helper()
	ctx := context.Background()
	p, want, _ = writeOnlyPackedWriter(t, e)
	if etagless {
		p.s3Client = fleetRoleS3(listingsWithoutETags2074(e.s3), "writers/w1", nil)
	}
	src := p.sourcePath
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v2 := res.Result.UploadID
	want["b.dat"], want["c.dat"] = randomText(t, 5<<20+1<<19), randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v3 = res.Result.UploadID

	pruneWriter(t, e, p, 1)
	require.Empty(t, e.keysUnder(t, p.prefix, v2), "the prune emptied v2's root")
	key = manifestKeyOf(p.prefix, v3)
	require.Contains(t, e.keysUnder(t, p.prefix, v3), key+preCompactBackupSuffix, "the prune compacted v3")
	assertDatasetRestores(t, e, p.prefix, want)
	return p, want, v3, key
}

// regzipped2074 returns the JSON of gz, a gzipped manifest, gzipped again:
// with n zero, uncompressed, and otherwise at the best compression, with the
// gzip header's comment padded so it is n bytes.
func regzipped2074(t *testing.T, gz []byte, n int) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	require.NoError(t, err)
	plain, err := io.ReadAll(zr)
	require.NoError(t, err)
	write := func(level int, comment string) []byte {
		var buf bytes.Buffer
		zw, err := gzip.NewWriterLevel(&buf, level)
		require.NoError(t, err)
		zw.Comment = comment
		_, err = zw.Write(plain)
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		return buf.Bytes()
	}
	if n == 0 {
		return write(gzip.NoCompression, "")
	}
	pad := n - len(write(gzip.BestCompression, "")) - 1 // the comment and its NUL
	require.Positive(t, pad, "the JSON gzips to fewer than %d bytes", n)
	out := write(gzip.BestCompression, strings.Repeat("x", pad))
	require.Len(t, out, n)
	return out
}

// TestRunOneSync_TheStampAnExpiryRecordsOfACompactionSurvivesItsCycle pins
// #2074. A write-only writer's expiry, the first cycle after a `dataset
// prune` compacted its head, v3, and emptied v2's root, judged the
// compaction and refreshed the entry with the compaction's manifest as v3's
// stamp (#1830). The same cycle's chain check then judged the chain the
// expired entry recorded, found v2 gone, cut the chain at the compaction,
// and recorded the cut with the stamps of that expired entry: v3's, from
// before the prune. The stamp the refresh recorded survives its cycle.
func TestRunOneSync_TheStampAnExpiryRecordsOfACompactionSurvivesItsCycle(t *testing.T) {
	e := newUploadEmulator(t)
	p, _, v3, key := compactedHead2074(t, e, false)
	expireEntry(t, p)
	res := requireCacheCycle(t, p)
	t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	require.True(t, res.NoChanges, "the compaction is judged: the entry is refreshed")
	require.Empty(t, heartbeatWarning(res))

	_, rec, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
	require.NoError(t, err)
	assert.Equal(t, []string{v3}, rec.Chain, "the chain a restore reads now")
	st := rec.Stamps[v3]
	assert.Equal(t, key, st.Key)
	assert.Equal(t, int64(len(e.object(t, key))), st.Size, "the stamp is of the compaction, not of the manifest before it")
	assert.Equal(t, etagOf(t, e, key), strings.Trim(st.ETag, `"`), "the stamp is of the compaction")
}

// TestRunOneSync_AManifestWrittenOverACompactionAfterTheFirstExpiryIsAFullVersion
// pins #2074's effect. With the stamp from before the prune, the next
// expiry judged the compaction again from its backup alone
// (rewrittenByCompaction), so a manifest written over the compaction since,
// of any size but the backup's, was taken for the compaction: the entry was
// refreshed with no warning, and the dataset didn't restore ("fetch
// ancestor … NoSuchKey"). The one written here is the backup's JSON, which
// chains to v2, gzipped again. It shows now, as it did when a cycle within
// the entry's age ran between the prune and the expiry, and the full version
// restores. On a store whose listings give no ETags, one of the compaction's
// size doesn't show yet (#2075).
func TestRunOneSync_AManifestWrittenOverACompactionAfterTheFirstExpiryIsAFullVersion(t *testing.T) {
	for _, c := range []struct {
		name     string
		within   bool // a cycle within the entry's age runs between the prune and the expiry
		etagless bool // the store's listings give no ETags
		sameSize bool // the manifest written over the compaction is of its size
	}{
		{"the expiry first, uncompressed", false, false, false},
		{"the expiry first, of the compaction's size", false, false, true},
		{"the expiry first, uncompressed, listings without ETags", false, true, false},
		{"a cycle within the entry's age first, uncompressed", true, false, false},
		{"a cycle within the entry's age first, of the compaction's size", true, false, true},
		{"a cycle within the entry's age first, uncompressed, listings without ETags", true, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v3, key := compactedHead2074(t, e, c.etagless)
			if c.within {
				res := requireCacheCycle(t, p)
				require.True(t, res.NoChanges)
				require.Equal(t, []string{v3}, entryChain(t, p), "the chain check cut the chain at the compaction")
			}
			expireEntry(t, p)
			res := requireCacheCycle(t, p)
			require.True(t, res.NoChanges, "the compaction is judged: the entry is refreshed")
			require.Empty(t, heartbeatWarning(res))

			cur, bak := e.object(t, key), e.object(t, key+preCompactBackupSuffix)
			n := 0
			if c.sameSize {
				n = len(cur)
			}
			put := regzipped2074(t, bak, n)
			require.NotEqual(t, len(bak), len(put), "not the backup's size, which #2057 tells from a compaction")
			e.putObject(t, key, string(put))

			expireEntry(t, p)
			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			requireFullVersionOver(t, e, p, res, v3, want)
		})
	}
}

// TestRunOneSync_APutBackOverAMarkedCompactionBelowTheHeadIsAFullVersionAtAnExpiry
// pins #2077's review, M1. In keptCompaction2051's state, v4 replaced b.dat
// and c.dat, and its cycle recorded v3's compaction (Rewrite.Compacted).
// The backup was then stored at v3's manifest key again, the backup kept,
// and v2 was deleted with --allow-dependents, and the entry expired before
// any other cycle. The expiry cut the chain at v3 by its mark, and judged
// v3's manifest neither against its stamp nor its record. The chain check,
// given the stale chain the expired entry recorded, held the mark to the
// record (heldToRecord) and uploaded a full version. Given the cut chain
// (#2074), it judged nothing, and the cycle built on a dataset that didn't
// restore ("fetch ancestor … NoSuchKey"). The expiry holds the mark to the
// record. With nothing put back, the entry is refreshed.
func TestRunOneSync_APutBackOverAMarkedCompactionBelowTheHeadIsAFullVersionAtAnExpiry(t *testing.T) {
	for _, c := range []struct {
		name    string
		putBack bool
	}{
		{"the backup put back over the compaction", true},
		{"nothing put back", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, want, v2, v3, key := keptCompaction2051(t, e, true)
			want["b.dat"], want["c.dat"] = randomText(t, 5<<20+1<<19), randomText(t, 5<<20+1<<19)
			touchFile(t, p.sourcePath, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
			touchFile(t, p.sourcePath, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
			require.Equal(t, v3, entryChain(t, p)[1], "v4 builds on v3")
			rs, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
			require.NoError(t, err)
			require.True(t, slices.ContainsFunc(rs, func(r manifestcache.Rewrite) bool {
				return r.UploadID == v3 && r.Compacted
			}), "v4's cycle marked v3 compacted")

			if c.putBack {
				e.putObject(t, key, string(e.object(t, key+preCompactBackupSuffix)))
			}
			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2, "--yes",
				"--allow-dependents", "--region", testRegion)
			require.NoError(t, err, out)
			require.Empty(t, e.keysUnder(t, p.prefix, v2))
			n := len(deletionTestVersions(t, e, p.prefix))
			expireEntry(t, p)
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			if c.putBack {
				requireFullVersionOver(t, e, p, res, v3, want)
				return
			}
			t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
			assert.True(t, res.NoChanges, "the mark is held to the record: the entry is refreshed")
			assert.Empty(t, heartbeatWarning(res))
			assert.Len(t, deletionTestVersions(t, e, p.prefix), n, "no full version")
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}
