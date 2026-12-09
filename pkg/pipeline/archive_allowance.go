package pipeline

import (
	"path/filepath"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// What a chunk stores beyond its files' bytes, as the archiver writes it: a
// tar stream of one member per file (the pipeline refuses file splitting),
// compressed by zstd in frames (#1970).
const (
	// tarBlock is tar's block: a header is one, a member's data is padded to
	// a whole number of them, and an archive ends with two zero blocks.
	tarBlock = 512
	// paxOtherRecords bounds the records of a PAX extended header other than
	// its path: the uid and gid ustar can't hold (over 2,097,151, as SSSD's
	// AD ID mapping gives), a user or group name over 32 bytes, a size of
	// 8 GiB or more, an mtime before 1970. #2097 review, L1: it can be
	// exceeded, by user and group names of about 80 bytes or more beside a
	// 256-byte path, which push the records into another block. A chunk of
	// two or more files still fits, as each file is counted a chunk's end
	// blocks and last frame, 1,088 bytes, which a chunk has once. A chunk of
	// one file doesn't: it can store up to about 446 bytes more than it is
	// charged. That is a large file's chunk, or a lone small file's in a
	// chunked upload. The zstd term's slack, about 7 to 15 bytes a frame,
	// covers it only past about 30 frames, about 0.5 GiB at 16 MiB frames,
	// and only at levels 3 and above; never at levels 1 and 2, nor for a
	// plain-tar chunk (#2097 re-review). Raising it would charge every file
	// another block, 512 bytes, to cover at most 446 for a chunk of one.
	paxOtherRecords = 256
	// zstdLastFrame bounds a chunk's last zstd frame's header, checksum and
	// block header.
	zstdLastFrame = 64
	// zstdFrame bounds what a zstd frame adds beyond its blocks: its magic
	// number (4 bytes), its header (at most 14) and its checksum (4).
	zstdFrame = 22
	// zstdBlock is the smallest whole block the archiver's encoders cut:
	// klauspost's SpeedFastest, which levels 1 and 2 use, cuts 64 KiB
	// blocks, and the other levels 128 KiB ones. zstd stores a block it
	// can't compress as it is, after a zstdBlockHeader of its own, and a
	// frame holds at least one block, so the most block headers are its
	// bytes over the smallest block. #2097 re-review, Low: 128 KiB, zstd's
	// largest block, counted half SpeedFastest's, and a 128 MiB file at
	// level 1 in 16 MiB frames stored 877 bytes more than it was charged.
	zstdBlock       = 64 << 10
	zstdBlockHeader = 3
	// zstdSmallestFrame is the smallest frame size ArchiveMembers assumes
	// where none is given: the smallest --frame-size but 0 (#1627), 64 KiB.
	zstdSmallestFrame = 64 << 10

	// UnknownMemberName is the longest member name ArchiveMembers assumes
	// where the names aren't known: Linux's PATH_MAX, the longest path a
	// walk can open.
	UnknownMemberName = 4096
)

// ArchiveMembers is what the budget gate knows of the files a chunked upload
// archives, for its Allowance (#1970): how many there are, and the longest
// member name the archiver gives them, in bytes. A member is named after the
// file's path as the scan walks the source, its absolute path.
type ArchiveMembers struct {
	Files       int64
	LongestName int
	// Summed is set where each file is known (ArchiveMembersOf), and then
	// Padding is the sum of each file's data's padding to tar's blocks, and
	// PAXRecords the sum of the blocks of each file's PAX records for its own
	// name (#2097 review, L4). Without them each file is counted at the most:
	// 511 bytes of padding, and the records' blocks for the longest name.
	Summed     bool
	Padding    int64
	PAXRecords int64
	// FrameSize is the size of the zstd frames the upload cuts its chunks
	// into, PipelineConfig.FrameSize: the smaller, the more frames, each with
	// its own header (#2097 review, L2). A resume runs at the size its state
	// recorded, or at DefaultFrameSize for one below MinFrameSize, which a
	// state from before v0.50.0 can record (#1627, #2100). 0 or less is no
	// frames, or a size not given, either of which is bounded as frames of
	// zstdSmallestFrame.
	FrameSize int64
}

// ArchiveMembersOf is the ArchiveMembers of files, a scan of root whose paths
// are relative to it (manifest.ScanLocalFiles), summed over each file.
func ArchiveMembersOf(root string, files []manifest.FileInfo) ArchiveMembers {
	if len(files) == 0 {
		return ArchiveMembers{}
	}
	m := ArchiveMembers{Files: int64(len(files)), Summed: true}
	base := len(filepath.ToSlash(root)) + 1
	for _, f := range files {
		name := base + len(f.Path)
		m.LongestName = max(m.LongestName, name)
		m.PAXRecords += paxRecords(name)
		m.Padding += tarPadding(f.Size)
	}
	return m
}

// paxRecords is the size of the blocks of a PAX extended header's records
// for a member named by name bytes, with the others it can hold
// (paxOtherRecords).
func paxRecords(name int) int64 {
	return (int64(max(name, 0)) + paxOtherRecords + tarBlock - 1) / tarBlock * tarBlock // the package's own max, of ints
}

// tarPadding is what tar pads a member's data of size bytes with, to a whole
// number of blocks.
func tarPadding(size int64) int64 {
	if size < 0 {
		size = 0
	}
	return (tarBlock - size%tarBlock) % tarBlock
}

// Allowance bounds what a chunked upload of m's files, bytes in all, stores
// beyond those bytes (#1970), so that the budget gate, which prices the
// upload before it is archived, errs high. For each file: its tar header; a
// PAX extended header, counted for every file, since the gate can't see the
// owner ids and names that need one, with its records' blocks for its name;
// its data's padding to tar's blocks; and a chunk's end blocks and last zstd
// frame, as a chunk holds at least one file. And zstd's headers on data it
// can't compress (zstdOverhead). It gives no credit for compression, which
// isn't known until the upload runs. 0 for no files.
func (m ArchiveMembers) Allowance(bytes int64) int64 {
	if m.Files <= 0 {
		return 0
	}
	records, padding := m.PAXRecords, m.Padding
	if !m.Summed {
		records, padding = m.Files*paxRecords(m.LongestName), m.Files*(tarBlock-1)
	}
	archived := m.Files*(tarBlock+tarBlock+2*tarBlock+zstdLastFrame) + records + padding
	if bytes < 0 {
		bytes = 0
	}
	return archived + zstdOverhead(bytes+archived, m.FrameSize)
}

// zstdOverhead bounds what zstd adds to total bytes of tar it compresses in
// frames of frameSize (ArchiveMembers.FrameSize), storing each block it can't
// compress as it is: each frame's header and checksum, and each block's
// header, a frame having at least one block. A frame is cut once it holds
// frameSize bytes, so a chunk has at most total/frameSize frames besides its
// last, which zstdLastFrame counts.
func zstdOverhead(total, frameSize int64) int64 {
	if frameSize <= 0 {
		frameSize = zstdSmallestFrame
	}
	frames := total / frameSize
	blocks := total/zstdBlock + 1 + frames
	return frames*zstdFrame + blocks*zstdBlockHeader
}
