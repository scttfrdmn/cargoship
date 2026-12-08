//go:build integration

package cmd

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// versionListings2078 counts the listings of each version's roots, by
// upload ID, with or without a "/" delimiter.
type versionListings2078 struct {
	mu sync.Mutex
	n  map[string]int
}

func (r *versionListings2078) of(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n[id]
}

// countVersionListings2078 is c with each listing of a prefix ending in
// "/<id>/" counted in r under id.
func countVersionListings2078(c *s3.Client, r *versionListings2078) *s3.Client {
	count := middleware.InitializeMiddlewareFunc("countVersionListings2078", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata,
		error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok {
			if root, ok := strings.CutSuffix(aws.ToString(l.Prefix), "/"); ok {
				r.mu.Lock()
				r.n[root[strings.LastIndex(root, "/")+1:]]++
				r.mu.Unlock()
			}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(count, middleware.After)
		})
	})
}

// TestRunOneSync_ACutAtARecordedCompactionTheDatasetReadsIsListedOnce pins
// #2083's review, L-b. The chain was cut at v3, below the head, a version a
// `cargoship balance --execute` rewrote before a `dataset prune` compacted
// it, which this writer recorded, and the dataset reads c.dat from it. So
// checkRewrites lists v3's roots every cycle, and the cut check listed them
// again. It uses checkRewrites' listing, made once: a cycle lists v3 as often
// as one whose entry doesn't record the compaction, as before #2078. A
// put-back of the backup over the compaction is a full version, which
// restores.
func TestRunOneSync_ACutAtARecordedCompactionTheDatasetReadsIsListedOnce(t *testing.T) {
	for _, putBack := range []bool{false, true} {
		t.Run(map[bool]string{false: "nothing put back", true: "put back"}[putBack], func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v3, key := cutBelowHeadReplacing2078(t, e, true, "b.dat")
			require.Contains(t, rewritesOf(t, p), v3, "the writer recorded the balance of v3")
			require.Equal(t, v3, entryRecorded2078(t, p).Compacted)
			if putBack {
				e.putObject(t, key, string(e.object(t, key+preCompactBackupSuffix)))
				n := len(deletionTestVersions(t, e, p.prefix))
				res, err := runOneSync(context.Background(), p)
				require.NoError(t, err)
				t.Logf("warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
				assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the put-back builds on the versions removed")
				assert.Contains(t, heartbeatWarning(res), cutCompactionWarning2078)
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
				if t.Failed() {
					t.FailNow()
				}
				assertDatasetRestores(t, e, p.prefix, want)
				return
			}
			base := p.s3Client
			r := &versionListings2078{n: make(map[string]int)}
			p.s3Client = countVersionListings2078(base, r)
			res := requireCacheCycle(t, p)
			assert.True(t, res.NoChanges)
			assert.Empty(t, heartbeatWarning(res))
			marked := r.of(v3)

			dropEntryCompacted2078(t, p)
			r = &versionListings2078{n: make(map[string]int)}
			p.s3Client = countVersionListings2078(base, r)
			res = requireCacheCycle(t, p)
			assert.True(t, res.NoChanges)
			assert.Empty(t, heartbeatWarning(res))
			assert.Positive(t, r.of(v3), "checkRewrites lists v3, a recorded version the dataset reads")
			assert.Equal(t, r.of(v3), marked, "no listing of v3 more than before #2078")
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// recordedHead2078 is a write-only writer whose chain was cut at v3, the
// head, which a `cargoship balance --execute` rewrote, which the writer
// recorded, before a `dataset prune` compacted it, and whose cached data is
// stored again: the chunks the balance vacated, which the cache entry names,
// are put back. So the cycles no longer find v3 rewritten, and checkRewrites
// doesn't hold its manifest to the record. key is v3's manifest key.
func recordedHead2078(t *testing.T, e *uploadEmulator) (p syncRunParams, want map[string]string, v3, key string) {
	t.Helper()
	ctx := context.Background()
	p, want, _ = writeOnlyPackedWriter(t, e)
	src := p.sourcePath
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v2 := res.Result.UploadID
	want["b.dat"], want["c.dat"] = randomText(t, 5<<20+1<<19), randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	v3 = res.Result.UploadID
	key = manifestKeyOf(p.prefix, v3)
	stored := map[string][]byte{}
	for _, k := range e.keysUnder(t, p.prefix, v3) {
		if !isFinalManifestName(k[strings.LastIndex(k, "/")+1:]) {
			stored[k] = e.object(t, k)
		}
	}
	out, err := e.balance(t, p.prefix, v3, nil, "--execute")
	require.NoError(t, err, out)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	require.Equal(t, []string{v3}, rewritesOf(t, p), "a cycle within the entry's age recorded the balance")
	pruneWriter(t, e, p, 1)
	require.Empty(t, e.keysUnder(t, p.prefix, v2), "the prune emptied v2's root")
	require.Contains(t, e.keysUnder(t, p.prefix, v3), key+preCompactBackupSuffix, "the prune compacted v3")
	res = requireCacheCycle(t, p)
	require.True(t, res.NoChanges)
	t.Logf("the cut: warning: %s; note: %s", heartbeatWarning(res), res.CacheNote)
	require.Equal(t, []string{v3}, entryChain(t, p), "the cycle cut the chain at the compaction")
	require.Equal(t, v3, entryRecorded2078(t, p).Compacted)
	now := map[string]bool{}
	for _, k := range e.keysUnder(t, p.prefix, v3) {
		now[k] = true
	}
	back := 0
	for k, b := range stored {
		if !now[k] {
			e.putObject(t, k, string(b))
			back++
		}
	}
	require.Positive(t, back, "the balance vacated chunks the entry names")
	assertDatasetRestores(t, e, p.prefix, want)
	return p, want, v3, key
}

// TestRunOneSync_APutBackOverARecordedCompactionTheCycleDoesntFindRewrittenIsAFullVersion
// pins #2083's review, L-a. The chain was cut at v3, the head, which a
// balance the writer recorded rewrote before a prune compacted it, and the
// data the cache entry names is stored again, so the cycles don't find v3
// rewritten: checkRewrites checks only that the objects it recorded are
// stored, and the cut check skipped a version recorded. A put-back of the
// backup, the balance's manifest, over the compaction, which builds on the
// versions the prune removed, went unseen. The cut check holds it to the
// compaction's stamp: a full version, which restores. With nothing put back,
// the cycle builds on v3.
func TestRunOneSync_APutBackOverARecordedCompactionTheCycleDoesntFindRewrittenIsAFullVersion(t *testing.T) {
	for _, putBack := range []bool{false, true} {
		t.Run(map[bool]string{false: "nothing put back", true: "put back"}[putBack], func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v3, key := recordedHead2078(t, e)
			require.Equal(t, []string{v3}, rewritesOf(t, p), "the record of v3 is held")
			if putBack {
				e.putObject(t, key, string(e.object(t, key+preCompactBackupSuffix)))
			}
			n := len(deletionTestVersions(t, e, p.prefix))
			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("warning: %s; note: %s", w, res.CacheNote)
			if putBack {
				assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the put-back builds on the versions removed")
				assert.Contains(t, w, "upload "+v3+", the version this source's manifest cache builds on, as a "+
					"`dataset prune` compacted it, no longer holds the manifest")
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
			} else {
				assert.True(t, res.NoChanges)
				assert.Empty(t, w)
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n)
			}
			if t.Failed() {
				t.FailNow()
			}
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}

// TestRunOneSync_AManifestBesideTheCompactionThatAReadTriesFirstIsAFullVersion
// pins #2083's review, I2. The chain was cut at v3, compacted, and a second
// final manifest of v3 was stored beside the compaction, at a key a read
// tries before the compaction's (manifest.ManifestReadOrder: the encrypted
// names first), here a copy of the backup, which builds on the versions the
// prune removed. A restore resolves v3 by it (#1967). The cut check read
// only the stamp's key, which still holds the compaction, so the cycle built
// on a dataset that didn't restore. Any final manifest listed at a key a
// read tries first is a mismatch: a full version, which restores. One at a
// key a read tries after the compaction's isn't read, and the cycle builds
// on v3. Each listing the check uses is covered: the parent's, a recorded
// version's the dataset reads, which checkRewrites uses too, and the root's
// a version below the head is otherwise listed by.
func TestRunOneSync_AManifestBesideTheCompactionThatAReadTriesFirstIsAFullVersion(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, e *uploadEmulator) (p syncRunParams, want map[string]string, v3, key string)
		first bool // the manifest is at a key a read tries before the compaction's
	}{
		{"the head, read first", cutHead2078, true},
		{"the head, read after", cutHead2078, false},
		{"below the head, read first", func(t *testing.T, e *uploadEmulator) (syncRunParams, map[string]string,
			string, string) {
			return cutBelowHead2078(t, e, false)
		}, true},
		{"below the head, read after", func(t *testing.T, e *uploadEmulator) (syncRunParams, map[string]string,
			string, string) {
			return cutBelowHead2078(t, e, false)
		}, false},
		{"below the head, recorded, the dataset reads it, read first", func(t *testing.T, e *uploadEmulator) (
			syncRunParams, map[string]string, string, string) {
			return cutBelowHeadReplacing2078(t, e, true, "b.dat")
		}, true},
		{"below the head, recorded, the dataset reads it, read after", func(t *testing.T, e *uploadEmulator) (
			syncRunParams, map[string]string, string, string) {
			return cutBelowHeadReplacing2078(t, e, true, "b.dat")
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v3, key := c.setup(t, e)
			require.Equal(t, v3, entryRecorded2078(t, p).Compacted)
			root := key[:strings.LastIndex(key, "/")+1]
			other := root + manifest.ManifestFileName // after manifest.json.gz
			if c.first {
				other = root + manifest.EncryptedManifestFileNameGZ
			}
			order := manifest.ManifestReadOrder(p.prefix, v3)
			require.Equal(t, c.first, slices.Index(order, other) < slices.Index(order, key))
			e.putObject(t, other, string(e.object(t, key+preCompactBackupSuffix)))
			n := len(deletionTestVersions(t, e, p.prefix))
			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("warning: %s; note: %s", w, res.CacheNote)
			if c.first {
				assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "a read resolves v3 by the manifest put beside it")
				assert.Contains(t, w, "upload "+v3)
				assert.Contains(t, w, cutCompactionWarning2078)
				assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
				if t.Failed() {
					t.FailNow()
				}
				// A restore refuses to pick a version while a manifest under
				// the prefix can't be read, and the copy at the encrypted name
				// is plaintext: removed, the full version restores on its own.
				e.deleteKeys(t, other)
				assertDatasetRestores(t, e, p.prefix, want)
				return
			}
			assert.True(t, res.NoChanges, "a read resolves v3 by the compaction")
			assert.Empty(t, w)
			assert.Len(t, deletionTestVersions(t, e, p.prefix), n)
		})
	}
}
