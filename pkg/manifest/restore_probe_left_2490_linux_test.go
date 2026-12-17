package manifest

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// appendOnlyEnv2490 names a directory that holds, for each row of
// TestProbes_NameWhatTheyCouldntRemove, a directory with the append-only
// attribute, as the CI job that makes them with sudo sets it (the #2523
// review): a runner's user can't set the attribute.
const appendOnlyEnv2490 = "CARGOSHIP_APPEND_ONLY_DIR"

// noRemoval2490 is a directory for row in which a file or directory can be
// made and none removed, and the reason a remove there fails: on Linux, one
// with the append-only attribute, which stops root too (the #2523 review).
// It is the one for row under CARGOSHIP_APPEND_ONLY_DIR, which then must
// be there, or else one chattr makes, which takes CAP_LINUX_IMMUTABLE, as
// root has; without that, it skips.
func noRemoval2490(t *testing.T, row string) (dir, reason string) {
	t.Helper()
	const denied = "operation not permitted"
	if base := os.Getenv(appendOnlyEnv2490); base != "" {
		dir := filepath.Join(base, row)
		info, err := os.Stat(dir)
		require.NoError(t, err, "%s is set", appendOnlyEnv2490)
		require.True(t, info.IsDir(), "%s is a directory", dir)
		return dir, denied
	}
	chattr, err := exec.LookPath("chattr")
	if err != nil {
		t.Skip("no chattr, to make a directory append-only")
	}
	dir = filepath.Join(t.TempDir(), row)
	require.NoError(t, os.Mkdir(dir, 0o700))
	if out, err := exec.Command(chattr, "+a", dir).CombinedOutput(); err != nil {
		t.Skipf("chattr +a takes CAP_LINUX_IMMUTABLE, as root has, or a filesystem that keeps the attribute "+
			"(%s is set by the CI job that makes such directories): %v: %s", appendOnlyEnv2490, err, out)
	}
	// Before t.TempDir's removal, which runs after: the attribute keeps
	// what was made in it.
	t.Cleanup(func() { _ = exec.Command(chattr, "-a", dir).Run() })
	return dir, denied
}
