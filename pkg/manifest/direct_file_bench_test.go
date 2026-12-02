package manifest

import (
	"fmt"
	"testing"
	"time"
)

// directBenchEntries returns n scanned entries, as a direct upload's scan
// records them before any is stored.
func directBenchEntries(n int) []FileEntry {
	entries := make([]FileEntry, n)
	scanned := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range entries {
		entries[i] = FileEntry{Path: fmt.Sprintf("/src/dir-%03d/file-%06d.dat", i%500, i), Size: 4096, ModTime: scanned}
	}
	return entries
}

// BenchmarkDirectFileRecording measures what a direct upload costs the
// manifest builder: for each stored file, the uploader records its key and
// checksum (RecordDirectFile), its MD5 (SetFileContentHash) and its mode
// (SetFileMode). Each call used to scan every entry for the path, so a
// --force-direct-upload of n files did O(n²) work under the builder's lock
// (#1342). ns/file should stay flat as n grows.
func BenchmarkDirectFileRecording(b *testing.B) {
	for _, n := range []int{1_000, 5_000, 20_000} {
		entries := directBenchEntries(n)
		b.Run(fmt.Sprintf("files=%d", n), func(b *testing.B) {
			sent := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				builder, err := NewBuilder("u", "/src", "b", "p", "r")
				if err != nil {
					b.Fatal(err)
				}
				builder.AddFileBatch(entries)
				b.StartTimer()
				for i := range entries {
					p := entries[i].Path
					builder.RecordDirectFile(p, 0, "p/uploads/u/files"+p, "sha", 4096, sent)
					builder.SetFileContentHash(p, "md5")
					builder.SetFileMode(p, 0o640)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/file")
		})
	}
}
