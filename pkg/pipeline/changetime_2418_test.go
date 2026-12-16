package pipeline

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/changetime"
	"github.com/scttfrdmn/cargoship/internal/testutil"
)

// changeTimeAt is the status change time of the file at path, read as the
// checks read it, from an open file (changetime.Stat): on Windows from its
// handle, as os.Stat gives none there (#2418). It is the zero time where
// the volume keeps none. It fails no test, so a re-reader's goroutine can
// call it.
func changeTimeAt(path string) (time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := changetime.Stat(f)
	if err != nil {
		return time.Time{}, err
	}
	return changetime.Of(info), nil
}

// openedChangeTime is changeTimeAt, failing the test on an error.
func openedChangeTime(t *testing.T, path string) time.Time {
	t.Helper()
	c, err := changeTimeAt(path)
	require.NoError(t, err)
	return c
}

// requireChangeTime skips the test where the volume path is on keeps no
// status change time (FAT, exFAT: #2418), where a same-size rewrite in
// place whose writer sets the modification time back can't be seen. It
// skips from the test's goroutine: call it before the run starts.
//
// #2424 review: it skipped whenever the reader gave no change time, so a
// reader broken on NTFS showed as skips, which Cross-Platform Smoke doesn't
// print. A volume that keeps one (NTFS, ReFS, every Unix file system) and
// gave none fails the test.
func requireChangeTime(t *testing.T, path string) {
	t.Helper()
	if !openedChangeTime(t, path).IsZero() {
		return
	}
	keeps, fileSystem, err := testutil.VolumeKeepsChangeTime(path)
	require.NoError(t, err)
	if keeps {
		t.Fatalf("%s is on a volume that keeps a status change time (%q), and changetime.Stat gave none: the "+
			"reader is broken (#2418)", path, fileSystem)
	}
	t.Skipf("this volume (%s) keeps no status change time", fileSystem)
}
