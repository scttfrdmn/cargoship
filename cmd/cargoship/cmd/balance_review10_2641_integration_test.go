//go:build integration

package cmd

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_AParentThatIsntWhereItLooksFirstIsJudgedByEveryPlace pins the
// #2641 review, round 10, 1: a version's parent is read where it is stored
// now, and, when it isn't there, where a release before v0.44.0 stored it
// (/PREFIX/uploads/, #2486). Those are places one manifest may be, and the
// chain's read judged their errors as one: a not-found at the first, beside
// a read S3 failed at the next, was a manifest that isn't there, refused
// with "No flag gets past this ... sync --force". It is that manifest's fault
// only when it is at none of them; a read S3 throttled or denied at any is
// the run's error, exit 1, and no refusal.
func TestBalance_AParentThatIsntWhereItLooksFirstIsJudgedByEveryPlace(t *testing.T) {
	for i, tc := range []struct {
		name string
		// fail answers each read under the parent's pre-v0.44.0 root; nil
		// leaves it to the emulator, which holds nothing there.
		fail func(w http.ResponseWriter)
		says string // in the run's error; "" for the refusal
	}{
		{name: "throttled where a release before v0.44.0 stored it", fail: slowDown2641, says: "SlowDown"},
		{name: "denied there", fail: refused, says: "AccessDenied"},
		{name: "not there either"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("balance2641places%d", i)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2641 a\n"})
			require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
			touchFile(t, src, "b.txt", "cargoship-test 2641 b\n", time.Now().Add(time.Minute))
			require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			parent, child := vs[0], vs[1]
			if child.PreviousManifestID != parent.UploadID {
				parent, child = child, parent
			}
			require.Equal(t, parent.UploadID, child.PreviousManifestID)
			// The parent's manifest isn't where it is stored now.
			e.deleteKeys(t, manifest.UploadKey(prefix, parent.UploadID, manifest.ManifestFileNameGZ))
			var reads atomic.Int32
			if tc.fail != nil {
				rooted := "//" + prefix + "/uploads/" + parent.UploadID + "/"
				raceProxy(t, &raceStep{every: true,
					match: func(r *http.Request) bool {
						return r.Method == http.MethodGet && strings.Contains(r.URL.Path, rooted)
					},
					serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
						reads.Add(1)
						tc.fail(w)
					}})
			}

			for _, args := range [][]string{{"--dry-run"}, {"--repair"}} {
				reads.Store(0)
				out, err := e.balance(t, prefix, child.UploadID, nil, args...)
				t.Logf("%v:\n%s\nerr: %v", args, out, err)
				require.Error(t, err, "%v:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				if tc.fail == nil {
					assert.Contains(t, out+err.Error(), "No flag gets past this", "%v: at none of them, it is refused", args)
					assert.Contains(t, out, "would be REFUSED", "%v", args)
					continue
				}
				require.Positive(t, reads.Load(), "%v: the parent was looked for where a release before v0.44.0 stored it",
					args)
				assert.ErrorContains(t, err, tc.says, "%v: the run's error is the read's", args)
				assert.ErrorContains(t, err, parent.UploadID, "%v", args)
				assert.NotContains(t, out+err.Error(), "No flag gets past this", "%v: a failed read isn't the manifest's",
					args)
				assert.NotContains(t, out, "would be REFUSED", "%v: a failed read is no refusal", args)
			}
		})
	}
}
