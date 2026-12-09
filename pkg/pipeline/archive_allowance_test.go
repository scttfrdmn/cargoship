package pipeline

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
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
// allowance: counted at the most, and summed over the file as
// ArchiveMembersOf counts it (#2097 review, L4).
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
				summed := ArchiveMembersOf("", []manifest.FileInfo{{Path: strings.Repeat("x", name-1), Size: size}})
				require.Equal(t, name, summed.LongestName)
				assert.LessOrEqual(t, got, size+summed.Allowance(size), "summed: a %d-byte name, %d bytes, every field PAX's: %v",
					name, size, worst)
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

// TestArchiveMembers_Allowance pins the allowance's arithmetic (#1970): per
// file at the most where the files aren't known, summed over each where they
// are (#2097 review, L4), and zstd's term from the frame size (L2).
func TestArchiveMembers_Allowance(t *testing.T) {
	const perFile = 512 + 1024 + 511 + 1024 + 64 // a header, a PAX header of one records block, padding, end blocks, a frame
	tenKiB := ArchiveMembersOf("/s", []manifest.FileInfo{{Path: "a", Size: 10 << 10}})
	twoNames := ArchiveMembersOf("/s", []manifest.FileInfo{{Path: "a", Size: 512},
		{Path: strings.Repeat("d", 597), Size: 1024}}) // names of 4 and 600 bytes
	for name, tc := range map[string]struct {
		m     ArchiveMembers
		bytes int64
		want  int64
	}{
		"no files":               {m: ArchiveMembers{}, bytes: 1 << 30, want: 0},
		"no files, negative":     {m: ArchiveMembers{Files: -1, LongestName: 10}, bytes: 10, want: 0},
		"one file, a short name": {m: ArchiveMembers{Files: 1, LongestName: 20}, want: perFile + 3},
		"a name of 256 bytes, one records block": {m: ArchiveMembers{Files: 1, LongestName: 256},
			want: perFile + 3},
		"a name of 257 bytes, two": {m: ArchiveMembers{Files: 1, LongestName: 257},
			want: perFile + 512 + 3},
		// 16,431 frames of 64 KiB and 32,863 blocks.
		"1,000 files of 1 GiB": {m: ArchiveMembers{Files: 1000, LongestName: 60}, bytes: 1 << 30,
			want: 1000*perFile + 16431*22 + 32863*3},
		"negative bytes count none": {m: ArchiveMembers{Files: 1, LongestName: 20}, bytes: -5,
			want: perFile + 3},
		// The review's figure: 2,624 bytes, not 3,135.
		"summed: a 10 KiB file, its padding exact": {m: tenKiB, bytes: 10 << 10, want: 2624 + 3},
		"summed: each file's records for its own name": {m: twoNames, bytes: 1536,
			want: 2*(512+512+1024+64) + 512 + 1024 + 3},
		// 65,731 frames and 65,748 blocks: frames of 16 bytes, as a resume
		// of a state from before v0.50.0 cut them until #2100 (#1627).
		"frames of 16 bytes": {m: ArchiveMembers{Files: 1, LongestName: 20, FrameSize: 16}, bytes: 1 << 20,
			want: perFile + 65731*22 + 65748*3},
		// 64 frames of 16 MiB, 16,449 blocks of 64 KiB (#2097 re-review, Low).
		"the default frames": {m: ArchiveMembers{Files: 1, LongestName: 20, FrameSize: DefaultFrameSize}, bytes: 1 << 30,
			want: perFile + 64*22 + 16449*3},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.m.Allowance(tc.bytes))
		})
	}
}

// TestZstdOverhead_BoundsRealFrames pins #2097 review, L2, against zstd as
// the archiver runs it: random data, which zstd can't compress, cut into
// frames of each size, from the smallest a state before v0.50.0 can record
// to the default, is at most its bytes and zstdOverhead, beside its last
// frame (zstdLastFrame). It assumed frames of 64 KiB, and frames of 16 bytes
// store about twice their bytes.
//
// #2097 re-review, Low: at every encoder level the archiver uses, built as
// NewEncoderPool builds them, with NumCPU concurrency. It ran SpeedDefault
// alone, which cuts 128 KiB blocks; SpeedFastest, which levels 1 and 2 use,
// cuts 64 KiB ones, twice the block headers, and zstdBlock counted 128 KiB.
func TestZstdOverhead_BoundsRealFrames(t *testing.T) {
	data := make([]byte, 8<<20)
	_, err := rand.Read(data)
	require.NoError(t, err)
	for _, level := range []zstd.EncoderLevel{zstd.SpeedFastest, zstd.SpeedDefault, zstd.SpeedBetterCompression,
		zstd.SpeedBestCompression} {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(level), zstd.WithEncoderConcurrency(runtime.NumCPU()))
		require.NoError(t, err)
		for _, frame := range []int64{16, 1 << 10, 64 << 10, 1 << 20, DefaultFrameSize} {
			in := data
			if frame < 64<<10 {
				in = data[:256<<10] // as many frames as the larger sizes cut, and quicker
			}
			var out countingSink
			for off := int64(0); off < int64(len(in)); off += frame {
				end := off + frame // the package's own min is of ints
				if end > int64(len(in)) {
					end = int64(len(in))
				}
				var buf bytes.Buffer
				enc.Reset(&buf)
				_, err := enc.Write(in[off:end])
				require.NoError(t, err)
				require.NoError(t, enc.Close())
				out.n += int64(buf.Len())
			}
			total := int64(len(in))
			assert.LessOrEqual(t, out.n, total+zstdOverhead(total, frame)+zstdLastFrame, "%s, frames of %d bytes", level, frame)
		}
	}
}

// TestArchiveMembersOf: a member is named after the file's path under the
// root the scan walked, so the longest name is the root's and the longest
// relative path's, with the separator. Each file's padding and PAX records
// are summed (#2097 review, L4).
func TestArchiveMembersOf(t *testing.T) {
	files := []manifest.FileInfo{{Path: "a.txt", Size: 1}, {Path: "sub/dir/longest-name.txt", Size: 512},
		{Path: strings.Repeat("b", 300), Size: 513}}
	assert.Equal(t, ArchiveMembers{Files: 3, LongestName: len("/data/src") + 1 + 300, Summed: true,
		Padding: 511 + 0 + 511, PAXRecords: 512 + 512 + 1024}, ArchiveMembersOf("/data/src", files))
	assert.Equal(t, ArchiveMembers{}, ArchiveMembersOf("/data/src", nil))
}
