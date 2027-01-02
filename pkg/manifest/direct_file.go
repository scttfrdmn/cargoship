package manifest

import (
	"os"
	"runtime"
	"time"
)

// DirectFileRecord is what a direct upload stored for one file: its object,
// and what was sent to it.
type DirectFileRecord struct {
	ShardID int
	S3Key   string
	// Checksum is the SHA-256 of the bytes sent, and ContentHash their MD5,
	// for DVC (#987). Each is "" when checksums are off, which leaves the
	// entry's as it was.
	Checksum, ContentHash string
	// Size and ModTime are the size and modification time of the bytes sent.
	// A file that changed after the scan is stored as it is at upload time, so
	// its entry must say so: restore checks a direct object's length against
	// the recorded size, and sync compares the recorded modification time
	// (#1015). The upload's byte total follows the size.
	Size    int64
	ModTime time.Time
	// Mode is the file's Unix mode bits (UnixModeBits). A direct object has no
	// tar header to carry them, so without them a restore had no mode to apply
	// and gave every file 0644 (#1241).
	Mode uint32
	// ETag is the ETag S3 returned for the PUT (FileEntry.ObjectETag, #2700),
	// or "" when it returned none.
	ETag string
}

// RecordDirect records r, the object a direct upload stored for the file at
// path, holding the builder's lock once for all of it (#1628). The uploader
// recorded the key and checksum, then the MD5, then the mode, in three calls
// each under the lock. A partial-manifest snapshot (SnapshotJSON) taken
// between them listed the file as stored with no mode or MD5. A resume keeps
// a stored file's entry as the partial manifest records it, so restore then
// wrote the file 0644 whatever its mode had been. Those three calls are gone,
// so nothing can record a direct file in parts again. Thread-safe.
func (b *Builder) RecordDirect(path string, r DirectFileRecord) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.fileByPath(path)
	if f == nil {
		return
	}
	f.S3Key, f.ShardID, f.ChunkID = r.S3Key, r.ShardID, 0 // direct mode: no chunking
	if r.Checksum != "" {
		f.Checksum = r.Checksum
	}
	if r.ContentHash != "" {
		f.ContentHash = r.ContentHash
	}
	if f.Size != r.Size {
		b.manifest.TotalBytes += r.Size - f.Size
		f.Size = r.Size
	}
	f.ModTime = r.ModTime
	mode := r.Mode
	f.Mode = &mode
	// #2700: the object's, as this PUT stored it. #3170: the direct uploader
	// refuses a PUT S3 gives none for, and FromJSON a file that records none.
	f.ObjectETag = r.ETag
}

// RecordedMode returns the Unix mode bits e records and whether it records
// any. A recorded 0 is a file that was mode 0000 (#1342), not a missing mode.
func (e *FileEntry) RecordedMode() (mode uint32, ok bool) {
	if e.Mode == nil {
		return 0, false
	}
	return *e.Mode, true
}

// UnixModeBits converts fm to the Unix mode bits a tar header records for it
// (archive/tar's FileInfoHeader): the permission bits, plus 0o4000 for setuid,
// 0o2000 for setgid and 0o1000 for sticky. FileEntry.Mode holds this form, and
// the archiver writes it into each tar header.
//
// #1439: Windows has no Unix permission bits; Go reports 0666 for a writable
// file there and 0444 for a read-only one. Recorded as is, a file uploaded from
// Windows restored on Unix world-writable. On Windows the group and other write
// bits are dropped, so a writable file records 0644 and a read-only one 0444.
func UnixModeBits(fm os.FileMode) uint32 {
	return unixModeBits(fm, runtime.GOOS)
}

// unixModeBits is UnixModeBits for a file stat'ed on goos.
func unixModeBits(fm os.FileMode, goos string) uint32 {
	bits := uint32(fm.Perm())
	if goos == "windows" {
		bits &^= 0o022
	}
	if fm&os.ModeSetuid != 0 {
		bits |= 0o4000
	}
	if fm&os.ModeSetgid != 0 {
		bits |= 0o2000
	}
	if fm&os.ModeSticky != 0 {
		bits |= 0o1000
	}
	return bits
}

// DirectStorageLabel names the direct layout in command output (#1310).
const DirectStorageLabel = "direct (one object per file)"

// IsDirectUpload reports whether m stores each file as its own S3 object
// (direct mode, #166) rather than packing files into chunks: it records files
// and no chunks. A manifest that records no files is not direct; an upload of
// an empty directory packs chunks. A chain merged from direct versions is
// direct too.
func (m *Manifest) IsDirectUpload() bool {
	return m != nil && len(m.Chunks) == 0 && m.TotalChunks == 0 && len(m.Files) > 0
}

// DirectObjects returns how many objects a direct upload stores and their
// total size: one object per distinct file key, holding the file as it is, not
// compressed (#1310). Both are zero for a chunked upload.
func (m *Manifest) DirectObjects() (objects int, bytes int64) {
	if !m.IsDirectUpload() {
		return 0, 0
	}
	seen := make(map[string]bool, len(m.Files))
	for i := range m.Files {
		f := &m.Files[i]
		if f.S3Key == "" || seen[f.S3Key] {
			continue
		}
		seen[f.S3Key] = true
		objects++
		bytes += f.Size
	}
	return objects, bytes
}
