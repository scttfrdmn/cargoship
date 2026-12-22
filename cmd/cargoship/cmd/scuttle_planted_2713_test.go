package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRootedNamedBy_Evidence pins the #2713 review at function level.
// Another upload's manifest stored in a rooted root shows an object there
// another's only by evidence one who may store objects but not list or read
// them can't give: the size the listing shows, where its entry records one,
// the ETag, where a direct file's records one, and a checksum its bytes
// match. A key alone shows nothing, since an upload names its objects
// predictably. An object its entry records no checksum of is read for none,
// and is unproven, as is one that can't be read.
func TestRootedNamedBy_Evidence(t *testing.T) {
	const (
		root    = "/p/uploads/V/"
		chunk   = root + "shard-0/chunk-0.tar.zst"
		direct  = root + "files/a.txt"
		etag    = "\"0123456789abcdef0123456789abcdef\""
		another = "\"fedcba9876543210fedcba9876543210\""
	)
	data := []byte("cargoship-test 2713 evidence")
	sum, otherSum := sha256Hex2713(data), sha256Hex2713([]byte("cargoship-test 2713 other"))
	size := int64(len(data))
	chunkAt := func(c manifest.ChunkEntry) *manifest.Manifest {
		c.S3Key = "uploads/A/shard-0/chunk-0.tar.zst"
		return &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: "b", Prefix: "/p",
			ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256, Chunks: []manifest.ChunkEntry{c}}
	}
	fileAt := func(f manifest.FileEntry) *manifest.Manifest {
		f.Path, f.S3Key = "/src/a.txt", "/p/uploads/A/files/a.txt"
		return &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: "b", Prefix: "/p",
			ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256, Files: []manifest.FileEntry{f}}
	}
	for _, tc := range []struct {
		name   string
		m      *manifest.Manifest
		key    string
		listed rootedListed
		body   bool // whether a GET of key answers data
		want   rootedProof
		why    string
		read   bool // whether key is read
	}{
		{name: "a chunk at its size and checksum", m: chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: sum}), key: chunk,
			listed: rootedListed{size: size}, body: true, want: rootedProven, read: true},
		{name: "a chunk at another size", m: chunkAt(manifest.ChunkEntry{CompressedSize: size + 1, Checksum: sum}), key: chunk,
			listed: rootedListed{size: size}, body: true, want: rootedStray},
		{name: "a chunk at another checksum", m: chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: otherSum}), key: chunk,
			listed: rootedListed{size: size}, body: true, want: rootedStray, read: true},
		{name: "a chunk recording no checksum", m: chunkAt(manifest.ChunkEntry{CompressedSize: size}), key: chunk,
			listed: rootedListed{size: size}, body: true, want: rootedUnproven, why: "records no checksum of it"},
		{name: "a chunk under an algorithm that can't be recomputed",
			m: func() *manifest.Manifest {
				m := chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: sum})
				m.ChecksumAlgorithm = "md5"
				return m
			}(), key: chunk, listed: rootedListed{size: size}, body: true, want: rootedUnproven, why: "records no checksum of it"},
		{name: "a chunk that can't be read", m: chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: sum}), key: chunk,
			listed: rootedListed{size: size}, want: rootedUnproven, why: "it can't be read to compare with the checksum recorded",
			read: true},
		{name: "a chunk that changed since it was listed", m: chunkAt(manifest.ChunkEntry{Checksum: sum}), key: chunk,
			listed: rootedListed{size: size - 1}, body: true, want: rootedUnproven, why: "it changed since it was listed", read: true},
		{name: "a file at its size, ETag and checksum", m: fileAt(manifest.FileEntry{Size: size, Checksum: sum, ObjectETag: etag}),
			key: direct, listed: rootedListed{size: size, etag: etag}, body: true, want: rootedProven, read: true},
		{name: "a file at another ETag", m: fileAt(manifest.FileEntry{Size: size, Checksum: sum, ObjectETag: etag}),
			key: direct, listed: rootedListed{size: size, etag: another}, body: true, want: rootedStray},
		{name: "a file recording an ETag the listing shows none of",
			m: fileAt(manifest.FileEntry{Size: size, Checksum: sum, ObjectETag: etag}), key: direct,
			listed: rootedListed{size: size}, body: true, want: rootedStray},
		{name: "a file at its size and checksum, recording no ETag", m: fileAt(manifest.FileEntry{Size: size, Checksum: sum}),
			key: direct, listed: rootedListed{size: size, etag: etag}, body: true, want: rootedProven, read: true},
		{name: "a file at another size", m: fileAt(manifest.FileEntry{Size: size + 1, Checksum: sum}), key: direct,
			listed: rootedListed{size: size}, body: true, want: rootedStray},
		{name: "a file at another checksum", m: fileAt(manifest.FileEntry{Size: size, Checksum: otherSum}), key: direct,
			listed: rootedListed{size: size}, body: true, want: rootedStray, read: true},
		{name: "a file recording no checksum", m: fileAt(manifest.FileEntry{Size: size}), key: direct,
			listed: rootedListed{size: size}, body: true, want: rootedUnproven, why: "records no checksum of it"},
		{name: "a chunked file, judged by its chunk",
			m: func() *manifest.Manifest {
				m := chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: sum})
				m.Files = []manifest.FileEntry{{Path: "/src/a.txt", S3Key: m.Chunks[0].S3Key, Size: 1}}
				return m
			}(), key: chunk, listed: rootedListed{size: size}, body: true, want: rootedProven, read: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{bodies: map[string]map[string][]byte{"b": {}}}
			if tc.body {
				f.bodies["b"][tc.key] = data
			}
			verdicts := map[string]rootedVerdict{}
			rootedNamedBy(context.Background(), f, "b", tc.m, root, map[string]rootedListed{tc.key: tc.listed}, verdicts)
			v, ok := verdicts[tc.key]
			assert.True(t, ok, "the manifest names %s", tc.key)
			assert.Equal(t, tc.want, v.proof)
			assert.Contains(t, v.why, tc.why)
			if tc.want == rootedUnproven {
				assert.Equal(t, "A", v.by, "the upload whose manifest names it, as it records itself")
			}
			assert.Equal(t, tc.read, len(f.got) > 0, "read: %v", f.got)
		})
	}

	// An object another entry, or another such manifest, proves keeps that
	// verdict, and isn't read again.
	f := &fakeBuckets{bodies: map[string]map[string][]byte{"b": {chunk: data}}}
	verdicts := map[string]rootedVerdict{}
	listed := map[string]rootedListed{chunk: {size: size}}
	rootedNamedBy(context.Background(), f, "b", chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: sum}), root, listed,
		verdicts)
	rootedNamedBy(context.Background(), f, "b", chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: otherSum}), root,
		listed, verdicts)
	assert.Equal(t, rootedProven, verdicts[chunk].proof)
	assert.Len(t, f.got, 1)
}
