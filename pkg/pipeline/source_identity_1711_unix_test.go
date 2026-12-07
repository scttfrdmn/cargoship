//go:build unix

package pipeline

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// mkfifo1711 makes a FIFO at path.
func mkfifo1711(path string) error { return unix.Mkfifo(path, 0o600) }

// TestOpenContainedSourceFile_WaitsForALeaseBreak pins the #1711 security
// review's third item. The file is opened O_NONBLOCK, so a FIFO swapped in
// can't block the open, and on Linux that open of a file another process
// holds a lease on (an SMB or NFS server) fails with EWOULDBLOCK at once
// rather than waiting while the lease is broken. It is retried until the
// lease is given up, and refused, naming the lease, after the kernel's
// lease-break time.
func TestOpenContainedSourceFile_WaitsForALeaseBreak(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "leased.txt")
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test 1711 leased\n"), 0o600))
	real, wait := openat, leaseBreakWait
	t.Cleanup(func() { openat, leaseBreakWait = real, wait })
	leased := func(refusals *int) func(int, string, int, uint32) (int, error) {
		return func(d int, name string, flags int, mode uint32) (int, error) {
			if name == "leased.txt" && flags&unix.O_NONBLOCK != 0 && *refusals != 0 {
				*refusals--
				return -1, unix.EWOULDBLOCK
			}
			return real(d, name, flags, mode)
		}
	}

	refusals := 3
	openat = leased(&refusals)
	f, err := openContainedSourceFile(context.Background(), dir, path, "", nil)
	require.NoError(t, err, "the open is retried until the lease is given up")
	_ = f.Close()
	assert.Zero(t, refusals)

	leaseBreakWait, refusals = 50*time.Millisecond, -1 // never given up
	openat = leased(&refusals)
	_, err = openContainedSourceFile(context.Background(), dir, path, "", nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "holds a lease on leased.txt")
	assert.ErrorIs(t, err, unix.EWOULDBLOCK)
}

// TestContainedSampleEstimator_OpensOnlyRegularFilesBelowTheRoot pins the
// #1711 review for the shard estimate's samples: chunking's estimator opened
// each by name, following a link swapped in after the estimate's walk and
// blocking on a FIFO.
func TestContainedSampleEstimator_OpensOnlyRegularFilesBelowTheRoot(t *testing.T) {
	src, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.dat"), []byte(secretContent1711), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret.dat"), filepath.Join(src, "linked.dat")))
	require.NoError(t, mkfifo1711(filepath.Join(src, "fifo.bin")))
	require.NoError(t, os.WriteFile(filepath.Join(src, "plain.txt"), bytes.Repeat([]byte("cargoship-test 1711\n"), 200), 0o600))

	e, err := newContainedSampleEstimator(src)
	require.NoError(t, err)
	_, err = e.EstimateCompressionRatio(filepath.Join(src, "linked.dat"))
	assert.ErrorContains(t, err, "symlink", "a link isn't followed")

	done := make(chan error, 1)
	go func() {
		_, err := e.EstimateCompressionRatio(filepath.Join(src, "fifo.bin"))
		done <- err
	}()
	select {
	case err := <-done:
		assert.ErrorContains(t, err, "not a regular file")
	case <-time.After(5 * time.Second):
		t.Fatal("the estimate blocked opening a FIFO")
	}

	ratio, err := e.EstimateCompressionRatio(filepath.Join(src, "plain.txt"))
	require.NoError(t, err)
	assert.Less(t, ratio, 0.5, "a repetitive sample compresses")
}
