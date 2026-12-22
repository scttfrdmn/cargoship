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

// TestBalance_ACompactionThatRecordsItselfNeedsNoBackup pins the review of
// #2665, round 6, finding 1. A compaction was told only by the backup prune
// keeps beside it, and prune's recovery advice said to copy that backup
// elsewhere and delete it. Once it was gone, a compaction whose merged
// entries are in a layout EntryOwners doesn't recognize was taken for wholly
// its own: balance --execute moved those files and deleted the chunk they
// vacated, which may be a merged version's. Since v0.55.0 a compaction
// records itself (Manifest.Compaction), so a balance with no backup to find
// refuses it, as one with the backup does, and writes nothing.
func TestBalance_ACompactionThatRecordsItselfNeedsNoBackup(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-compaction-record-2665"
	want := map[string]string{"a.dat": randomText(t, 16<<10), "b.dat": randomText(t, 16<<10)}
	id, m, _ := uploadNoMergeWrote(t, e, prefix, want)
	m.Compaction = &manifest.CompactionRecord{CompactedAt: time.Now().UTC(), CargoshipVersion: "0.55.0"}
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	bak := prefix + "/uploads/" + id + "/" + manifest.ManifestFileNameGZ + manifest.CompactionBackupSuffix
	before := e.keys(t, prefix)
	require.NotContains(t, before, bak, "no backup: its advice said to delete it")

	for _, args := range [][]string{{"--dry-run", "--threshold", "1.01"}, {"--execute", "--yes", "--threshold", "1.01"}} {
		t.Run(strings.Join(args[:1], " "), func(t *testing.T) {
			out, err := e.balance(t, prefix, id, nil, args...)
			said := out
			if err != nil {
				said += err.Error()
			}
			require.Error(t, err, out)
			assert.Contains(t, said, "a version dataset prune compacted lists the entries of each version it merged")
			assert.Contains(t, said, "🔗 dataset prune compacted "+id+" (its manifest records it, by v0.55.0 at ")
			assert.Equal(t, before, e.keys(t, prefix), "nothing is written or deleted")
		})
	}
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, want)
}
