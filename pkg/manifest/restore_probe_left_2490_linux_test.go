package manifest

import (
	"fmt"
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
// root has; without that, it skips (setAppendOnly2490).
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
	base := t.TempDir()
	// The #2523 review, round 2, S1: busybox's chattr (Alpine, and other
	// minimal images) says it can't set the attribute, and exits 0 all the
	// same. A file is made in a directory of its own, beside the row's, and
	// removed: where that works, the attribute isn't set.
	check := filepath.Join(base, "check")
	require.NoError(t, os.Mkdir(check, 0o700))
	if why := setAppendOnly2490(t, chattr, check); why != "" {
		t.Skip(why)
	}
	probe := filepath.Join(check, "probe")
	require.NoError(t, os.WriteFile(probe, nil, 0o600))
	if os.Remove(probe) == nil {
		t.Skipf("chattr +a exited 0, but a file made in the directory could be removed: it takes "+
			"CAP_LINUX_IMMUTABLE, as root has, or a filesystem that keeps the attribute (%s is set by the CI job "+
			"that makes such directories)", appendOnlyEnv2490)
	}
	dir = filepath.Join(base, row)
	require.NoError(t, os.Mkdir(dir, 0o700))
	if why := setAppendOnly2490(t, chattr, dir); why != "" {
		t.Skip(why)
	}
	return dir, denied
}

// setAppendOnly2490 sets the append-only attribute on dir with chattr, and
// clears it at the test's end, before t.TempDir's removal, which runs
// after: the attribute keeps what was made in it. It says why chattr
// failed, "" when it didn't.
func setAppendOnly2490(t *testing.T, chattr, dir string) string {
	t.Helper()
	if out, err := exec.Command(chattr, "+a", dir).CombinedOutput(); err != nil {
		return fmt.Sprintf("chattr +a takes CAP_LINUX_IMMUTABLE, as root has, or a filesystem that keeps the "+
			"attribute (%s is set by the CI job that makes such directories): %v: %s", appendOnlyEnv2490, err, out)
	}
	t.Cleanup(func() { _ = exec.Command(chattr, "-a", dir).Run() })
	return ""
}
