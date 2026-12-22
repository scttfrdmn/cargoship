//go:build integration

package cmd

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_AFailedReadOfHowItIsStoredIsNoRefusal pins the #2641 review,
// round 9: round 8 sent only the read of the version chain through
// chainReadFailed. A HEAD S3 throttled or denied was still a refusal when
// the guard made it, of the version's manifest or data (CheckChain) or of
// the data a manifest a trust flag let through decides (DataKey), and when
// balance made it, of how that manifest is stored (balanceStoredAs): "would
// be REFUSED: ... isn't one a read trusts", "... it sees stored, which it
// couldn't", or
// "... reading how ... is stored failed", ErrSilent, exit 1. Each is the
// run's error now, exit 1, and no refusal.
//
// DataKey isn't read by --repair, which writes no data. A HEAD of the data S3
// denies is judged by the key the manifest records (CheckChain, #2573), so
// the guard's read of the data is the throttled one; DataKey's is the one S3
// denies, which a manifest that records its key, let through by the flag,
// reaches. The guard HEADs no manifest balance read: it takes how each is
// stored from the GET that read it (ManifestStorageGuard.Chain), and the
// HEAD of another upload's manifest it makes is judged as these are
// (TestGuardReadFailed).
func TestBalance_AFailedReadOfHowItIsStoredIsNoRefusal(t *testing.T) {
	type kind int
	const (
		plain   kind = iota // no KMS
		planted             // data under a KMS key, its manifest stored again outside it without its encryption
		claimed             // data under a KMS key, its manifest, which records the key, stored again outside it
	)
	type fault struct {
		name string
		fail func(http.ResponseWriter)
		says string // in the run's error
	}
	throttled := fault{"throttled", slowDown2641, "StatusCode: 503"}
	denied := fault{"denied", refused, "StatusCode: 403"}
	both := []fault{throttled, denied}

	for i, tc := range []struct {
		name   string
		upload kind
		trust  bool
		data   bool  // the HEAD to fail is of the upload's chunks, else of its manifest
		from   int32 // the first HEAD of it to fail, from 1
		faults []fault
		args   [][]string
	}{
		{name: "the guard's HEAD of the data", upload: plain, data: true, from: 1, faults: []fault{throttled},
			args: [][]string{{"--dry-run"}, {"--repair"}}},
		{name: "the guard's HEAD of the data a trusted manifest decides", upload: claimed, trust: true, data: true,
			from: 1, faults: []fault{denied}, args: [][]string{{"--dry-run"}}},
		{name: "balance's HEAD of how a trusted manifest is stored", upload: planted, trust: true, from: 2,
			faults: both, args: [][]string{{"--dry-run"}, {"--repair"}}},
	} {
		for j, f := range tc.faults {
			t.Run(tc.name+", "+f.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				prefix := fmt.Sprintf("balance2641stored%d%d", i, j)
				var m *manifest.Manifest
				switch tc.upload {
				case plain:
					m = e.chunked2641(t, prefix, 12, 2048)
				default:
					m = e.keyedChunked2614(t, prefix, e.newKey(t), 12, 2048)
					plant := *m
					if tc.upload == planted {
						plant.Encryption = nil
					}
					e.storeOutsideKMS2614(t, &plant)
				}
				before := e.keys(t, prefix)
				key := "/" + manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)
				var heads atomic.Int32
				raceProxy(t, &raceStep{every: true,
					match: func(r *http.Request) bool {
						if r.Method != http.MethodHead {
							return false
						}
						if tc.data {
							if !strings.Contains(r.URL.Path, "/"+prefix+"/uploads/") ||
								!strings.HasSuffix(r.URL.Path, ".tar.zst") {
								return false
							}
						} else if !strings.HasSuffix(r.URL.Path, key) {
							return false
						}
						return heads.Add(1) >= tc.from
					},
					serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) { f.fail(w) }})

				for _, args := range tc.args {
					heads.Store(0)
					if tc.trust {
						args = append(args, "--trust-plaintext-manifest")
					}
					out, err := e.balance(t, prefix, m.UploadID, nil, args...)
					t.Logf("%v:\n%s\nerr: %v", args, out, err)
					require.GreaterOrEqual(t, heads.Load(), tc.from, "%v: the HEAD was made", args)
					require.Error(t, err, "%v:\n%s", args, out)
					assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
					assert.ErrorContains(t, err, f.says, "%v: the run's error is the read's, not ErrSilent", args)
					for _, refusal := range []string{"isn't one a read trusts", "it sees stored, which it couldn't", "reading how"} {
						assert.NotContains(t, out, refusal, "%v: a failed read is no refusal", args)
					}
					assert.Equal(t, before, e.keys(t, prefix), "%v: nothing written", args)
				}
			})
		}
	}
}
