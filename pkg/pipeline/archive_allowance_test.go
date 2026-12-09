package pipeline

import (
	"archive/tar"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// countingSink counts the bytes written to it.
type countingSink struct{ n int64 }

func (c *countingSink) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

// tarBytes is what archive/tar writes for one member, h, with size bytes of
// data, and the archive's end: what a one-file chunk holds before zstd.
func tarBytes(t *testing.T, h *tar.Header, size int64) int64 {
	t.Helper()
	c := &countingSink{}
	tw := tar.NewWriter(c)
	h.Size = size
	require.NoError(t, tw.WriteHeader(h))
	_, err := tw.Write(make([]byte, size))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	return c.n
}

// TestArchiveMembers_AllowanceBoundsTheTarOverhead pins #1970's per-file
// bound against archive/tar, as the archiver writes a member: for a name of
// each length, and with every field ustar can't hold, so a PAX header records
// them all (a uid and gid over 2,097,151, 64-byte user and group names, an
// mtime before 1970, a file of 8 GiB or more, shown here by its header
// alone), a one-file chunk's tar is at most the file's bytes and its
// allowance.
func TestArchiveMembers_AllowanceBoundsTheTarOverhead(t *testing.T) {
	for _, name := range []int{2, 100, 155, 256, 257, 300, 511, 1024, 4096} {
		for _, size := range []int64{0, 1, 511, 512, 513, 100 << 10} {
			for _, worst := range []bool{false, true} {
				h := &tar.Header{Typeflag: tar.TypeReg, Name: "/" + strings.Repeat("x", name-1), Mode: 0o644,
					ModTime: time.Now(), Uid: 1000, Gid: 1000, Uname: "user", Gname: "staff"}
				if worst {
					h.Uid, h.Gid = 1234500001, 1234500513
					h.Uname, h.Gname = strings.Repeat("u", 64), strings.Repeat("g", 64)
					h.ModTime = time.Date(1960, 1, 1, 0, 0, 0, 0, time.UTC)
				}
				got := tarBytes(t, h, size)
				m := ArchiveMembers{Files: 1, LongestName: name}
				assert.LessOrEqual(t, got, size+m.Allowance(size), "a %d-byte name, %d bytes, every field PAX's: %v", name, size, worst)
			}
		}
	}
	// A file of 8 GiB or more needs a size record too: its header alone.
	c := &countingSink{}
	tw := tar.NewWriter(c)
	require.NoError(t, tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "/" + strings.Repeat("x", 299), Size: 9 << 30,
		Mode: 0o644, ModTime: time.Date(1960, 1, 1, 0, 0, 0, 0, time.UTC), Uid: 1234500001, Gid: 1234500513,
		Uname: strings.Repeat("u", 64), Gname: strings.Repeat("g", 64)}))
	assert.LessOrEqual(t, c.n+tarBlock-1+2*tarBlock, ArchiveMembers{Files: 1, LongestName: 300}.Allowance(0),
		"the header of a file of 8 GiB with every other field PAX's, its padding and the end blocks")
}

// TestArchiveMembers_Allowance pins the allowance's arithmetic (#1970).
func TestArchiveMembers_Allowance(t *testing.T) {
	const perFile = 512 + 1024 + 511 + 1024 + 64 // a header, a PAX header of one records block, padding, end blocks, a frame
	for name, tc := range map[string]struct {
		m     ArchiveMembers
		bytes int64
		want  int64
	}{
		"no files":               {m: ArchiveMembers{}, bytes: 1 << 30, want: 0},
		"no files, negative":     {m: ArchiveMembers{Files: -1, LongestName: 10}, bytes: 10, want: 0},
		"one file, a short name": {m: ArchiveMembers{Files: 1, LongestName: 20}, want: perFile + perFile/2048 + 1},
		"a name of 256 bytes, one records block": {m: ArchiveMembers{Files: 1, LongestName: 256},
			want: perFile + perFile/2048 + 1},
		"a name of 257 bytes, two": {m: ArchiveMembers{Files: 1, LongestName: 257},
			want: perFile + 512 + (perFile+512)/2048 + 1},
		"1,000 files of 1 GiB": {m: ArchiveMembers{Files: 1000, LongestName: 60}, bytes: 1 << 30,
			want: 1000*perFile + (1<<30+1000*perFile)/2048 + 1},
		"negative bytes count none": {m: ArchiveMembers{Files: 1, LongestName: 20}, bytes: -5,
			want: perFile + perFile/2048 + 1},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.m.Allowance(tc.bytes))
		})
	}
}

// TestArchiveMembersOf: a member is named after the file's path under the
// root the scan walked, so the longest name is the root's and the longest
// relative path's, with the separator.
func TestArchiveMembersOf(t *testing.T) {
	files := []manifest.FileInfo{{Path: "a.txt", Size: 1}, {Path: "sub/dir/longest-name.txt", Size: 2}, {Path: "b", Size: 3}}
	assert.Equal(t, ArchiveMembers{Files: 3, LongestName: len("/data/src") + 1 + len("sub/dir/longest-name.txt")},
		ArchiveMembersOf("/data/src", files))
	assert.Equal(t, ArchiveMembers{}, ArchiveMembersOf("/data/src", nil))
}
