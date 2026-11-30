package manifest

// ChunksWithUntrustedSize returns the indexes of m's chunks whose
// CompressedSize their writer didn't record as the object's size: chunks
// written by a manifest before format 2.1 (ChunkEntry.WriterVersion), when the
// field held the pre-#445 uncompressed estimate (#971). A merged chain carries
// the newest manifest's Version and keeps each chunk's writer version in memory
// only, so a manifest written from it (prune's compaction) records those
// estimates under a version restore trusts, and restore then rejects the
// object as truncated. Such a writer must record the real sizes instead.
func ChunksWithUntrustedSize(m *Manifest) []int {
	var out []int
	for i := range m.Chunks {
		if !manifestAtLeast(m.Chunks[i].WriterVersion(m.Version), 2, 1) {
			out = append(out, i)
		}
	}
	return out
}
