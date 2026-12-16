package manifest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/testutil"
)

func init() { testutil.ServeShellWords() }

// TestRecordRemoval_RemovesTheRecordThroughTheShell_2046 pins #2046 for
// the removal a full version's refusal names for the writer's count: the
// command for a host that runs the agent without compose, pasted into each
// shell a user of this platform runs, removes the record, at a path with
// spaces, apostrophes, typographic quotes, %, ^, &, brackets and non-ASCII
// in it. On Windows that command is PowerShell's Remove-Item -LiteralPath.
// Before, it was rm with POSIX quoting on every platform, which PowerShell,
// whose rm is Remove-Item -Path, read as other words, or as a wildcard for
// a path with brackets in it.
func TestRecordRemoval_RemovesTheRecordThroughTheShell_2046(t *testing.T) {
	removal := "rm "
	if runtime.GOOS == "windows" {
		removal = "Remove-Item "
	}
	dir := filepath.Join(t.TempDir(), "it's 100% ^&’ [1] café")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, "ab12.lastscan")
	for name, reset := range map[string]func() string{
		"LastScanReset":       func() string { return (&DeletionCapError{LastScanRecord: record}).LastScanReset() },
		"UnusableRecordReset": func() string { return (&DeletionCapError{UnusableRecord: record}).UnusableRecordReset() },
	} {
		t.Run(name, func(t *testing.T) {
			msg := reset()
			cmds := testutil.Backticked(msg, removal)
			if len(cmds) != 1 {
				t.Fatalf("%d commands that start %q, not 1, in %s", len(cmds), removal, msg)
			}
			for _, sh := range testutil.Shells(t) {
				if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
				testutil.RunShell(t, sh, cmds[0])
				if _, err := os.Stat(record); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s ran `%s`, and the record is still there (%v)", filepath.Base(sh), cmds[0], err)
				}
			}
		})
	}
}
