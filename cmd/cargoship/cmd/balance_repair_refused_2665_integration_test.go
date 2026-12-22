//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalanceRepair_ARefusalStopsOnlyARepairThatChangesTheManifest pins the
// review of #2665, round 6, finding 3. A compaction backup whose HEAD fails
// leaves unknown whether the version is a compaction, which --repair
// --execute refuses (round 5), as its recount of the shard statistics turns
// on it. Its dry run exited 1 on that whether or not the repair changed
// anything, and --format json said nothing of why. A repair that changes the
// manifest is refused, its dry run says so and exits 1, and the JSON report
// says why (refused); one that changes nothing isn't
// (TestBalance_ABackupHeadDeniedIsUnknown).
func TestBalanceRepair_ARefusalStopsOnlyARepairThatChangesTheManifest(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-repair-refused-2665"
	_, kept, _ := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
		return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
	})
	damaged := e.manifestBody(t, prefix, kept)
	why := &manifest.CompactionBackupUnknownError{Bucket: e.bucket, Key: "k.pre-compact.bak", UploadID: kept,
		Err: errors.New("StatusCode: 403")}

	t.Run("a dry run", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := e.repairTo(prefix, kept, http.DefaultTransport, balanceRepairOptions{json: true, refused: why}, &stdout, &stderr)
		require.ErrorIs(t, err, ErrSilent)
		assert.Contains(t, stderr.String(), "⛔ This balance --repair --execute would be REFUSED: couldn't tell whether dataset prune compacted upload "+kept)
		var report struct {
			DryRun  bool   `json:"dry_run"`
			Refused string `json:"refused"`
		}
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &report), stdout.String())
		assert.True(t, report.DryRun)
		assert.Contains(t, report.Refused, "couldn't tell whether dataset prune compacted upload "+kept, "the report says why")
		assert.Equal(t, damaged, e.manifestBody(t, prefix, kept))
	})

	t.Run("--execute", func(t *testing.T) {
		out, err := e.repairVia(prefix, kept, http.DefaultTransport, balanceRepairOptions{execute: true, refused: why})
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "refusing to balance "+kept+", so nothing was changed: couldn't tell whether dataset prune compacted upload "+kept)
		assert.Contains(t, out, "f000.dat MISBALANCED", "it says what it found")
		assert.Equal(t, damaged, e.manifestBody(t, prefix, kept), "nothing is stored")
	})
}
