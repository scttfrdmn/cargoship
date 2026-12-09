//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// untoldExpiry2075 is the clause of an expiry's warning for a version whose
// manifest can't be told from the one the writer recorded of it (#2070).
const untoldExpiry2075 = "the store's listing gives no ETag of the manifest of upload "

// etaglessRoleOn2075 is etaglessRole2070's role on base, a client of the
// emulator or of a proxy in front of it.
func etaglessRoleOn2075(base *s3.Client, head bool) *s3.Client {
	base = etaglessListings2070(base)
	if !head {
		return fleetRoleS3(base, "writers/w1", nil)
	}
	c := fleetRoleS3(base, "writers/w1", manifestObjectsOnly("writers/w1"))
	deny := middleware.InitializeMiddlewareFunc("noReads2075", func(ctx context.Context, in middleware.InitializeInput,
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

// headRows2075 are the two roles of a write-only writer on a store whose
// listings give no ETags: one the write-only policy lets HEAD its manifest
// objects, and one that may not.
var headRows2075 = []struct {
	name string
	head bool
}{
	{"HEAD allowed", true},
	{"HEAD denied", false},
}

// requireUntoldExpiry asserts that res, the cycle after an expiry, uploaded
// a full version because the manifest of id can't be told from the one the
// writer recorded, saying so and not that it was replaced, and that the
// dataset then restores.
func requireUntoldExpiry(t *testing.T, e *uploadEmulator, p syncRunParams, res *syncRunResult, id string,
	want map[string]string) {
	t.Helper()
	w := heartbeatWarning(res)
	t.Logf("warning: %s; note: %s", w, res.CacheNote)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, w, untoldExpiry2075+id)
	assert.Contains(t, w, "an endpoint in front of it that drops them")
	assert.NotContains(t, w, "has been replaced", "nothing shows the manifest replaced")
	if t.Failed() {
		t.FailNow()
	}
	assertDatasetRestores(t, e, p.prefix, want)
}

// TestRunOneSync_AnExpiryOnAStoreWhoseListingsGiveNoETagsHoldsTheStampToAHEAD
// pins #2075 (#2073 review, I4). On a store whose listings give no ETags,
// every expiry of a write-only writer's entry uploaded a full version,
// warning that the manifest of its version "has been replaced since this
// writer recorded it", with nothing rewritten: the stamp holds the ETag S3
// reported at the manifest's write, and the listing "". A "" is no ETag.
// Where the role may HEAD its manifests, the expiry compares the stamp with
// a HEAD's ETag, and the refresh records that ETag, so each expiry after is
// refreshed too. Where it may not, the manifest can't be told from one of its
// size written over it: the full version says the store gives no ETags.
func TestRunOneSync_AnExpiryOnAStoreWhoseListingsGiveNoETagsHoldsTheStampToAHEAD(t *testing.T) {
	for _, c := range headRows2075 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v1 := writeOnlyPackedWriter(t, e)
			p.s3Client = etaglessRole2070(e, c.head)
			key := manifestKeyOf(p.prefix, v1)
			if !c.head {
				expireEntry(t, p)
				res, err := runOneSync(context.Background(), p)
				require.NoError(t, err)
				requireUntoldExpiry(t, e, p, res, v1, want)
				return
			}
			for i := range 2 {
				expireEntry(t, p)
				res := requireCacheCycle(t, p)
				t.Logf("expiry %d: warning: %s; note: %s", i+1, heartbeatWarning(res), res.CacheNote)
				require.True(t, res.NoChanges, "expiry %d: a HEAD shows the manifest the one stamped", i+1)
				require.Empty(t, heartbeatWarning(res))
				_, rec, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
				require.NoError(t, err)
				assert.Equal(t, etagOf(t, e, key), strings.Trim(rec.Stamps[v1].ETag, `"`),
					"expiry %d: the refresh records the HEAD's ETag, not the listing's \"\"", i+1)
			}
			assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no full version")
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// TestRunOneSync_AManifestReplacedOnAStoreWhoseListingsGiveNoETags pins how
// an expiry on such a store judges a manifest written over the one stamped
// (#2075): a HEAD's ETag shows one of the same size, and a size shows one of
// another, as replaced. With no HEAD, one of the same size can't be told,
// and the full version says so. The one written is the manifest's own JSON
// gzipped again, so the dataset still restores.
func TestRunOneSync_AManifestReplacedOnAStoreWhoseListingsGiveNoETags(t *testing.T) {
	for _, c := range []struct {
		name     string
		head     bool
		sameSize bool
	}{
		{"HEAD allowed, other bytes of its size", true, true},
		{"HEAD denied, another size", false, false},
		{"HEAD denied, other bytes of its size", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v1 := writeOnlyPackedWriter(t, e)
			p.s3Client = etaglessRole2070(e, c.head)
			key := manifestKeyOf(p.prefix, v1)
			body := e.object(t, key)
			n := 0
			if c.sameSize {
				n = len(body)
			}
			e.putObject(t, key, string(regzipped2075(t, body, n)))
			expireEntry(t, p)
			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			if c.head || !c.sameSize {
				requireFullVersionOver(t, e, p, res, v1, want)
				return
			}
			requireUntoldExpiry(t, e, p, res, v1, want)
		})
	}
}

// regzipped2075 returns the JSON of gz, a gzipped manifest, gzipped again
// into other bytes than gz: uncompressed, with n zero, and otherwise at a
// level it compresses to fewer than n-1 bytes at, with the gzip header's
// comment padded so it is n bytes.
func regzipped2075(t *testing.T, gz []byte, n int) []byte {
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
	for level := gzip.BestCompression; level >= gzip.BestSpeed; level-- {
		pad := n - len(write(level, "")) - 1 // the comment and its NUL
		if pad < 1 {
			continue
		}
		if out := write(level, strings.Repeat("x", pad)); len(out) == n && !bytes.Equal(out, gz) {
			return out
		}
	}
	require.FailNow(t, "no gzip of the JSON is short enough to pad", "to %d bytes", n)
	return nil
}

// TestRunOneSync_AManifestOfItsSizeOverACompactionOnAStoreWhoseListingsGiveNoETags
// pins #2075's case. A `dataset prune --keep-last 1` compacted v3, the
// head, and removed v2, and an expiry on a store whose listings give no
// ETags judged the compaction and recorded its manifest as listed, with
// the ETag "". The backup, the manifest before the compaction, which chains
// to v2, was then written over the compaction at the compaction's size: the
// next expiry held it to the stamp by size alone, refreshed with no
// warning, and the dataset didn't restore ("fetch ancestor … NoSuchKey").
// The refresh records the ETag a HEAD gives, where the role may make one,
// and the expiry compares a HEAD with it; where it may not, a stamp with no
// ETag can't be told from a manifest of its size. #2078: there, the cycle
// within the entry's age cuts the chain with a stamp of the compaction that
// holds no ETag, so the first expiry is already that full version. With no
// cycle within the entry's age, the first expiry judges the compaction and
// refreshes, and the next one is that full version (#2083 merge review).
func TestRunOneSync_AManifestOfItsSizeOverACompactionOnAStoreWhoseListingsGiveNoETags(t *testing.T) {
	for _, c := range []struct {
		name    string
		head    bool
		putBack bool // the backup, of the compaction's size, is written over the compaction
		within  bool // a cycle within the entry's age runs between the prune and the expiry
	}{
		{"HEAD allowed", true, true, true},
		{"HEAD allowed, nothing written over it", true, false, true},
		{"HEAD denied", false, true, true},
		{"HEAD denied, the expiry first", false, true, false},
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
			want["b.dat"], want["c.dat"] = randomText(t, 5<<20+1<<19), randomText(t, 5<<20+1<<19)
			touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
			touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
			v3 := res.Result.UploadID
			pruneWriter(t, e, p, 1)
			require.Empty(t, e.keysUnder(t, p.prefix, v2), "the prune emptied v2's root")
			key := manifestKeyOf(p.prefix, v3)
			require.Contains(t, e.keysUnder(t, p.prefix, v3), key+preCompactBackupSuffix, "the prune compacted v3")

			// A cycle within the entry's age cuts the chain at the compaction
			// before the expiry, as the first cycle after a prune does (#2074).
			if c.within {
				res = requireCacheCycle(t, p)
				require.True(t, res.NoChanges)
				require.Equal(t, []string{v3}, entryChain(t, p))
			}
			expireEntry(t, p)
			if c.within && !c.head {
				// #2078: the cut records the compaction's stamp as listed,
				// and the role can't HEAD it, so the stamp holds no ETag: the
				// first expiry after the cut can't tell the compaction from a
				// manifest of its size either, and uploads the full version
				// the second one did.
				res, err = runOneSync(ctx, p)
				require.NoError(t, err)
				requireUntoldExpiry(t, e, p, res, v3, want)
				return
			}
			res = requireCacheCycle(t, p)
			t.Logf("expiry 1: warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
			require.True(t, res.NoChanges, "the compaction is judged: the entry is refreshed")
			require.Empty(t, heartbeatWarning(res))
			_, rec, err := p.manifestCache.LoadExpired(cacheKeyFor(p))
			require.NoError(t, err)
			cur := e.object(t, key)
			require.Equal(t, int64(len(cur)), rec.Stamps[v3].Size, "the refresh records the compaction")
			if c.head {
				assert.Equal(t, etagOf(t, e, key), strings.Trim(rec.Stamps[v3].ETag, `"`),
					"with the ETag a HEAD gave of it")
			}

			if c.putBack {
				put := regzipped2075(t, e.object(t, key+preCompactBackupSuffix), len(cur))
				e.putObject(t, key, string(put))
			}
			n := len(deletionTestVersions(t, e, p.prefix))
			expireEntry(t, p)
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			switch {
			case !c.putBack:
				t.Logf("expiry 2: warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
				assert.True(t, res.NoChanges, "a HEAD shows the compaction the one stamped")
				assert.Empty(t, heartbeatWarning(res))
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n, "no full version")
				assertDatasetRestores(t, e, p.prefix, want)
			case c.head:
				requireFullVersionOver(t, e, p, res, v3, want)
			default:
				requireUntoldExpiry(t, e, p, res, v3, want)
			}
		})
	}
}

// TestRunOneSync_AParentRewrittenDuringTheCycleOnAStoreWhoseListingsGiveNoETagsIsRefused
// pins #2075 (#2073 review, I5) at the write. A write-only writer's cycle
// builds on its cached parent, which it lists at the start and again at its
// manifest's write (syncParent.verify). On a store whose listings give no
// ETags, both listings held the parent's manifest with "", so a `dataset
// prune` that compacted it while the cycle stored its chunks wasn't seen,
// and the version was recorded. The snapshot holds the ETag a HEAD gives of
// the parent's manifest, where the role may HEAD it, and the write HEADs it
// again (headUnlisted); where it may not, the write compares its size.
func TestRunOneSync_AParentRewrittenDuringTheCycleOnAStoreWhoseListingsGiveNoETagsIsRefused(t *testing.T) {
	for _, c := range headRows2075 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, _, v1 := writeOnlyPackedWriter(t, e)
			touchFile(t, p.sourcePath, "b.dat", randomText(t, 5<<20+1<<19), time.Now().Add(-time.Hour))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
			v2 := res.Result.UploadID

			race := newParentRace(t, e, firstDataWrite(p.prefix, v1, v2), parentChanges[2].act(t, e, p.prefix, v2))
			p.s3Client = etaglessRoleOn2075(s3.New(e.s3.Options(), func(o *s3.Options) {
				o.BaseEndpoint = aws.String(race.url)
			}), c.head)
			touchFile(t, p.sourcePath, "c.dat", randomText(t, 5<<20+1<<19), time.Now().Add(-30*time.Minute))
			_, err = runOneSync(ctx, p)
			require.True(t, race.fired, "the cycle never stored a data object")
			require.NoError(t, race.actErr)
			require.Error(t, err, "the parent's manifest was rewritten while the cycle ran")
			t.Log(err)
			assert.Contains(t, err.Error(), "the previous version this sync builds on (upload "+v2+") was rewritten")
		})
	}
}

// TestRunOneSync_AParentRewrittenBeforeItsFirstHEADOnAStoreWhoseListingsGiveNoETagsIsRefused
// pins #2079's review, L1. The snapshot of the cycle's cached parent lists
// it, then HEADs its manifest, which the listing gave no ETag for. The
// parent's manifest was rewritten, as a `dataset prune` compacts it, between
// the two: the HEAD's ETag, the rewrite's, was held as the snapshot's, the
// HEAD at the write matched it, and the version was recorded on a manifest
// nothing judged. The HEAD's size shows the rewrite: the cycle is refused.
func TestRunOneSync_AParentRewrittenBeforeItsFirstHEADOnAStoreWhoseListingsGiveNoETagsIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, v1 := writeOnlyPackedWriter(t, e)
	touchFile(t, p.sourcePath, "b.dat", randomText(t, 5<<20+1<<19), time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v2 := res.Result.UploadID
	key := manifestKeyOf(p.prefix, v2)

	firstHead := func(r *http.Request, k, _ string) bool { return r.Method == http.MethodHead && k == key }
	race := newParentRace(t, e, firstHead, parentChanges[2].act(t, e, p.prefix, v2))
	p.s3Client = etaglessRoleOn2075(s3.New(e.s3.Options(), func(o *s3.Options) {
		o.BaseEndpoint = aws.String(race.url)
	}), true)
	touchFile(t, p.sourcePath, "c.dat", randomText(t, 5<<20+1<<19), time.Now().Add(-30*time.Minute))
	_, err = runOneSync(ctx, p)
	require.True(t, race.fired, "the cycle never HEADed the parent's manifest")
	require.NoError(t, race.actErr)
	require.Error(t, err, "the parent's manifest was rewritten between the listing and its HEAD")
	t.Log(err)
	assert.Contains(t, err.Error(), "check upload "+v2+", the version this cycle builds on")
	assert.Contains(t, err.Error(), "the previous version this sync builds on (upload "+v2+") was rewritten")
	assert.Contains(t, err.Error(), "not the")
	assertNoNewVersion(t, e, p.prefix, v1, v2)
}

// TestRunOneSync_AHEADOfTheParentThatFailsFailsTheCycle pins #2079's review,
// L2: on a store whose listings give no ETags, a HEAD of the cycle's cached
// parent's manifest that fails, not for a denial, fails the cycle, naming
// the version it builds on.
func TestRunOneSync_AHEADOfTheParentThatFailsFailsTheCycle(t *testing.T) {
	e := newUploadEmulator(t)
	p, _, v1 := writeOnlyPackedWriter(t, e)
	key := manifestKeyOf(p.prefix, v1)
	c := etaglessRoleOn2075(e.s3, true)
	fail := middleware.InitializeMiddlewareFunc("failParentHead2079", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if h, ok := in.Parameters.(*s3.HeadObjectInput); ok && aws.ToString(h.Key) == key {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "InternalError", Message: "We encountered an internal error"}
		}
		return next.HandleInitialize(ctx, in)
	})
	p.s3Client = s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(fail, middleware.After)
		})
	})
	touchFile(t, p.sourcePath, "b.dat", randomText(t, 5<<20+1<<19), time.Now().Add(-time.Hour))
	_, err := runOneSync(context.Background(), p)
	require.Error(t, err)
	t.Log(err)
	assert.Contains(t, err.Error(), "check upload "+v1+", the version this cycle builds on")
	assert.Contains(t, err.Error(), "InternalError")
	assertNoNewVersion(t, e, p.prefix, v1)
}
