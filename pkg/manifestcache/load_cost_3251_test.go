package manifestcache

import (
	"strconv"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// BenchmarkLoad_1MFiles_3251 is Load of an entry whose manifest lists 1M
// files, each at its key under the upload's root (#3251 review, findings 3
// and 4): the cost of the decode a cached view is read through.
func BenchmarkLoad_1MFiles_3251(b *testing.B) {
	k := testKey()
	const id = "20261201-3251000000000001"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, DatasetID: id, VersionOrdinal: 1,
		CreatedAt: time.Unix(1_800_000_000, 0).UTC(), Bucket: k.Bucket, Region: "us-west-2", Prefix: k.Prefix,
		SourcePath: k.SourcePath, Files: make([]manifest.FileEntry, 1_000_000)}
	for i := range m.Files {
		p := "dir" + strconv.Itoa(i%1000) + "/file" + strconv.Itoa(i) + ".txt"
		m.Files[i] = manifest.FileEntry{Path: k.SourcePath + "/" + p, Size: 1000,
			S3Key:    manifest.UploadKey(k.Prefix, id, "files/"+p),
			Checksum: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	}
	m.TotalFiles = int64(len(m.Files))
	s, err := NewStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	if err := s.Save(k, m, "bench"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		if _, err := s.Load(k, time.Hour); err != nil {
			b.Fatal(err)
		}
	}
}
