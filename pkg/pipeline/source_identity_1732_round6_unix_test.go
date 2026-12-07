//go:build unix

package pipeline

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// mounts1732 is a run's smbMounts, reading mountinfo instead of
// /proc/self/mountinfo, and warning to warn.
func mounts1732(mountinfo string, warn io.Writer) *smbMounts {
	m := newSMBMounts()
	m.mountinfo = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(mountinfo)), nil }
	m.warn = warn
	return m
}

// TestSMBMounts_EachRunReadsTheMountsAgain pins the #1732 security review's
// round 6, item 1. Whether an SMB mount numbers its inodes from the server's
// file IDs was cached by device number for the life of the process. cifs
// mounts get anonymous device numbers, which the kernel hands to the next
// mount once one is unmounted, and `ghostship run` runs every cycle in one
// process. So after a remount between cycles the cache answered from the old
// mount: a serverino inode was dropped without a word (no rename check until
// a restart), or made-up inode numbers were kept (a false mismatch on every
// cycle). The answer is kept for one run now: the scan and the read only need
// to agree within it.
func TestSMBMounts_EachRunReadsTheMountsAgain(t *testing.T) {
	const cifs = 0xFF534D42
	dev := unix.Mkdev(0, 300)
	for _, tc := range []struct {
		name          string
		first, second string // each run's mount of 0:300
		want1, want2  string
	}{
		{"serverino, then remounted noserverino",
			"36 22 0:300 / /mnt/nas rw - cifs //nas/share rw,vers=3.1.1,serverino\n",
			"37 22 0:300 / /mnt/nas rw - cifs //nas/share rw,vers=3.1.1,noserverino\n",
			fmt.Sprintf("%d:12", dev), fmt.Sprintf("%d:-", dev)},
		{"noserverino, then remounted serverino",
			"36 22 0:300 / /mnt/nas rw - cifs //nas/share rw,vers=3.1.1,noserverino\n",
			"37 22 0:300 / /mnt/nas rw - cifs //nas/share rw,vers=3.1.1,serverino\n",
			fmt.Sprintf("%d:-", dev), fmt.Sprintf("%d:12", dev)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var warn bytes.Buffer // #1732 review round 7: a readable mountinfo says nothing
			first := mounts1732(tc.first, &warn)
			assert.Equal(t, tc.want1, first.sourceIdentity(dev, 12, cifs, ""), "the first run")
			second := mounts1732(tc.second, &warn)
			assert.Equal(t, tc.want2, second.sourceIdentity(dev, 12, cifs, ""), "a later run reads the mounts again")
			assert.Empty(t, warn.String())
		})
	}
}

// TestSMBMounts_KeepsAServerinoMountsInodeNumber pins round 6's nit 2, the
// silent direction: an SMB mount that numbers inodes from the server's file
// IDs keeps the inode number in the identity, so a rename over the scanned
// file is still seen. The device's minor number is above 255, which a wrong
// major:minor split of the device number misses. Round 7: so is an smb3
// mount's, the type mount.smb3 gives it.
func TestSMBMounts_KeepsAServerinoMountsInodeNumber(t *testing.T) {
	var warn bytes.Buffer
	m := mounts1732("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n"+
		"36 22 0:300 / /mnt/nas rw,relatime shared:7 - cifs //nas/share rw,vers=3.1.1,serverino,mapposix\n"+
		"37 22 0:301 / /mnt/smb3 rw,relatime shared:8 - smb3 //nas/other rw,vers=3.1.1,serverino\n", &warn)
	for _, dev := range []uint64{unix.Mkdev(0, 300), unix.Mkdev(0, 301)} {
		for _, fs := range []int64{0xFF534D42, 0xFE534D42, 0x517B} {
			assert.Equal(t, fmt.Sprintf("%d:12", dev), m.sourceIdentity(dev, 12, fs, "@5.000000006"),
				"device %d, f_type %#x", dev, fs)
			assert.NotEqual(t, m.sourceIdentity(dev, 12, fs, ""), m.sourceIdentity(dev, 99, fs, ""),
				"another inode number is another file on device %d, f_type %#x", dev, fs)
		}
	}
	assert.Empty(t, warn.String(), "a readable mountinfo says nothing")
}

// TestSMBMounts_SaysWhenMountinfoCantBeRead pins round 6's nit 3: an SMB
// mount whose mountinfo couldn't be read was taken to make its inode numbers
// up without a word, which leaves only its device in the identity. It is said
// once per device in a run, naming the device.
func TestSMBMounts_SaysWhenMountinfoCantBeRead(t *testing.T) {
	const cifs = 0xFF534D42
	var warn bytes.Buffer
	m := newSMBMounts()
	m.mountinfo = func() (io.ReadCloser, error) { return nil, errors.New("cargoship-test 1732: permission denied") }
	m.warn = &warn
	a, b := unix.Mkdev(0, 300), unix.Mkdev(0, 301)
	assert.Equal(t, fmt.Sprintf("%d:-", a), m.sourceIdentity(a, 12, cifs, ""))
	assert.Equal(t, fmt.Sprintf("%d:-", a), m.sourceIdentity(a, 13, cifs, ""))
	assert.Equal(t, fmt.Sprintf("%d:-", b), m.sourceIdentity(b, 12, cifs, ""))
	said := warn.String()
	assert.Equal(t, 1, strings.Count(said, "device 0:300"), "once for a device in a run: %s", said)
	assert.Equal(t, 1, strings.Count(said, "device 0:301"), "and once for another: %s", said)
	assert.Contains(t, said, "cargoship-test 1732: permission denied")
	assert.Contains(t, said, "weaker")

	// A file system that isn't SMB reads no mountinfo.
	quiet := newSMBMounts()
	quiet.mountinfo = func() (io.ReadCloser, error) {
		t.Error("mountinfo read for an ext4 file")
		return nil, errors.New("cargoship-test 1732: unused")
	}
	assert.Equal(t, fmt.Sprintf("%d:12", a), quiet.sourceIdentity(a, 12, 0xEF53, ""))
}

// TestIdentityError_QuotesItsTroubleshootingRow pins round 6's nit 4: the
// refusal of a file whose identity changed sends the reader to the
// troubleshooting guide by a text the page has, which it didn't.
func TestIdentityError_QuotesItsTroubleshootingRow(t *testing.T) {
	src := t.TempDir()
	write1732(t, filepath.Join(src, "pub", "x.txt"), "cargoship-test 1732 public\n")
	file := scan1732(t, src, nil)["pub/x.txt"]
	require.NotEmpty(t, scannedID(file))
	require.NoError(t, os.Rename(filepath.Join(src, "pub", "x.txt"), filepath.Join(src, "pub", "x.old")))
	write1732(t, filepath.Join(src, "pub", "x.txt"), "cargoship-test 1732 renamed in\n")

	_, said := archive1711(t, src, file)
	m := regexp.MustCompile(`see (?:the troubleshooting row )?"([^"]+)" at https://cargoship\.app/reference/troubleshooting`).
		FindStringSubmatch(said)
	require.Len(t, m, 2, "the refusal points at the troubleshooting guide: %s", said)
	page, err := os.ReadFile(filepath.Join("..", "..", "docs", "reference", "troubleshooting.md"))
	require.NoError(t, err)
	assert.Contains(t, string(page), m[1], "the text it quotes is on the page")
}
