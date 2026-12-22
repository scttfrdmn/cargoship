package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRootedNamedBy_Evidence pins the #2713 review at function level.
// Another upload's manifest stored in a rooted root shows an object there
// another's only by evidence one who may only store objects there can't
// give: the size the listing shows, the size its writer recorded it wrote
// for a chunk (manifest.StoredChunkSize), and the ETag, where a direct
// file's entry records one. A key alone shows nothing, since an upload names
// its objects predictably. Round 2: no object is read, so a checksum shows
// nothing either way. Round 4: anyone who may list, HEAD or GET the objects,
// or who knows their sizes, can give the evidence, leaving the ETag out.
func TestRootedNamedBy_Evidence(t *testing.T) {
	const (
		root    = "/p/uploads/V/"
		chunk   = root + "shard-0/chunk-0.tar.zst"
		direct  = root + "files/a.txt"
		etag    = "\"0123456789abcdef0123456789abcdef\""
		another = "\"fedcba9876543210fedcba9876543210\""
	)
	sum, otherSum := sha256Hex2713([]byte("cargoship-test 2713 evidence")), sha256Hex2713([]byte("cargoship-test 2713 other"))
	const size = 28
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
	frames := []manifest.FrameEntry{{CompressedSize: size - 8}, {CompressedOffset: size - 8, CompressedSize: 8}}
	for _, tc := range []struct {
		name   string
		m      *manifest.Manifest
		key    string
		listed rootedListed
		want   bool // whether it is credited to upload A
		why    string
	}{
		{name: "a chunk at its size", m: chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: sum}), key: chunk,
			listed: rootedListed{size: size}, want: true},
		{name: "a chunk at its size, with another checksum", m: chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: otherSum}),
			key: chunk, listed: rootedListed{size: size}, want: true},
		{name: "a chunk at its size, recording frames and no checksum",
			m: chunkAt(manifest.ChunkEntry{CompressedSize: size, Frames: frames}), key: chunk, listed: rootedListed{size: size},
			want: true},
		{name: "a chunk at another size", m: chunkAt(manifest.ChunkEntry{CompressedSize: size + 1, Checksum: sum}), key: chunk,
			listed: rootedListed{size: size}, why: "which the manifest of upload \"A\" records at 29 bytes, where S3 lists 28"},
		// Round 4: one whose entry doesn't show its writer wrote the size it
		// records (manifest.StoredChunkSize) is judged by that size, as a
		// copy of an older upload records it; held only when it records none.
		{name: "a chunk recording no checksum and no frames", m: chunkAt(manifest.ChunkEntry{CompressedSize: size}), key: chunk,
			listed: rootedListed{size: size}, want: true},
		{name: "a chunk recording no checksum and no frames, at another size", m: chunkAt(manifest.ChunkEntry{CompressedSize: size + 1}),
			key: chunk, listed: rootedListed{size: size},
			why: "which the manifest of upload \"A\" records at 29 bytes, where S3 lists 28"},
		{name: "a chunk whose frames don't sum to its size",
			m: chunkAt(manifest.ChunkEntry{CompressedSize: size + 1, Frames: frames}), key: chunk, listed: rootedListed{size: size},
			why: "which the manifest of upload \"A\" records at 29 bytes, where S3 lists 28"},
		{name: "a chunk of a manifest before format 2.1",
			m: func() *manifest.Manifest {
				m := chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: sum})
				m.Version = "2.0"
				return m
			}(), key: chunk, listed: rootedListed{size: size}, want: true},
		{name: "a chunk of a manifest before format 2.1, at another size",
			m: func() *manifest.Manifest {
				m := chunkAt(manifest.ChunkEntry{CompressedSize: size + 1, Checksum: sum})
				m.Version = "2.0"
				return m
			}(), key: chunk, listed: rootedListed{size: size},
			why: "which the manifest of upload \"A\" records at 29 bytes, where S3 lists 28"},
		{name: "a chunk recording no size", m: chunkAt(manifest.ChunkEntry{Checksum: sum}), key: chunk,
			listed: rootedListed{size: size}, why: "which the manifest of upload \"A\" records no size of"},
		{name: "a file at its size and ETag", m: fileAt(manifest.FileEntry{Size: size, Checksum: sum, ObjectETag: etag}),
			key: direct, listed: rootedListed{size: size, etag: etag}, want: true},
		{name: "a file at another ETag", m: fileAt(manifest.FileEntry{Size: size, Checksum: sum, ObjectETag: etag}),
			key: direct, listed: rootedListed{size: size, etag: another},
			why: "which the manifest of upload \"A\" records at the ETag \"0123456789abcdef0123456789abcdef\", where S3 lists " +
				"\"fedcba9876543210fedcba9876543210\""},
		{name: "a file recording an ETag the listing shows none of",
			m: fileAt(manifest.FileEntry{Size: size, Checksum: sum, ObjectETag: etag}), key: direct, listed: rootedListed{size: size},
			why: "where S3 lists none"},
		{name: "a file at its size, recording no ETag", m: fileAt(manifest.FileEntry{Size: size, Checksum: sum}),
			key: direct, listed: rootedListed{size: size, etag: etag}, want: true},
		{name: "a file at another size", m: fileAt(manifest.FileEntry{Size: size + 1, Checksum: sum}), key: direct,
			listed: rootedListed{size: size}, why: "which the manifest of upload \"A\" records at 29 bytes, where S3 lists 28"},
		{name: "a file at its size, with another checksum", m: fileAt(manifest.FileEntry{Size: size, Checksum: otherSum}),
			key: direct, listed: rootedListed{size: size}, want: true},
		{name: "a file at its size, recording no checksum", m: fileAt(manifest.FileEntry{Size: size}), key: direct,
			listed: rootedListed{size: size}, want: true},
		// Round 4: an entry of a chunk's member, by its ChunkID or a key of
		// a chunk's shape, shows nothing of the object as a direct file. A
		// chunk only such entries name is held.
		{name: "a file naming a chunk its manifest doesn't list",
			m: func() *manifest.Manifest {
				m := chunkAt(manifest.ChunkEntry{})
				m.Files, m.Chunks = []manifest.FileEntry{{Path: "/src/a.txt", S3Key: m.Chunks[0].S3Key, Size: size}}, nil
				return m
			}(), key: chunk, listed: rootedListed{size: size},
			why: "which the manifest of upload \"A\" names only as a chunk it doesn't list"},
		{name: "a file naming a chunk its manifest doesn't list, at another size",
			m: func() *manifest.Manifest {
				m := chunkAt(manifest.ChunkEntry{})
				m.Files, m.Chunks = []manifest.FileEntry{{Path: "/src/a.txt", S3Key: m.Chunks[0].S3Key, Size: 1}}, nil
				return m
			}(), key: chunk, listed: rootedListed{size: size},
			why: "which the manifest of upload \"A\" names only as a chunk it doesn't list"},
		{name: "a file of a chunk by its ChunkID", m: fileAt(manifest.FileEntry{Size: size, ChunkID: 2}), key: direct,
			listed: rootedListed{size: size}, why: "which the manifest of upload \"A\" names only as a chunk it doesn't list"},
		{name: "a chunked file, judged by its chunk",
			m: func() *manifest.Manifest {
				m := chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: sum})
				m.Files = []manifest.FileEntry{{Path: "/src/a.txt", S3Key: m.Chunks[0].S3Key, Size: 1}}
				return m
			}(), key: chunk, listed: rootedListed{size: size}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verdicts := map[string]rootedVerdict{}
			rootedNamedBy(tc.m, root, map[string]rootedListed{tc.key: tc.listed}, verdicts)
			v, ok := verdicts[tc.key]
			assert.True(t, ok, "the manifest names %s", tc.key)
			assert.Equal(t, tc.want, v.credited)
			assert.Contains(t, v.why, tc.why)
			if !tc.want {
				assert.Contains(t, v.why, "upload \"A\"", "the upload whose manifest names it, as it records itself, quoted")
			}
		})
	}

	// An object another entry, or another such manifest, credits keeps that
	// verdict.
	verdicts := map[string]rootedVerdict{}
	listed := map[string]rootedListed{chunk: {size: size}}
	rootedNamedBy(chunkAt(manifest.ChunkEntry{CompressedSize: size, Checksum: sum}), root, listed, verdicts)
	rootedNamedBy(chunkAt(manifest.ChunkEntry{CompressedSize: size + 1, Checksum: sum}), root, listed, verdicts)
	assert.True(t, verdicts[chunk].credited)
}
