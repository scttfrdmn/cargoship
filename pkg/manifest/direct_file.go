package manifest

import (
	"os"
	"time"
)

// RecordDirectFile records where a direct-upload file was stored and what was
// sent: its S3 key and shard, the SHA-256 of the bytes sent (empty when
// checksums are off), and the size and modification time of those bytes. A
// file that changed after the scan is stored as it is at upload time, so its
// entry must say so: restore checks a direct object's length against the
// recorded size, and sync compares the recorded modification time (#1015).
func (b *Builder) RecordDirectFile(path string, shardID int, s3Key, checksum string, size int64, modTime time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.manifest.Files {
		f := &b.manifest.Files[i]
		if f.Path != path {
			continue
		}
		f.S3Key, f.ShardID, f.ChunkID = s3Key, shardID, 0 // direct mode: no chunking
		if checksum != "" {
			f.Checksum = checksum
		}
		if f.Size != size {
			b.manifest.TotalBytes += size - f.Size
			f.Size = size
		}
		f.ModTime = modTime
		return
	}
}

// SetFileMode records the Unix mode bits of a direct-upload file at path
// (#1241). A direct object has no tar header, so without this a restore had no
// mode to apply and gave every file 0644. Thread-safe.
func (b *Builder) SetFileMode(path string, mode uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.manifest.Files {
		if f := &b.manifest.Files[i]; f.Path == path {
			f.Mode = mode
			return
		}
	}
}

// UnixModeBits converts fm to the Unix mode bits a tar header records for it
// (archive/tar's FileInfoHeader): the permission bits, plus 0o4000 for setuid,
// 0o2000 for setgid and 0o1000 for sticky. FileEntry.Mode holds this form.
func UnixModeBits(fm os.FileMode) uint32 {
	bits := uint32(fm.Perm())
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
