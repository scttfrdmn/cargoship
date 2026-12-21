//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_APruneAfterACutIsNoFullVersion pins #2083's review, M1. A
// cycle within the entry's age cut the chain at v3, below the head, which a
// `dataset prune` compacted, and recorded it as the version the chain ends
// at compacted. A second `dataset prune --keep-last 1` then compacted v4, the
// head, and removed v3's manifest, keeping the backup beside it, and of v3's
// data those the dataset still reads. The cycle after held v3 to the
// compaction's stamp, counted a version with no manifest listed as one
// written over, and uploaded a full version, warning that v3 no longer held
// the compaction, after every routine prune. The dataset restores from v4,
// which builds on nothing: the cycles after build on it, as on main, and so
// does the expiry, with the backup removed too, which leaves v3 holding
// nothing when v4 replaced every file of it. With v3 deleted outright, the
// checks main makes, goneUploads' and the chain check's, upload a full
// version, which restores.
func TestRunOneSync_APruneAfterACutIsNoFullVersion(t *testing.T) {
	for _, c := range []struct {
		name    string
		replace []string // the files of v3's v4 replaced
		pruned  bool     // a prune, not a delete, removed v3's manifest
		noBak   bool     // and its backup was removed after
	}{
		{"v4 replaced every file of v3's, pruned", []string{"b.dat", "c.dat"}, true, false},
		{"v4 replaced every file of v3's, pruned, the backup removed", []string{"b.dat", "c.dat"}, true, true},
		{"the dataset reads a file of v3's, pruned", []string{"b.dat"}, true, false},
		{"the dataset reads a file of v3's, pruned, the backup removed", []string{"b.dat"}, true, true},
		{"v4 replaced every file of v3's, v3 deleted", []string{"b.dat", "c.dat"}, false, false},
		{"the dataset reads a file of v3's, v3 deleted", []string{"b.dat"}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, want, v3, key := cutBelowHeadReplacing2078(t, e, false, c.replace...)
			require.Equal(t, v3, entryRecorded2078(t, p).Compacted)
			if c.pruned {
				pruneWriter(t, e, p, 1)
				if c.noBak {
					e.deleteKeys(t, key+preCompactBackupSuffix)
				}
			} else {
				// #2653: v3, compacted, names v1's chunk, put back with v1's
				// manifest, which --allow-outside-objects leaves in place.
				out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v3, "--yes",
					"--allow-dependents", "--allow-dropping-files", "--allow-outside-objects", "--region", testRegion)
				require.NoError(t, err, out)
				require.Empty(t, e.keysUnder(t, p.prefix, v3))
			}
			left := e.keysUnder(t, p.prefix, v3)
			t.Logf("left of v3: %v", left)
			for _, k := range left {
				require.False(t, isFinalManifestName(k[strings.LastIndex(k, "/")+1:]), "v3's manifest is removed: %s", k)
			}
			want["d.dat"] = randomText(t, 1<<10)
			touchFile(t, p.sourcePath, "d.dat", want["d.dat"], time.Now().Add(-time.Hour))
			n := len(deletionTestVersions(t, e, p.prefix))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			w := heartbeatWarning(res)
			t.Logf("warning: %s; note: %s; chain %v", w, res.CacheNote, entryChain(t, p))
			assert.NotContains(t, w, cutCompactionWarning2078, "nothing was written over a compaction")
			assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
			if !c.pruned {
				assert.Equal(t, manifest.SyncTypeFull, res.SyncType, "the dataset chains through v3, deleted")
				assert.Contains(t, w, "upload "+v3)
				if t.Failed() {
					t.FailNow()
				}
				assertDatasetRestores(t, e, p.prefix, want)
				return
			}
			assert.NotEqual(t, manifest.SyncTypeFull, res.SyncType, "the dataset restores from v4: the cycle builds on it")
			assert.Empty(t, w)
			if t.Failed() {
				t.FailNow()
			}
			assertDatasetRestores(t, e, p.prefix, want)
			res = requireCacheCycle(t, p)
			assert.True(t, res.NoChanges)
			assert.Empty(t, heartbeatWarning(res))
			expireEntry(t, p)
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			t.Logf("expiry: warning: %s; note: %s; chain %v", heartbeatWarning(res), res.CacheNote, entryChain(t, p))
			assert.True(t, res.NoChanges, "the expiry refreshes")
			assert.Empty(t, heartbeatWarning(res))
			assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1, "no full version")
			assertDatasetRestores(t, e, p.prefix, want)
		})
	}
}
