package manifest

import (
	"strconv"
	"strings"
	"testing"
)

// benchChain1982 is a chain of 100 versions, newest first, under root: the
// first stores 100,000 files in chunks, and each later one 200 of them again.
func benchChain1982(root string) []*Manifest {
	sep := "/"
	if strings.Contains(root, `\`) {
		sep = `\`
	}
	const versions, files, changed = 100, 100000, 200
	chain := make([]*Manifest, versions)
	for v := range versions {
		id := "u" + strconv.Itoa(v+1)
		m := &Manifest{UploadID: id, DatasetID: "u1", VersionOrdinal: v + 1, SourcePath: root}
		if v > 0 {
			m.PreviousManifestID = "u" + strconv.Itoa(v)
		}
		n, first := files, 0
		if v > 0 {
			n, first = changed, v*changed
		}
		key := "uploads/" + id + "/shard-0/chunk-0.tar.zst"
		m.Chunks = []ChunkEntry{{S3Key: key}}
		m.Files = make([]FileEntry, n)
		for j := range n {
			m.Files[j] = FileEntry{Path: root + sep + "d" + strconv.Itoa((first+j)%files/1000) + sep +
				"f" + strconv.Itoa((first+j)%files), S3Key: key, Size: 1, ArchiveOffset: int64(512 * (j + 1)), ObjectETag: "e", Mode: new(uint32(0o644))}
		}
		chain[versions-1-v] = m
	}
	return chain
}

// BenchmarkMergeChain_1982 measures MergeChain over 100 versions of a
// 100,000-file root, about 120,000 entries (#1982 review round 2, L2), under
// a POSIX root and a drive root, whose versions fold.
func BenchmarkMergeChain_1982(b *testing.B) {
	for _, c := range []struct{ name, root string }{{"posix", "/data/src"}, {"drive", `C:\Data\src`}} {
		chain := benchChain1982(c.root)
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				MergeChain(chain)
			}
		})
	}
}
