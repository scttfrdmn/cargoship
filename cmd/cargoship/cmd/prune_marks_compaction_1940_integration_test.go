//go:build integration

package cmd

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPrune_MarksACompactionWhoseMovedFilesItsVersionsClear pins §6 of
// #1940's design. A balance of a release from v0.31.0 to v0.51.1 moved
// f000.dat of v2 while v2 named only its own chunks, so its order clears it.
// Prune then compacted v2 over v1. The merge records no origin for the
// entry, and wasn't marked, so verify --deep checked it again, and would
// for every later compaction. Prune judges each version as stored before it
// merges them, and marks the merge checked (rebalance_check), so verify
// --deep doesn't check it again; restore still restores each file's bytes.
func TestPrune_MarksACompactionWhoseMovedFilesItsVersionsClear(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-marks-1940"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
	kept := ids[1]
	k, p, _ := e.fileChunk(t, e.manifestOf(t, prefix, kept), "f000.dat")
	_, own := e.chunkMembers(t, k)
	e.oldBalance(t, prefix, kept, own[p], false)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+kept)
	m := e.manifestOf(t, prefix, kept)
	require.NotNil(t, m.RebalanceCheck, "the merge is marked checked:\n%s", out)
	assert.Empty(t, m.RebalanceCheck.Unresolved)
	assert.NotEmpty(t, m.RebalanceCheck.CargoshipVersion)

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Files a balance before v0.52.0 moved", "a manifest marked checked isn't checked again")
	restoresAll(t, url, want)
}

// TestPrune_ACheckOfAVersionThatCouldntRunWarnsAndLeavesTheMergeUnmarked:
// v2 was compacted, then a balance before v0.52.0 moved f001.dat, which v3
// doesn't change. Prune's check of v2, as stored, judges the entry by v2's
// compaction backup; when it can't read it (its HEAD is AccessDenied), the
// compaction of v3 goes ahead as before, unmarked, so verify --deep checks
// the entry, and prune says why. The prune's guard (#1940 design, PR 5)
// reads that backup first, and refuses the prune when it can't
// (TestPruneAndDelete_ACheckThatCantRunRefuses), so here only the reads
// after the guard's are refused.
func TestPrune_ACheckOfAVersionThatCouldntRunWarnsAndLeavesTheMergeUnmarked(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-marks-1940-denied"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 3, "--no-file-checksums")
	v2, v3 := ids[1], ids[2]
	out, err := e.pruneKeeping(t, prefix, dataset, 2)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+v2)
	k, p, _ := e.fileChunk(t, e.manifestOf(t, prefix, v2), "f001.dat")
	_, own := e.chunkMembers(t, k)
	e.oldBalanceOf(t, prefix, v2, "f001.dat", own[p], false)

	// A backup's HEADs after the first, the guard's, are refused until the
	// compaction stores it.
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	stored, headed := map[string]bool{}, map[string]bool{}
	var refused []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+e.bucket), "/")
		if strings.HasSuffix(key, preCompactBackupSuffix) {
			mu.Lock()
			deny := r.Method == http.MethodHead && !stored[key] && headed[key]
			if r.Method == http.MethodHead {
				headed[key] = true
			}
			if deny {
				refused = append(refused, key)
			}
			if r.Method == http.MethodPut {
				stored[key] = true
			}
			mu.Unlock()
			if deny {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	endpointFor1625(t, srv.URL)

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+v3)
	mu.Lock()
	require.NotEmpty(t, refused, "the check's HEAD was refused")
	first := refused[0]
	mu.Unlock()
	assert.Contains(t, out, "Warning: couldn't check the files a balance before v0.52.0 moved in upload "+v2+
		", so the compaction of "+v3+" isn't marked checked, and verify --deep checks them (#1940)")
	assert.Contains(t, out, first, "the warning names the key it couldn't read")
	assert.Nil(t, e.manifestOf(t, prefix, v3).RebalanceCheck, "the merge isn't marked")

	endpointFor1625(t, substrateURL)
	u := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v3
	out, err = runOut(t, NewVerifyCmd(), u, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Files a balance before v0.52.0 moved (#1940): 1", "verify --deep checks the unmarked merge")
	restoresAll(t, u, want)
}
