//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_ANoGainBalanceOfAMisbalancedVersionIsntRefused pins #2658.
// The misbalanced guard (#2450) ran whenever a version wasn't balanced, so
// balance --execute and --dry-run refused, exit 1, a version holding a
// MISBALANCED or an ORDER UNKNOWN file even when the balance would move
// nothing: since #2629 a balance moves nothing that doesn't lower the
// imbalance. Here the kept version lists one file of its own, f000.dat, in
// one of four shards, and no move of it lowers that. A balance that moves
// nothing writes and deletes nothing, so it isn't checked, as one of a
// version --threshold calls balanced isn't (#2450): it says it moves
// nothing, and exits 0. verify --deep still reports the file.
func TestBalance_ANoGainBalanceOfAMisbalancedVersionIsntRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		vacate  bool
		verdict string
		fails   bool // verify --deep exits 1
	}{
		{name: "misbalanced", verdict: "f000.dat MISBALANCED", fails: true},
		{name: "order unknown", vacate: true, verdict: "f000.dat ORDER UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "balance-no-gain-2658-" + strings.ReplaceAll(tc.name, " ", "-")
			_, kept, _ := misbalancedVersion(t, e, prefix, tc.vacate, func() (map[string]string, []string, string) {
				return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
			})
			if tc.vacate {
				// As TestBalance_AnOrderUnknownFileNeedsAcceptUnresolved:
				// with the compaction's backup gone too, when the balance
				// that moved f000.dat ran can't be told.
				_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix)})
				require.NoError(t, err)
			}
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
			before := objectsUnder2090(t, e.s3, e.bucket, prefix)

			for _, args := range [][]string{{"--dry-run"}, {"--execute", "--yes"}} {
				out, err := runOut(t, NewBalanceCmd(), append([]string{url, "--region", testRegion}, args...)...)
				require.NoError(t, err, "%v: a balance that moves nothing isn't refused:\n%s", args, out)
				assert.Contains(t, out, "moving whole files can't lower that, so a rebalance would move nothing", "%v", args)
				assert.Contains(t, out, "No rebalancing possible - moving whole files can't lower the imbalance", "%v", args)
				assert.NotContains(t, out, "refusing to balance", "%v", args)
				assert.NotContains(t, out, "would be REFUSED", "%v", args)
				assert.NotContains(t, out, tc.verdict, "%v: a balance that moves nothing isn't checked", args)
				assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "%v: nothing written or deleted", args)
			}

			out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			if tc.fails {
				require.Error(t, err, out)
			} else {
				require.NoError(t, err, out)
			}
			assert.Contains(t, out, "f000.dat", "verify --deep still reports the file")
		})
	}
}
