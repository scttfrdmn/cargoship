//go:build unix

package pipeline

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// serverinoMountinfo1732 is a mount table with a serverino cifs mount of each
// of devs.
func serverinoMountinfo1732(devs ...uint64) string {
	var b strings.Builder
	for i, dev := range devs {
		fmt.Fprintf(&b, "%d 22 %d:%d / /mnt/nas%d rw - cifs //nas/share%d rw,vers=3.1.1,serverino\n",
			40+i, unix.Major(dev), unix.Minor(dev), i, i)
	}
	return b.String()
}

// TestSMBMounts_ConcurrentLookups pins the lock of the #1732 security review's
// round 6, which round 7 found unpinned: the scan's and the archiver's
// workers look devices up at once, on one run's smbMounts. Without the lock
// the race detector sees the map written and read together (`go test
// -race`).
func TestSMBMounts_ConcurrentLookups(t *testing.T) {
	const cifs = 0xFF534D42
	var devs []uint64
	for i := range 5 {
		devs = append(devs, unix.Mkdev(0, uint32(300+i)))
	}
	var warn bytes.Buffer
	m := mounts1732(serverinoMountinfo1732(devs...), &warn)
	var wg sync.WaitGroup
	got := make([][]string, 16)
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				dev := devs[(g+i)%len(devs)]
				got[g] = append(got[g], m.sourceIdentity(dev, uint64(i), cifs, ""))
			}
		}()
	}
	wg.Wait()
	for g := range 16 {
		require.Len(t, got[g], 200)
		for i, id := range got[g] {
			assert.Equal(t, fmt.Sprintf("%d:%d", devs[(g+i)%len(devs)], i), id, "goroutine %d, call %d", g, i)
		}
	}
	assert.Empty(t, warn.String())
}

// TestSMBMounts_NilLooksTheDeviceUp pins the nil-receiver guard (#1732
// review round 7): a nil *smbMounts, which no stage has since each
// constructor makes one, looks the device up instead of panicking.
func TestSMBMounts_NilLooksTheDeviceUp(t *testing.T) {
	dev := unix.Mkdev(0, 300)
	real := openMountInfo
	t.Cleanup(func() { openMountInfo = real })
	openMountInfo = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(serverinoMountinfo1732(dev))), nil
	}
	assert.Equal(t, fmt.Sprintf("%d:12", dev), (*smbMounts)(nil).sourceIdentity(dev, 12, 0xFF534D42, ""))
}

// TestCIFSServerInodes_ALineOverTheLimit pins what round 7 found unpinned: a
// mount table with a line longer than the 1 MiB the scanner holds can't be
// read past it, and that is an error, which serverInodes says, not a mount
// table without the device.
func TestCIFSServerInodes_ALineOverTheLimit(t *testing.T) {
	dev := unix.Mkdev(0, 300)
	long := "30 22 0:299 / /mnt/" + strings.Repeat("x", 1<<20) + " rw - ext4 /dev/sdb rw\n"
	table := long + serverinoMountinfo1732(dev)

	found, err := cifsServerInodes(strings.NewReader(table), "0:300")
	require.ErrorIs(t, err, bufio.ErrTooLong)
	assert.False(t, found)

	var warn bytes.Buffer
	m := mounts1732(table, &warn)
	assert.Equal(t, fmt.Sprintf("%d:-", dev), m.sourceIdentity(dev, 12, 0xFF534D42, ""))
	assert.Contains(t, warn.String(), "the mount table can't be read ("+bufio.ErrTooLong.Error()+")")
	assert.Contains(t, warn.String(), "device 0:300")
}
