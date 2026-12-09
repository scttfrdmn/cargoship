package manifest

// StoredChunkSize returns the size of chunk c's object as its manifest entry
// records it (CompressedSize), when that is the bytes its writer wrote, else 0,
// not known. It is only when the writer's format, WriterVersion of
// manifestVersion, is 2.1 or later, since before #445 CompressedSize held the
// uncompressed estimate, and the size was counted from the bytes written,
// which a whole-object checksum or a frame index proves; without either, the
// writer fell back to the estimate (#971).
func StoredChunkSize(c *ChunkEntry, manifestVersion string) int64 {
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
// StoredChunkSize knows, or else at the bytes of the files stored in it,
// each part at its length and no duplicate, which errs high for compressible
// data; and each direct object at its file's size (DirectObjects).
func UploadStoredBytes(m *Manifest) int64 {
	if m == nil {
		return 0
	}
	if m.IsDirectUpload() {
		_, bytes := m.DirectObjects()
		return bytes
	}
	files := make(map[string]int64, len(m.Chunks))
	for i := range m.Files {
		f := &m.Files[i]
		if f.IsDuplicate {
			continue
		}
		n := f.Size
		if f.Length > 0 {
			n = f.Length
		}
		files[f.S3Key] += n
	}
	var total int64
	for i := range m.Chunks {
		c := &m.Chunks[i]
		if n := StoredChunkSize(c, m.Version); n > 0 {
			total += n
			continue
		}
		total += files[c.S3Key]
	}
	return total
}
