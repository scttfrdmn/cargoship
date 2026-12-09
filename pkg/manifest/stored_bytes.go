package manifest

// StoredChunkSize returns the size of chunk c's object as its manifest entry
// records it (CompressedSize), when that is the bytes its writer wrote, else 0,
// not known: recordedChunkSize, and, for a chunk with a frame index, only when
// its frames, which tile the object (#436), sum to it (#2094 review). A partial
// manifest edited to record a framed chunk at a byte priced it at one, on a
// resume, which without --skip-existing doesn't look at the object. A forgery
// consistent with its frames prices what it says; reconcile is the check for
// that, as it measures what S3 lists (`budget reconcile --apply`). So is it
// for a chunk with a checksum and no frame index, as one stored uncompressed
// or with --frame-size 0 is: nothing in its entry checks its recorded size,
// which is trusted as it is (#2094 review, a residual).
func StoredChunkSize(c *ChunkEntry, manifestVersion string) int64 {
	n := recordedChunkSize(c, manifestVersion)
	if n == 0 || len(c.Frames) == 0 {
		return n
	}
	var framed int64
	for _, f := range c.Frames {
		framed += f.CompressedSize
	}
	if framed != n {
		return 0
	}
	return n
}

// recordedChunkSize returns c's CompressedSize when its writer recorded the
// bytes it wrote, else 0. It is only when the writer's format, WriterVersion of
// manifestVersion, is 2.1 or later, since before #445 CompressedSize held the
// uncompressed estimate, and the size was counted from the bytes written,
// which a whole-object checksum or a frame index proves; without either, the
// writer fell back to the estimate (#971). A restore trusts it
// (trustedChunkSize), which refuses an object shorter than it.
func recordedChunkSize(c *ChunkEntry, manifestVersion string) int64 {
	if !manifestAtLeast(c.WriterVersion(manifestVersion), 2, 1) {
		return 0
	}
	if c.Checksum == "" && len(c.Frames) == 0 {
		return 0
	}
	return c.CompressedSize
}

// UploadStoredBytes returns what S3 stores of m's upload's data, which its
// storage is billed on (#1702): each chunk's object, at the size
// StoredChunkSize knows, and each direct object at its file's size
// (DirectObjects). When any chunk's size isn't known it returns 0, not known
// (#2094 review): its files' bytes would be an estimate, and the budget
// records an upload's storage on its raw bytes when what S3 stores isn't
// known, which reconcile measures, rather than as measured, whose excess
// over the listing reconcile books deleted.
func UploadStoredBytes(m *Manifest) int64 {
	if m == nil {
		return 0
	}
	if m.IsDirectUpload() {
		_, bytes := m.DirectObjects()
		return bytes
	}
	var total int64
	for i := range m.Chunks {
		n := StoredChunkSize(&m.Chunks[i], m.Version)
		if n <= 0 {
			return 0
		}
		total += n
	}
	return total
}
