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
	// 8 GiB or more, an mtime before 1970.
	paxOtherRecords = 256
	// zstdLastFrame bounds a chunk's last zstd frame's header, checksum and
	// block header.
	zstdLastFrame = 64
	// zstdDivisor: zstd stores a block it can't compress as it is, with a
	// 3-byte header for each 128 KiB, and a frame adds at most 18 bytes, one
	// at least every 64 KiB (the smallest --frame-size): under one byte in
	// 2,048.
	zstdDivisor = 2048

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
}

// ArchiveMembersOf is the ArchiveMembers of files, a scan of root whose paths
// are relative to it (manifest.ScanLocalFiles).
func ArchiveMembersOf(root string, files []manifest.FileInfo) ArchiveMembers {
	m := ArchiveMembers{Files: int64(len(files))}
	base := len(filepath.ToSlash(root)) + 1
	for _, f := range files {
		m.LongestName = max(m.LongestName, base+len(f.Path))
	}
	return m
}

// Allowance bounds what a chunked upload of m's files, bytes in all, stores
// beyond those bytes (#1970), so that the budget gate, which prices the
// upload before it is archived, errs high. For each file: its tar header; a
// PAX extended header, counted for every file, since the gate can't see the
// owner ids and names that need one, with its records' blocks for the
// longest name; its data's padding to tar's blocks; and a chunk's end blocks
// and last zstd frame, as a chunk holds at least one file. And zstd's
// headers on data it can't compress, a byte in zstdDivisor. It gives no
// credit for compression, which isn't known until the upload runs. 0 for
// no files.
func (m ArchiveMembers) Allowance(bytes int64) int64 {
	if m.Files <= 0 {
		return 0
	}
	name := int64(max(m.LongestName, 0)) // the package's own max, of ints
	pax := tarBlock + (name+paxOtherRecords+tarBlock-1)/tarBlock*tarBlock
	perFile := tarBlock + pax + tarBlock - 1 + 2*tarBlock + zstdLastFrame
	archived := m.Files * perFile
	if bytes < 0 {
		bytes = 0
	}
	return archived + (bytes+archived)/zstdDivisor + 1
}
