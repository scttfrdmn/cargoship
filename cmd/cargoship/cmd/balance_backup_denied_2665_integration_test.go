//go:build integration

package cmd

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// backupHeadDeniedEndpoint points the CLI at a proxy in front of the
// emulator that answers each HEAD of a compaction backup with 403, as S3
// answers a HEAD of a missing key from a caller without s3:ListBucket. It
// returns how many it answered.
func backupHeadDeniedEndpoint(t *testing.T) func() int {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var denied int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, manifest.CompactionBackupSuffix) {
			denied++
			w.WriteHeader(http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	return func() int { return denied }
}

// TestBalance_ABackupHeadDeniedIsUnknown pins the review of #2665, round 5.
// balance HEADs the compaction backup of a manifest it would take wholly for
// its own though some keys name no upload (round 4, finding 2), and refused,
// exit 1, on any answer but NotFound. S3 answers a HEAD of a missing key
// with 403 to a caller without s3:ListBucket, so a read-only role scoped to
// the prefix's objects, which v0.54.0 gave the analysis, was refused it,
// and nothing said which permission it lacked. Now the analysis warns,
// naming the backup and s3:ListBucket, and goes on as before; a dry run, of
// a balance, says its --execute would be refused, and exits 1; --execute
// refuses, naming s3:ListBucket. None writes anything. Round 6, finding 3:
// a repair is refused only when it changes the manifest; this one has
// nothing to repair, so --repair and --repair --execute say so, and exit 0
// (TestBalanceRepair_ARefusalStopsOnlyARepairThatChangesTheManifest).
func TestBalance_ABackupHeadDeniedIsUnknown(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-backup-denied-2665"
	want := map[string]string{"a.dat": randomText(t, 16<<10), "b.dat": randomText(t, 16<<10)}
	id, _, _ := uploadNoMergeWrote(t, e, prefix, want)
	bak := prefix + "/uploads/" + id + "/" + manifest.ManifestFileNameGZ + manifest.CompactionBackupSuffix
	before := e.keys(t, prefix)
	denied := backupHeadDeniedEndpoint(t)

	for _, tc := range []struct {
		name    string
		args    []string
		refused bool   // exits 1
		want    string // what it says
	}{
		{name: "the analysis", args: nil,
			want: "⚠ couldn't tell whether dataset prune compacted upload " + id},
		{name: "a dry run", args: []string{"--dry-run", "--threshold", "1.01"}, refused: true,
			want: "⛔ This balance --execute would be REFUSED: couldn't tell whether dataset prune compacted upload " + id},
		{name: "--execute", args: []string{"--execute", "--yes", "--threshold", "1.01"}, refused: true,
			want: "refusing to balance " + id + ", so nothing was changed: couldn't tell whether dataset prune compacted upload " + id},
		{name: "a repair's dry run", args: []string{"--repair"},
			want: "⚠ couldn't tell whether dataset prune compacted upload " + id},
		{name: "--repair --execute", args: []string{"--repair", "--execute"},
			want: "⚠ couldn't tell whether dataset prune compacted upload " + id},
	} {
		t.Run(tc.name, func(t *testing.T) {
			was := denied()
			out, err := e.balance(t, prefix, id, nil, tc.args...)
			said := out
			if err != nil {
				said += err.Error()
			}
			assert.Equal(t, was+1, denied(), "it HEADs the backup once")
			if tc.refused {
				require.Error(t, err, out)
			} else {
				require.NoError(t, err, out) // it prints the analysis to os.Stdout, which this doesn't read
			}
			assert.Contains(t, said, tc.want)
			if slices.Contains(tc.args, "--dry-run") { // round 6, nit
				assert.Contains(t, said, "No plan is shown: whose each entry is can't be told until that HEAD succeeds")
				assert.NotContains(t, said, "Dry Run Results")
			}
			if slices.Contains(tc.args, "--repair") {
				assert.Contains(t, said, "This repair changes nothing, so that doesn't stop it")
				assert.NotContains(t, said, "REFUSED")
			}
			assert.Contains(t, said, "s3://"+e.bucket+"/"+bak, "it names the backup")
			assert.Contains(t, said, "s3:ListBucket", "it names the permission")
			assert.Equal(t, before, e.keys(t, prefix), "nothing is written or deleted")
		})
	}
}
