//go:build integration

package cmd

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 7: a run whose every PUT S3 refused, with a 403 to
// each attempt, stored nothing, but round 6 counted a refused PUT with one
// whose answer was lost, so it left a 7-day reservation. A denied PUT is
// the most common failure of a first run (a wrong IAM policy), and each
// retry, under a new upload ID, left another, so once the policy was fixed
// the budget refused the upload over data that was never stored.

// isDirectWrite reports whether r writes a direct upload's file.
func isDirectWrite(r *http.Request) bool {
	return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/files/")
}

// twoFiles is a source of two small files.
func twoFiles(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	for _, name := range []string{"a.dat", "b.dat"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte("cargoship-test 2880: "+name+"\n"), 0o600))
	}
	return src
}

func TestARunWhosePutsS3Refused_ReleasesItsReservation(t *testing.T) {
	e := newUploadEmulator(t)
	for name, tc := range map[string]struct {
		refuse func(*http.Request) bool
		args   []string
	}{
		"direct":  {isDirectWrite, nil},
		"chunked": {isChunkWrite, []string{"--direct-upload=false"}},
	} {
		t.Run(name, func(t *testing.T) {
			useBudgetStore(t)
			runBudgetCmd(t, "set", "resv", "--cost", "1000")
			useEndpoint(t, refusingProxy(t, tc.refuse))
			prefix := fmt.Sprintf("resv-denied-%s-%d", name, time.Now().UnixNano())
			out, err := gatedUpload(t, e, twoFiles(t), prefix, append([]string{"--project", "resv"}, tc.args...)...)
			require.Error(t, err, out)
			require.Contains(t, out, "AccessDenied", "S3 refused the writes")
			requireReleased(t, "an upload whose every write S3 refused")
			// The run says nothing of data stored: no reservation stays.
			assert.NotContains(t, out, "budget reservation stays")
			assert.NotContains(t, out, "stored data")
		})
	}
}

func TestARunWhosePutWasStoredThenRefusedOnItsRetry_LeavesItsReservation(t *testing.T) {
	e := newUploadEmulator(t)
	for name, args := range map[string][]string{
		"direct":  nil,
		"chunked": {"--direct-upload=false"},
	} {
		t.Run(name, func(t *testing.T) {
			useBudgetStore(t)
			runBudgetCmd(t, "set", "resv", "--cost", "1000")
			// The first attempt of each write reaches S3, which stores it,
			// and its answer is lost; S3 refuses each retry with a 403.
			lp := newLosingProxy(t, true)
			useEndpoint(t, lp.url)
			prefix := fmt.Sprintf("resv-lost-denied-%s-%d", name, time.Now().UnixNano())
			out, err := gatedUpload(t, e, twoFiles(t), prefix, append([]string{"--project", "resv"}, args...)...)
			require.Error(t, err, out)
			require.Positive(t, lp.storedCount(), "S3 stored a write whose answer was lost")
			require.Contains(t, out, "AccessDenied", "and refused its retry")
			assert.Len(t, heldUploads(t, storeOf(t)), 1, "a refusal after a lost answer doesn't say the first wasn't stored: %s", out)
			assert.Contains(t, out, "so its budget reservation stays")
		})
	}
}
