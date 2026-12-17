//go:build linux

package pipeline

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// onSMB1732 makes the files under src read as on a serverino cifs mount for
// the rest of the test (#1732 review round 7): fstatfs gives cifs's f_type,
// and the mount table lists src's device as that mount. It returns the count
// of the mount table's opens.
func onSMB1732(t *testing.T, src string) *atomic.Int32 {
	t.Helper()
	var st unix.Stat_t
	require.NoError(t, unix.Stat(src, &st))
	dev := uint64(st.Dev) //nolint:unconvert // a uint32 on some architectures
	table := fmt.Sprintf("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n36 22 %d:%d / /mnt/nas rw - cifs //nas/share rw,serverino\n",
		unix.Major(dev), unix.Minor(dev))
	opens := &atomic.Int32{}
	realOpen, realFstatfs := openMountInfo, fstatfs
	t.Cleanup(func() { openMountInfo, fstatfs = realOpen, realFstatfs })
	openMountInfo = func() (io.ReadCloser, error) {
		opens.Add(1)
		return io.NopCloser(strings.NewReader(table)), nil
	}
	fstatfs = func(fd int, buf *unix.Statfs_t) error {
		if err := realFstatfs(fd, buf); err != nil {
			return err
		}
		setFSType(&buf.Type, cifsSuperMagic)
		return nil
	}
	return opens
}

// setFSType sets a statfs f_type to magic. The field is an int32, uint32 or
// int64 by architecture, and cifs's magic, above 2^31, isn't a constant an
// int32 can hold (#2500), so it's converted at run time, as the kernel
// stores it: negative in an int32.
func setFSType[T ~int32 | ~uint32 | ~int64](p *T, magic uint32) { *p = T(magic) }

// writeFiles1732 writes n files named name%d.dat under dir, of size bytes.
func writeFiles1732(t *testing.T, dir string, n, size int) {
	t.Helper()
	for i := range n {
		body := []byte(strings.Repeat(fmt.Sprintf("cargoship-test 1732 round 7 %d\n", i), size/30+1)[:size])
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("name%d.dat", i)), body, 0o600))
	}
}

// TestScannerStage_WithoutMountsReadsEachSMBMountOnce pins the #1732 security
// review's round 7, item 1: `cargoship estimate` builds its scanner outside a
// run, with no smbMounts, so on a Linux SMB source every identity the scan
// took read and parsed /proc/self/mountinfo again (21 µs a stat; 241 µs on a
// node with a 1000-line mount table), and a mount table that couldn't be
// read was said once for each file. Each stage's constructor makes a run's
// record now, so the table is read once for the device.
func TestScannerStage_WithoutMountsReadsEachSMBMountOnce(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(src, "sub"), 0o750))
	writeFiles1732(t, src, 5, 64)
	writeFiles1732(t, filepath.Join(src, "sub"), 5, 64)
	opens := onSMB1732(t, src)

	jobs := make(chan *Job, 64)
	scanner, err := NewScannerStage(&ScannerConfig{RootPath: src, Workers: 2}, jobs, nil) // as estimate builds it
	require.NoError(t, err)
	require.NoError(t, scanner.Start(context.Background()))
	files := 0
	for job := range jobs {
		files += len(job.Chunk.Files)
	}
	require.NoError(t, scanner.Stop())
	require.NoError(t, scanner.Error())
	require.Equal(t, 10, files)
	assert.Equal(t, int32(1), opens.Load(), "the mount table is read once for the device")
}
