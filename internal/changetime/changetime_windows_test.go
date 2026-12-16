//go:build windows

package changetime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
)

// TestHandleChangeTime_NTFSAndReFSGiveOne_2418 pins the reader #2418 added
// on the volume the tests run on, and never skips (#2424 review). The other
// tests skip where no change time is read, as on FAT, so a reader that broke
// on NTFS (FILE_BASIC_INFO's layout edited, the call no longer made) showed
// in Cross-Platform Smoke as skips, which it doesn't print, and the checks
// went back to the size and last write time alone. The call must succeed on
// any volume, and give a ChangeTime, which Stat carries, exactly where the
// volume keeps one.
func TestHandleChangeTime_NTFSAndReFSGiveOne_2418(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.dat")
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test 2418"), 0o600))
	keeps, fileSystem, err := testutil.VolumeKeepsChangeTime(path)
	require.NoError(t, err)
	t.Logf("the volume's file system is %q", fileSystem)

	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	change, err := handleChangeTime(f)
	require.NoError(t, err, "FILE_BASIC_INFO must be readable from the handle on %s", fileSystem)
	info, err := Stat(f)
	require.NoError(t, err)
	if !keeps {
		assert.True(t, change.IsZero(), "%s keeps no ChangeTime, and the reader gave %v", fileSystem, change)
		assert.True(t, Of(info).IsZero())
		return
	}
	require.False(t, change.IsZero(), "%s keeps a ChangeTime, and the reader gave none", fileSystem)
	assert.False(t, Of(info).IsZero(), "Stat must carry the ChangeTime on %s", fileSystem)
	assert.False(t, Of(info).Before(change), "Stat reads it after the reader did")
}
