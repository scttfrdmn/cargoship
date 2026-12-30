//go:build integration

package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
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

// denyBackupHeads is a transport that answers each HEAD of a compaction
// backup but spare's 403 AccessDenied, and sends the rest on.
type denyBackupHeads struct {
	spare string
	mu    sync.Mutex
	heads map[string]int // every backup HEAD it was sent, by key
}

// RoundTrip refuses a HEAD of a backup but spare's, and counts every backup
// HEAD.
func (d *denyBackupHeads) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix) {
		d.mu.Lock()
		d.heads[r.URL.Path]++
		d.mu.Unlock()
		if !strings.Contains(r.URL.Path, "/uploads/"+d.spare+"/") {
			return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Header: http.Header{},
				Body: http.NoBody, Request: r}, nil
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// compactionBalancedV2 is a dataset of three versions under prefix whose v2
// a prune compacted, then a balance before v0.52.0 moved v2's f001.dat,
// which v3 doesn't change, with its own bytes.
func compactionBalancedV2(t *testing.T, e *uploadEmulator, prefix string) (want map[string]string, v2, v3, dataset string) {
	t.Helper()
	want, ids, dataset := compactionRaceChain(t, e, prefix, 3, "--no-file-checksums")
	v2, v3 = ids[1], ids[2]
	out, err := e.pruneKeeping(t, prefix, dataset, 2)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+v2)
	k, p, _ := e.fileChunk(t, e.manifestOf(t, prefix, v2), "f001.dat")
	_, own := e.chunkMembers(t, k)
	e.oldBalanceOf(t, prefix, v2, "f001.dat", own[p], false)
	return want, v2, v3, dataset
}

// TestPrune_TheCompactionTakesTheGuardsCheck pins #2432 review nit 5's cost:
// the prune's guard and the compaction's own check (§6) each read the
// backups of the versions merged. The compaction now takes the guard's
// check: each backup is HEADed once in the prune. That check also read
// f001.dat's chunks and vouched for it by its content, which §6's own
// check, reading no chunk's data, can't, so the merge is marked.
func TestPrune_TheCompactionTakesTheGuardsCheck(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-marks-1940-reuse"
	want, _, v3, dataset := compactionBalancedV2(t, e, prefix)
	count := &denyBackupHeads{heads: map[string]int{}} // as a handler, it only counts
	srv := httptest.NewServer(countingHandler(count, httputil.NewSingleHostReverseProxy(mustParse(t, substrateURL))))
	t.Cleanup(srv.Close)
	endpointFor1625(t, srv.URL)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+v3)
	count.mu.Lock()
	for k, n := range count.heads {
		if !strings.Contains(k, "/uploads/"+v3+"/") {
			assert.Equal(t, 1, n, "%s is HEADed once, by the guard", k)
		}
	}
	assert.NotEmpty(t, count.heads)
	count.mu.Unlock()
	m := e.manifestOf(t, prefix, v3)
	require.NotNil(t, m.RebalanceCheck, "the merge is marked:\n%s", out)
	assert.Empty(t, m.RebalanceCheck.Unresolved)

	endpointFor1625(t, substrateURL)
	u := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v3
	restoresAll(t, u, want)
}

// TestCompactVersion_ACheckThatCouldntRunWarnsAndLeavesTheMergeUnmarked: a
// compaction no guard checked checks each version as stored itself (§6),
// and when it can't read the compaction backup the order of v2's moved
// f001.dat needs (its HEAD is AccessDenied), the compaction of v3 goes ahead
// as before, unmarked, so verify --deep checks the entry, and says why.
// #2432 review nit 8: every backup HEAD but v3's own is refused, whichever
// read comes first, rather than each after its first; a prune's compaction
// takes its
// guard's check (TestPrune_TheCompactionTakesTheGuardsCheck), whose own
// failure refuses the prune (TestPruneAndDelete_ACheckThatCantRunRefuses).
func TestCompactVersion_ACheckThatCouldntRunWarnsAndLeavesTheMergeUnmarked(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-marks-1940-denied"
	want, v2, v3, dataset := compactionBalancedV2(t, e, prefix)
	deny := &denyBackupHeads{spare: v3, heads: map[string]int{}}
	client := s3.New(e.s3.Options(), func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: deny} })

	var warn strings.Builder
	compacted, err := compactVersion(context.Background(), &warn, client, e.bucket, prefix, v3, dataset, time.Time{}, nil, nil, newPruneTrust(client, nil, e.bucket, prefix, false, nil))
	require.NoError(t, err, warn.String())
	require.True(t, compacted)
	deny.mu.Lock()
	refused := 0
	var keys []string
	for k, n := range deny.heads {
		if !strings.Contains(k, "/uploads/"+v3+"/") {
			refused += n
			keys = append(keys, strings.TrimPrefix(k, "/"+e.bucket+"/"))
		}
	}
	deny.mu.Unlock()
	require.NotZero(t, refused, "the check's HEAD was refused: %v\n%s", deny.heads, warn.String())
	assert.Contains(t, warn.String(), "Warning: couldn't check the files a balance before v0.52.0 moved in upload "+v2+
		", so the compaction of "+v3+" isn't marked checked, and verify --deep checks them (#1940)")
	assert.True(t, slices.ContainsFunc(keys, func(k string) bool { return strings.Contains(warn.String(), k) }),
		"the warning names a key it couldn't read, of %v:\n%s", keys, warn.String())
	assert.Nil(t, e.manifestOf(t, prefix, v3).RebalanceCheck, "the merge isn't marked")

	u := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v3
	out, err := runOut(t, NewVerifyCmd(), u, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Files a balance before v0.52.0 moved (#1940): 1", "verify --deep checks the unmarked merge")
	restoresAll(t, u, want)
}

// countingHandler counts, in d, each backup HEAD next is sent.
func countingHandler(d *denyBackupHeads, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix) {
			d.mu.Lock()
			d.heads[r.URL.Path]++
			d.mu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

// mustParse is url.Parse of u, which must parse.
func mustParse(t *testing.T, u string) *url.URL {
	t.Helper()
	p, err := url.Parse(u)
	require.NoError(t, err)
	return p
}
