package changetime

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
)

// statOpen is Stat of the file at path.
func statOpen(t *testing.T, path string) os.FileInfo {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	info, err := Stat(f)
	require.NoError(t, err)
	return info
}

// TestStat_AnInPlaceRewriteMovesTheChangeTime_2418 is #2418's premise on
// the platform it runs on. A same-size rewrite in place whose writer sets
// the modification time back leaves the file's size and modification time
// as they were, and moves its change time, which Stat gives: on Windows
// from the handle, where os.File.Stat gives none.
func TestStat_AnInPlaceRewriteMovesTheChangeTime_2418(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.dat")
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test 2418 the old bytes"), 0o600))
	mtime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	before := statOpen(t, path)
	was := Of(before)
	if was.IsZero() {
		// #2424 review: only where the volume keeps none. On one that keeps
		// one, a zero is a broken reader, which a skip would hide.
		keeps, fileSystem, err := testutil.VolumeKeepsChangeTime(path)
		require.NoError(t, err)
		require.False(t, keeps, "the volume keeps a change time (%q), and Stat gave none", fileSystem)
		t.Skipf("this volume (%s) keeps no change time", fileSystem)
	}
	assert.WithinDuration(t, time.Now(), was, time.Hour, "the change time is when the file last changed")

	// A coarse clock (Linux's, NTFS's tick) can stamp a change made at once
	// with the same time: rewrite it until its change time moves.
	for deadline := time.Now().Add(10 * time.Second); ; {
		require.NoError(t, os.WriteFile(path, []byte("cargoship-test 2418 the NEW bytes"), 0o600))
		require.NoError(t, os.Chtimes(path, mtime, mtime))
		after := statOpen(t, path)
		require.Equal(t, before.Size(), after.Size())
		require.True(t, after.ModTime().Equal(before.ModTime()), "the writer set the modification time back")
		if Of(after).After(was) {
			return
		}
		require.True(t, time.Now().Before(deadline), "the change time never moved past %s", was)
		time.Sleep(time.Millisecond)
	}
}

// TestOf_AStatWithoutAChangeTime: a stat that carries no change time gives
// the zero time. On Windows that is os.File.Stat's, which is why Stat
// reads the handle's (#2418); elsewhere one with no system stat.
func TestOf_AStatWithoutAChangeTime(t *testing.T) {
	assert.True(t, Of(noStat{}).IsZero())

	path := filepath.Join(t.TempDir(), "f.dat")
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test 2418"), 0o600))
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	require.NoError(t, err)
	assert.Equal(t, runtime.GOOS == "windows", Of(info).IsZero(),
		"os.File.Stat gives a change time but on Windows")
}

// noStat is a stat with no system stat behind it.
type noStat struct{ fs.FileInfo }

func (noStat) Sys() any { return nil }

// TestFromFiletime pins the conversion of a Windows FILETIME, a count of
// 100-nanosecond intervals since 1601.
func TestFromFiletime(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   int64
		want time.Time
	}{
		{"none kept", 0, time.Time{}},
		{"the Unix epoch", filetimeEpochOffset, time.Unix(0, 0)},
		{"100 ns after it", filetimeEpochOffset + 1, time.Unix(0, 100)},
		{"a date", filetimeEpochOffset + time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC).UnixNano()/100,
			time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fromFiletime(tc.in)
			assert.True(t, tc.want.Equal(got), "got %v, want %v", got, tc.want)
			assert.Equal(t, tc.want.IsZero(), got.IsZero())
		})
	}
}
