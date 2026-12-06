//go:build unix

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestScan_ReadsEachIdentityInTheDirectoryTheWalkIsIn pins the first item of
// the #1732 security review's round 3. filepath.Walk lists a directory, calls
// back for it, and then lstats each file in it by its path. So a directory on
// that path swapped for a link to one outside the tree in between had the
// scan record the identity of the outside file. The link was then removed and
// the outside directory renamed in, and the open's identity check passed: the
// reviewer's run read "SECRET" under b/key. Each identity is read now in the
// directory the scan holds open, which was opened relative to the one above
// it without following a link.
func TestScan_ReadsEachIdentityInTheDirectoryTheWalkIsIn(t *testing.T) {
	for _, tc := range []struct {
		name string
		rel  string // the scanned file
		at   string // the path whose callback swaps
		// tree makes the source and outside trees, swap changes them during
		// the scan, and settle after it.
		tree, swap, settle func(t *testing.T, src, outside string)
	}{
		{
			name: "the file's directory, after the walk listed it", rel: "b/key", at: "b",
			tree: func(t *testing.T, src, outside string) {
				write1732(t, filepath.Join(src, "b", "key"), "cargoship-test 1732 public\n")
				write1732(t, filepath.Join(outside, "secret", "key"), secretContent1711)
			},
			swap: func(t *testing.T, src, outside string) {
				require.NoError(t, os.Rename(filepath.Join(src, "b"), filepath.Join(src, "b.real")))
				require.NoError(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(src, "b")))
			},
			settle: func(t *testing.T, src, outside string) {
				require.NoError(t, os.Remove(filepath.Join(src, "b")))
				require.NoError(t, os.Rename(filepath.Join(outside, "secret"), filepath.Join(src, "b")))
			},
		},
		{
			// Comparing each directory's identity with the one Walk's lstat
			// gave it wouldn't catch this: Walk lstats a/b through the link.
			name: "a directory above it, before the walk lstats the one below", rel: "a/b/key", at: "a/a0",
			tree: func(t *testing.T, src, outside string) {
				write1732(t, filepath.Join(src, "a", "a0"), "cargoship-test 1732 first\n")
				write1732(t, filepath.Join(src, "a", "b", "key"), "cargoship-test 1732 public\n")
				write1732(t, filepath.Join(outside, "b", "key"), secretContent1711)
			},
			swap: func(t *testing.T, src, outside string) {
				require.NoError(t, os.Rename(filepath.Join(src, "a"), filepath.Join(src, "a.real")))
				require.NoError(t, os.Symlink(outside, filepath.Join(src, "a")))
			},
			settle: func(t *testing.T, src, outside string) {
				require.NoError(t, os.Remove(filepath.Join(src, "a")))
				require.NoError(t, os.Rename(filepath.Join(src, "a.real"), filepath.Join(src, "a")))
				require.NoError(t, os.Rename(filepath.Join(src, "a", "b"), filepath.Join(src, "a", "b.real")))
				require.NoError(t, os.Rename(filepath.Join(outside, "b"), filepath.Join(src, "a", "b")))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, outside := t.TempDir(), t.TempDir()
			tc.tree(t, src, outside)
			swapped := false
			found := scan1732(t, src, func(path string) {
				if !swapped && path == filepath.Join(src, filepath.FromSlash(tc.at)) {
					swapped = true
					tc.swap(t, src, outside)
				}
			})
			require.True(t, swapped, "the walk visits %s", tc.at)
			file, ok := found[tc.rel]
			require.True(t, ok, "the scan finds %s", tc.rel)

			tc.settle(t, src, outside) // after the scan, before the archiver opens it

			archived, said := archive1711(t, src, file)
			assert.NotContains(t, archived, secretContent1711, "a file from outside the tree must not be archived")
			assert.Contains(t, said, "its identity (device and inode) changed since the scan", "the swap must be reported")
		})
	}
}

// write1732 writes content to path, making its directories.
func write1732(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// TestArchiverStage_AnInterruptDoesntWaitOutLeases pins the second item of
// round 3. An open of a file another process holds a lease on was retried for
// up to the lease-break time (45 s) with time.Sleep, whatever the context
// said. An extensionless file waited twice, in the compression probe and in
// the read, and the probe loop ran before Process looked at the context. So
// each leased file held up an interrupt by up to 90 s, past systemd's stop
// timeout. The wait ends with the context now, the probe doesn't wait, and
// Process checks the context before it probes.
func TestArchiverStage_AnInterruptDoesntWaitOutLeases(t *testing.T) {
	src := t.TempDir()
	var files []chunking.File
	for i := 0; i < 3; i++ {
		// Extensionless, so the compression probe opens it too.
		path := filepath.Join(src, fmt.Sprintf("leased%d", i))
		write1732(t, path, "cargoship-test 1732 leased\n")
		files = append(files, chunking.File{Path: path, Size: int64(len("cargoship-test 1732 leased\n"))})
	}
	real, wait := openat, leaseBreakWait
	t.Cleanup(func() { openat, leaseBreakWait = real, wait })
	leaseBreakWait = 2 * time.Second // the kernel's is 45 s
	openat = func(d int, name string, flags int, mode uint32) (int, error) {
		if strings.HasPrefix(name, "leased") && flags&unix.O_NONBLOCK != 0 {
			return -1, unix.EWOULDBLOCK // never given up
		}
		return real(d, name, flags, mode)
	}

	for _, tc := range []struct {
		name   string
		cancel time.Duration // after Process starts; 0 cancels before
	}{
		{"cancelled before the chunk is processed", 0},
		{"cancelled while the chunk's files are read", 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, CompressionType: "zstd", SourcePath: src},
				make(chan *Job, 1), make(chan *Job, 1))
			require.NoError(t, err)
			defer func() { _ = stage.Stop() }()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel == 0 {
				cancel()
			} else {
				time.AfterFunc(tc.cancel, cancel)
			}
			job := &Job{Chunk: chunking.Chunk{TotalSize: 3 * files[0].Size, FileCount: len(files), Files: files}}
			start := time.Now()
			err = stage.Process(ctx, job)
			if err == nil && job.Archive != nil {
				_, err = io.Copy(io.Discard, job.Archive)
				_ = job.Archive.Close()
			}
			elapsed := time.Since(start)

			assert.Less(t, elapsed, time.Second, "an interrupt must not wait for the leases to be broken")
			assert.True(t, errors.Is(err, context.Canceled), "the chunk fails with the interrupt: %v", err)
		})
	}
}

// TestScan_TheIdentityCarriesTheBirthTime pins the fourth item of round 3.
// An identity was the device and inode number, and a file system reuses a
// freed inode number for another file. It carries the file's birth time, too,
// where the file system records one that nothing changes: statx's btime on
// Linux (round 4 dropped macOS's and FreeBSD's st_birthtime, which a call can
// move back).
func TestScan_TheIdentityCarriesTheBirthTime(t *testing.T) {
	src := t.TempDir()
	write1732(t, filepath.Join(src, "x.txt"), "cargoship-test 1732 born\n")
	if !birthTimeRecorded1732(t, filepath.Join(src, "x.txt")) {
		t.Skip("the file system records no birth time")
	}
	file := scan1732(t, src, nil)["x.txt"]
	require.NotEmpty(t, scannedID(file))
	assert.Contains(t, scannedID(file), "@", "the identity carries the birth time: %s", scannedID(file))

	archived, said := archive1711(t, src, file)
	assert.Empty(t, said, "the open reads the same identity")
	assert.Equal(t, "cargoship-test 1732 born\n", archived)
}
