package manifest

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restoreProbes2888 are names of the exact forms of the probes a restore
// makes in its destination: the Windows short-name probe, the case probe,
// and the normalization probe, as made (decomposed) and as a file system
// that composes names gives it back.
var restoreProbes2888 = []string{
	".cargoship-restore-probe-0123456789abcdef01234567.tmp",
	".cargoship-case-probe-0123456789ab-Aa",
	".cargoship-norm-probe-89abcdef0123-e\u0301",
	".cargoship-norm-probe-456789abcdef-\u00e9",
}

// probeNearMisses2888 are names close to a probe's that aren't one, so they
// are backed up as any file is. No two fold to one name, as a file system
// that ignores case or normalization would make them.
var probeNearMisses2888 = []string{
	".cargoship-restore-probe-0123456789abcdef0123456.tmp",   // 23 hex digits
	".cargoship-restore-probe-0123456789abcdef012345678.tmp", // 25
	".cargoship-restore-probe-AAAAAAAAAAAAAAAAAAAAAAAA.tmp",  // upper case
	".cargoship-restore-probe-fedcba9876543210fedcba98.TMP",  // another suffix
	".cargoship-restore-probe-.tmp",
	".cargoship-case-probe-fedcba987654-aa",             // the suffix in lower case
	".cargoship-case-probe-0123456789abc-Aa",            // 13 hex digits
	".cargoship-case-probe-0123456789abcdef01234567-Aa", // 24
	".cargoship-case-probe-BBBBBBBBBBBB-Aa",             // upper case
	".cargoship-case-probe-111111111111-Aa.txt",         // and more after it
	".cargoship-norm-probe-222222222222-e",              // no accent
	".cargoship-norm-probe-33333333333-\u00e9",          // 11 hex digits
	".cargoship-norm-probe-444444444444-\u00e9x",        // and more after it
	".cargoship-norm-probe-555555555555\u00e9",          // no dash
	"cargoship-case-probe-666666666666-Aa",              // no leading dot
	".cargoship-probe-777777777777-Aa",                  // another prefix
}

// TestIsRestoreTempName_Probes pins #2888: #2660's matcher knew only the
// restore's temporary files, so a probe file a stopped restore left in its
// destination was backed up by a later upload or sync. Each probe's exact
// form is left out, and nothing broader.
func TestIsRestoreTempName_Probes(t *testing.T) {
	for _, n := range restoreProbes2888 {
		assert.True(t, IsRestoreTempName(n), "%q is a probe's name", n)
	}
	for _, n := range probeNearMisses2888 {
		assert.False(t, IsRestoreTempName(n), "%q is any file's name", n)
	}
	assert.False(t, IsRestoreTempName("sub/"+restoreProbes2888[1]), "a base name only")

	// The names the probes make, by the same construction, over random parts.
	for range 64 {
		var long [restoreTempHexDigits / 2]byte
		var short [probeHexDigits / 2]byte
		_, err := rand.Read(long[:])
		require.NoError(t, err)
		_, err = rand.Read(short[:])
		require.NoError(t, err)
		assert.True(t, IsRestoreTempName(shortNameProbeName(long)), shortNameProbeName(long))
		c := caseProbeName(short)
		assert.True(t, IsRestoreTempName(c), c)
		assert.NotEqual(t, c, strings.ToLower(c), "the case probe looks its name up in lower case")
		nfd, nfc := normProbeNames(short)
		assert.True(t, IsRestoreTempName(nfd), "%+q", nfd)
		assert.True(t, IsRestoreTempName(nfc), "%+q", nfc)
		assert.NotEqual(t, nfd, nfc, "the normalization probe looks its name up by another form")
	}
	// What a probe makes, it removes.
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	var warn strings.Builder
	_, assumed := caseInsensitive(root, &warn)
	require.NoError(t, assumed)
	_, assumed = normalizationInsensitive(root, &warn)
	require.NoError(t, assumed)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Empty(t, warn.String())
}

// TestScanLocalTree_LeavesOutAStoppedRestoresProbes pins #2888 for the scan
// sync's delta works from, as #2660 does for the temporary files: each
// probe is left out and recorded, for the caller to name, and a near miss is
// backed up.
func TestScanLocalTree_LeavesOutAStoppedRestoresProbes(t *testing.T) {
	probes := []string{restoreProbes2888[0], "sub/" + restoreProbes2888[1], restoreProbes2888[2], "sub/" + restoreProbes2888[3]}
	kept := append([]string{"keep.txt"}, probeNearMisses2888...)
	root := t.TempDir()
	for _, n := range append(append([]string{}, probes...), kept...) {
		p := filepath.Join(root, filepath.FromSlash(n))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, nil, 0o600)) // a probe is empty
	}

	tree, err := ScanLocalTree(root, nil)
	require.NoError(t, err)
	var got []string
	for _, f := range tree.Files {
		got = append(got, filepath.ToSlash(f.Path))
	}
	assert.ElementsMatch(t, kept, got)
	var left []string
	for _, p := range tree.RestoreTemps {
		rel, err := filepath.Rel(tree.Root, p)
		require.NoError(t, err)
		left = append(left, filepath.ToSlash(rel))
	}
	assert.ElementsMatch(t, probes, left)
}
