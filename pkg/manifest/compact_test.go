package manifest

import "testing"

// TestChunksWithUntrustedSize: after a merge, the chunks an old (pre-2.1)
// root wrote are reported, the new delta's are not, and a single current
// manifest reports none (#971).
func TestChunksWithUntrustedSize(t *testing.T) {
	root := &Manifest{UploadID: "u1", Version: "2.0",
		Files:  []FileEntry{fileEntry("a", "uploads/u1/chunk-0", 1)},
		Chunks: []ChunkEntry{{S3Key: "uploads/u1/chunk-0", CompressedSize: 12 << 20}}}
	delta := &Manifest{UploadID: "u2", Version: ManifestVersion, PreviousManifestID: "u1",
		Files:  []FileEntry{fileEntry("b", "uploads/u2/chunk-0", 2)},
		Chunks: []ChunkEntry{{S3Key: "uploads/u2/chunk-0", CompressedSize: 100}}}

	merged := MergeChain([]*Manifest{delta, root})
	got := ChunksWithUntrustedSize(merged)
	if len(got) != 1 || merged.Chunks[got[0]].S3Key != "uploads/u1/chunk-0" {
		t.Errorf("ChunksWithUntrustedSize = %v, want only the root's chunk", got)
	}
	if got := ChunksWithUntrustedSize(delta); len(got) != 0 {
		t.Errorf("a current manifest's own chunks are trusted, got %v", got)
	}
	if got := ChunksWithUntrustedSize(root); len(got) != 1 {
		t.Errorf("a pre-2.1 manifest's own chunks are untrusted, got %v", got)
	}
}
