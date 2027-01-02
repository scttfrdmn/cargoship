package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMergeChain_ReadsEachEntryByItsOwnVersionsBucket pins the #2151 delta
// review's L1. An uploader before v0.16.0 (format 2.0) recorded a chunk's
// key qualified with its bucket, "a/y/uploads/<V1>/…", or as a path-style
// URL of it, and a reader strips the bucket the manifest records. V1, so
// written to bucket a under y, is copied to bucket b at y, and V2 is written
// on it there. Read on its own, V1 strips a, and reads its chunk at
// y/uploads/<V1>/…. The merged view of V2's chain took b, V2's bucket, and
// stripped that, so it read the chunk at y/a/y/uploads/<V1>/…, where nothing
// was written: as a prefix, each entry's bucket is now its own version's.
func TestMergeChain_ReadsEachEntryByItsOwnVersionsBucket(t *testing.T) {
	const v1, v2 = "20261209-0000000000000001", "20261209-0000000000000002"
	chunk := "uploads/" + v1 + "/shard-0/chunk-0.tar.zst"
	for _, tc := range []struct{ name, key string }{
		{name: "a bucket-qualified chunk key", key: "a/y/" + chunk},
		{name: "a path-style URL", key: "https://s3.amazonaws.com/a/y/" + chunk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := &Manifest{Version: "2.0", UploadID: v1, Bucket: "a", Prefix: "y", SourcePath: "/src",
				Files:  []FileEntry{{Path: "/src/old.txt", S3Key: tc.key, Size: 1, ObjectETag: "e", Mode: new(uint32(0o644))}},
				Chunks: []ChunkEntry{{S3Key: tc.key, FileCount: 1, FilePaths: []string{"/src/old.txt"}}}}
			next := &Manifest{Version: ManifestVersion, UploadID: v2, Bucket: "b", Prefix: "y", SourcePath: "/src",
				PreviousManifestID: v1, SyncType: SyncTypeIncremental,
				Files: []FileEntry{{Path: "/src/new.txt", S3Key: UploadKey("y", v2, "files/new.txt"), Size: 1, ObjectETag: "e", Mode: new(uint32(0o644))}}}
			require.Equal(t, "y/"+chunk, NewObjectKeys(old, "y").Key(tc.key), "V1 read on its own")
			eff := MergeChain([]*Manifest{next, old})
			require.Len(t, eff.Chunks, 1)
			assert.Equal(t, "y/"+chunk, NewObjectKeys(eff, "y").Key(tc.key), "V1's chunk, through V2's merged view")
			assert.Equal(t, "y/uploads/"+v2+"/files/new.txt", NewObjectKeys(eff, "y").Key(next.Files[0].S3Key), "and V2's file")
			assert.Equal(t, "z/"+chunk, NewObjectKeys(eff, "z").Key(tc.key), "with the chain copied again, to z")
		})
	}
}
