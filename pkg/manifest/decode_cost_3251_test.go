package manifest

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"
)

// decodeCostManifest3251 is a manifest of n files as a direct upload of
// them records it, each at its key under the upload's root, and one chunk
// in 100, for the cost of a decode (#3251 review, findings 3 and 4).
func decodeCostManifest3251(n int) *Manifest {
	const prefix, id = "bench/data", "20261201-3251000000000001"
	m := &Manifest{Version: ManifestVersion, UploadID: id, CreatedAt: time.Unix(1_800_000_000, 0).UTC(),
		Bucket: "bench-bucket", Region: "us-west-2", Prefix: prefix, ShardCount: 10, TotalFiles: int64(n),
		TotalBytes: int64(n) * 1000, Files: make([]FileEntry, n), Chunks: make([]ChunkEntry, n/100)}
	for i := range m.Files {
		p := "dir" + strconv.Itoa(i%1000) + "/file" + strconv.Itoa(i) + ".txt"
		m.Files[i] = FileEntry{Path: "/src/" + p, Size: 1000, S3Key: UploadKey(prefix, id, "files/"+p),
			Checksum: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	}
	for i := range m.Chunks {
		m.Chunks[i] = ChunkEntry{ID: i, ShardID: i % 10, FileCount: 100, UncompressedSize: 100000,
			S3Key:    UploadKey(prefix, id, "shard-"+strconv.Itoa(i%10)+"/chunk-"+strconv.Itoa(i)+".tar.zst"),
			Checksum: "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"}
	}
	m.TotalChunks = len(m.Chunks)
	return m
}

// BenchmarkFromJSON_1MFiles_3251 is FromJSON of a manifest of 1M files.
func BenchmarkFromJSON_1MFiles_3251(b *testing.B) {
	data, err := decodeCostManifest3251(1_000_000).ToCompactJSON()
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for b.Loop() {
		if _, err := FromJSON(data); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkUnmarshalHolder_1MFiles_3251 is json.Unmarshal of a manifest of
// 1M files into a struct that holds one, as a caller outside this package
// decodes one.
func BenchmarkUnmarshalHolder_1MFiles_3251(b *testing.B) {
	m, err := decodeCostManifest3251(1_000_000).ToCompactJSON()
	if err != nil {
		b.Fatal(err)
	}
	data := append(append([]byte(`{"m":`), m...), '}')
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for b.Loop() {
		var holder struct {
			M Manifest `json:"m"`
		}
		if err := json.Unmarshal(data, &holder); err != nil {
			b.Fatal(err)
		}
	}
}
