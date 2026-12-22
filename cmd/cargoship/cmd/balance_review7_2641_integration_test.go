//go:build integration

package cmd

import (
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// headCounter2641 fronts the emulator for the commands the test runs, and
// counts the HEADs of each key in e's bucket. It returns the counts so far.
func (e *uploadEmulator) headCounter2641(t *testing.T) func() map[string]int {
	t.Helper()
	var mu sync.Mutex
	heads := map[string]int{}
	raceProxy(t, &raceStep{every: true, match: func(r *http.Request) bool {
		if key, ok := strings.CutPrefix(r.URL.Path, "/"+e.bucket+"/"); ok && r.Method == http.MethodHead {
			mu.Lock()
			heads[key]++
			mu.Unlock()
		}
		return false
	}})
	return func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[string]int, len(heads))
		for k, n := range heads {
			out[k] = n
		}
		return out
	}
}

// TestBalance_HeadsEachChunkItMovesFilesOutOfOnce pins the #2641 review,
// round 7, 3: InspectSourceChunks HEADs each chunk a balance moves files out
// of, and refuseMoveOutOfKMS then HEADed each again, one at a time, to read
// its key: 5,000 chunks cost 10,000 HEADs. It judges by the first HEAD now,
// a dry run's and an execution's alike. The check of the chain HEADs up to
// three of the version's objects of its own, which here is its one chunk, so
// that chunk is HEADed twice now, and was three times.
func TestBalance_HeadsEachChunkItMovesFilesOutOfOnce(t *testing.T) {
	for _, mode := range [][]string{{"--dry-run"}, {"--execute", "--yes"}} {
		t.Run(mode[0], func(t *testing.T) {
			e := newUploadEmulator(t)
			key := e.newKey(t)
			e.defaultKMS2641(t, key)
			const prefix = "balance2641heads"
			m := e.chunked2641(t, prefix, 12, 2048)
			require.Nil(t, m.Encryption, "the test needs an upload whose manifest records no key, which #903 balances")
			chunks := map[string]bool{}
			for _, c := range m.Chunks {
				chunks[manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)] = true
			}
			heads := e.headCounter2641(t)

			out, err := e.balance(t, prefix, m.UploadID, nil, append(mode, "--threshold", "1.01")...)
			t.Log(out)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "No files to move", "the test needs a balance that moves files")
			seen := 0
			for k, n := range heads() {
				if !chunks[k] {
					continue
				}
				seen++
				t.Logf("HEADs of %s: %d", k, n)
				assert.LessOrEqual(t, n, 2, "%s: one HEAD as balance inspects it, and one as the chain is judged", k)
			}
			require.NotZero(t, seen, "the balance HEADs the chunk it moves files out of")
		})
	}
}

// TestBalanceDryRun_AFailedReadIsntARefusal pins the #2641 review, round 7,
// 2: a dry run wrapped every error of its checks of the chunks' keys as
// what --execute would refuse, so a read of the bucket's default encryption
// that S3 failed, 500 each try, printed "would be REFUSED". It says no
// refusal now. Round 8, 3: nor does it fail, exit 1, on a read v0.54.0's dry
// run never made: the class it can't tell is unknown, with the error, as for
// a HEAD that fails.
func TestBalanceDryRun_AFailedReadIsntARefusal(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	e.defaultKMS2641(t, key)
	const prefix = "balance2641dryfail"
	m := e.chunked2641(t, prefix, 12, 2048)
	require.Nil(t, m.Encryption, "the test needs an upload whose manifest records no key, which #903 balances")
	var fired atomic.Bool
	failed := &raceStep{every: true, match: func(r *http.Request) bool {
		return r.Method == http.MethodGet && r.URL.Query().Has("encryption")
	}, serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		fired.Store(true)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code>` +
			`<Message>cargoship-test 2641</Message></Error>`))
	}}
	raceProxy(t, failed)

	out, err := e.balance(t, prefix, m.UploadID, nil, "--dry-run", "--threshold", "1.01")
	t.Logf("%s\nerr: %v", out, err)
	require.True(t, fired.Load(), "the dry run read the bucket's default:\n%s", out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Storage class:     unknown")
	assert.Contains(t, out, "InternalError")
	assert.NotContains(t, out, "would be REFUSED", "a read that failed shows nothing --execute would refuse")
	assert.NotContains(t, out, "--execute would refuse")
}
