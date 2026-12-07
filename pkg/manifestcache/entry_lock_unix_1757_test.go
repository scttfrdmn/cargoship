//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package manifestcache

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// holdEntryLock takes the lock k's entry writes take, as a second agent
// sharing the cache directory would hold it, and returns its release.
func holdEntryLock(t *testing.T, s *Store, k Key) func() {
	t.Helper()
	lock, err := lockRecord(filepath.Join(s.dir, strings.TrimSuffix(k.filename(), ".json")+".entry.lock"))
	require.NoError(t, err)
	return func() { require.NoError(t, unlockRecord(lock)) }
}

// requireWaits runs write, which must not return while the entry's lock is
// held, and must succeed once release lets it go.
func requireWaits(t *testing.T, release func(), write func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- write() }()
	select {
	case err := <-done:
		release()
		t.Fatalf("the write returned (%v) while another holder had the entry's lock", err)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	require.NoError(t, <-done)
}

// TestSave_WaitsForTheEntryLock pins #1757's round-1 review, N7: Save reads
// the entry it replaces (its Chain) and writes the new one, so two agents
// sharing the cache directory lose one's write unless it holds the entry's
// lock across both, as UpdateLastScan holds the LastScan's.
func TestSave_WaitsForTheEntryLock(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	require.NoError(t, s.Save(k, version("v1", ""), "test")) // creates the dir
	release := holdEntryLock(t, s, k)
	requireWaits(t, release, func() error { return s.Save(k, version("v2", "v1"), "test") })
}

// TestRefresh_WaitsForTheEntryLock: Refresh reads the entry, checks it still
// describes the version its caller listed, and writes it, so a Save by a
// second agent between the two would be written over, and the entry would
// describe the older version again. It holds the entry's lock across both
// (#1757 round 1, N7).
func TestRefresh_WaitsForTheEntryLock(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	require.NoError(t, s.Save(k, version("v1", ""), "test"))
	release := holdEntryLock(t, s, k)
	requireWaits(t, release, func() error { return s.Refresh(k, "v1", []string{"v1"}, nil) })
}
