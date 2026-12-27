package pipeline

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// restoreProbes2888 are names of the exact forms of the probes a restore
// makes in its destination: the Windows short-name probe, the case probe,
// and the normalization probe, as made (decomposed) and as a file system
// that composes names gives it back.
var restoreProbes2888 = []string{
	".cargoship-restore-probe-0123456789abcdef01234567.tmp",
	"sub/.cargoship-case-probe-0123456789ab-Aa",
	".cargoship-norm-probe-89abcdef0123-e\u0301",
	"sub/.cargoship-norm-probe-456789abcdef-\u00e9",
}

// probeNearMisses2888 are names close to a probe's that aren't one, so they
// are backed up as any file is. No two fold to one name, as a file system
// that ignores case or normalization would make them.
var probeNearMisses2888 = []string{
	"keep.txt",
	".cargoship-restore-probe-0123456789abcdef0123456.tmp",  // 23 hex digits
	".cargoship-restore-probe-AAAAAAAAAAAAAAAAAAAAAAAA.tmp", // upper case
	".cargoship-restore-probe-fedcba9876543210fedcba98.TMP", // another suffix
	".cargoship-case-probe-fedcba987654-aa",                 // the suffix in lower case
	".cargoship-case-probe-0123456789abc-Aa",                // 13 hex digits
	".cargoship-case-probe-111111111111-Aa.txt",             // and more after it
	".cargoship-norm-probe-222222222222-e",                  // no accent
	".cargoship-norm-probe-444444444444-\u00e9x",            // and more after it
	".cargoship-case-probe-333333333333-Aa/inner.txt",       // under a directory of the exact name
}

// TestScanner_LeavesOutAStoppedRestoresProbes pins #2888: a probe file a
// stopped restore left in its destination was backed up by a later upload,
// as #2660's matcher knew only the restore's temporary files. The scan, the
// workload estimate and upload --incremental's change set leave each out,
// as they do those, and count it with them; a near miss is backed up.
func TestScanner_LeavesOutAStoppedRestoresProbes(t *testing.T) {
	root := writeTree2660(t, restoreProbes2888, probeNearMisses2888)
	s, got := scanned2660(t, root)
	assert.ElementsMatch(t, probeNearMisses2888, got, "the scan leaves out exactly the restore's probes")
	assert.Equal(t, int64(len(restoreProbes2888)), s.SkippedRestoreTemps())

	files, _, err := EstimateWorkload(context.Background(), root)
	require.NoError(t, err)
	assert.Equal(t, int64(len(probeNearMisses2888)), files)

	sc, err := NewIncrementalScanner(&manifest.Manifest{}, "")
	require.NoError(t, err)
	changed, err := sc.FilterFiles(root)
	require.NoError(t, err)
	for i := range changed {
		changed[i] = filepath.ToSlash(changed[i])
	}
	assert.ElementsMatch(t, probeNearMisses2888, changed)
	var left []string
	for _, p := range sc.RestoreTemps() {
		rel, err := filepath.Rel(root, p)
		require.NoError(t, err)
		left = append(left, filepath.ToSlash(rel))
	}
	assert.ElementsMatch(t, restoreProbes2888, left, "each recorded, for the caller to name")
}
