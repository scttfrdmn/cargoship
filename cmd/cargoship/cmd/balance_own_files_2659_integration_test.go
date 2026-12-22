//go:build integration

package cmd

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// mergedBalance stores, in the stored manifest of upload id under prefix, a
// version dataset prune compacted, what a balance of a release from v0.31.0
// to v0.54.x left when it moved the files the manifest names in each of
// keys, chunks under the root of a version the compaction merged (#2659): a
// chunk-rebalance chunk under id's root, in the class of the chunk it comes
// from, holding those files with their tar headers; their entries naming
// it, with the origin a balance since v0.52.0 records (#1940) and the mark
// on the chunk when each does (#1995); and the vacated chunk gone from the
// manifest and deleted, as that balance deleted the chunks it vacated. Since
// v0.55.0 a balance moves only a version's own files, and leaves this no
// more, but the state is still in buckets: delete, prune, sync and the
// budget's accrual meet it. It records nothing in a budget store.
func (e *uploadEmulator) mergedBalance(t *testing.T, prefix, id string, keys ...string) {
	t.Helper()
	ctx := context.Background()
	m := e.manifestOf(t, prefix, id)
	require.Positive(t, m.ShardCount, "%s has a shard to move the files into", id)
	shard := m.ShardCount - 1
	next := 0
	for _, c := range m.Chunks {
		next = max(next, c.ID)
	}
	var vacated []string
	for n, key := range keys {
		ci := slices.IndexFunc(m.Chunks, func(c manifest.ChunkEntry) bool {
			return manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key) == key
		})
		require.GreaterOrEqual(t, ci, 0, "%s's manifest lists the chunk %s", id, key)
		src := m.Chunks[ci]
		var files []int
		for i := range m.Files {
			if !m.Files[i].IsDuplicate && m.Files[i].S3Key == src.S3Key {
				files = append(files, i)
			}
		}
		require.NotEmpty(t, files, "%s's manifest names a file in %s", id, key)

		hdrs, data := e.chunkMembers(t, key)
		var raw bytes.Buffer
		tw := tar.NewWriter(&raw)
		var moved []string
		origin := true
		for _, h := range hdrs {
			i := slices.IndexFunc(files, func(i int) bool { return m.Files[i].Path == h.Name })
			if i < 0 {
				continue
			}
			f := &m.Files[files[i]]
			origin = origin && (f.RebalancedFrom != "" || !manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, f.S3Key))
			hdr := *h
			require.NoError(t, tw.WriteHeader(&hdr))
			_, err := tw.Write(data[h.Name])
			require.NoError(t, err)
			moved = append(moved, h.Name)
		}
		require.NoError(t, tw.Close())
		require.Len(t, moved, len(files), "%s holds each file the manifest names in it", key)
		body, ext := raw.Bytes(), ".tar"
		if strings.HasSuffix(key, ".zst") {
			enc, err := zstd.NewWriter(nil)
			require.NoError(t, err)
			body, ext = enc.EncodeAll(raw.Bytes(), nil), ".tar.zst"
			require.NoError(t, enc.Close())
		}

		head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		require.NoError(t, err)
		cid := next + 1<<20 + n
		rKey := fmt.Sprintf("uploads/%s/shard-%d/chunk-rebalance-%d%s", m.UploadID, shard, cid, ext)
		put := &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(manifest.ResolveObjectKey(m.Prefix,
			m.Bucket, rKey)), Body: bytes.NewReader(body), StorageClass: head.StorageClass}
		if origin {
			put.Metadata = map[string]string{manifest.RebalanceChunkMetaKey: manifest.RebalanceChunkByKey}
		}
		_, err = e.s3.PutObject(ctx, put)
		require.NoError(t, err)

		sum := sha256.Sum256(body)
		r := src
		r.ID, r.ShardID, r.S3Key, r.FilePaths, r.FileCount = cid, shard, rKey, moved, len(moved)
		r.UncompressedSize, r.CompressedSize, r.Checksum, r.Frames = int64(raw.Len()), int64(len(body)),
			hex.EncodeToString(sum[:]), nil
		r.CreatedAt, r.UploadedAt = time.Now().UTC(), time.Now().UTC()
		m.Chunks = append(slices.Delete(m.Chunks, ci, ci+1), r)
		for _, i := range files {
			f := &m.Files[i]
			if f.RebalancedFrom == "" && (origin || !manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, f.S3Key)) {
				f.RebalancedFrom = f.S3Key
			}
			f.S3Key, f.ChunkID, f.ShardID, f.ArchiveOffset = rKey, cid, shard, 0
		}
		vacated = append(vacated, key)
	}
	m.TotalChunks = len(m.Chunks)
	m.RecomputeShardStats()
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	deleteKeys(t, e, vacated...)
}

// TestBalance_ACompactedVersionsMergedFilesStayWhereTheyAre pins #2659. A
// version dataset prune compacted lists the files of the versions it
// merged, each in the shard of the upload that stored it (#1451). v1's
// balance spread its four files over its four shards, and v2, over two,
// added two of its own.
// The balance of v2 took v1's shard IDs for v2's: it moved v1's file in v1's
// shard 0 out of v2's shard 0, writing it again under v2's root and deleting
// v1's chunk; it then counted v1's file in v1's shard 1 in v2's shard 1; and
// it said nothing of the two in v1's shards 2 and 3, past v2's two. It moves
// and counts v2's own files, leaves v1's where they are, and says how many.
func TestBalance_ACompactedVersionsMergedFilesStayWhereTheyAre(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-own-files-2659"
	want := map[string]string{}
	for _, name := range []string{"a.dat", "b.dat", "c.dat", "d.dat"} {
		want[name] = randomText(t, 5<<20+1<<19) // a chunk each
	}
	src := writeSourceTree(t, want)
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	out, err := e.balance(t, prefix, vs[0].UploadID, nil, "--execute", "--yes", "--threshold", "1.01")
	require.NoError(t, err, out) // spreads v1's files over its four shards
	want["g.dat"], want["x.dat"] = randomText(t, 6<<20), randomText(t, 4<<10)
	touchFile(t, src, "g.dat", want["g.dat"], time.Now().Add(-time.Hour))
	touchFile(t, src, "x.dat", want["x.dat"], time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "2"))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0].UploadID, vs[1].UploadID
	require.Equal(t, v1, vs[1].PreviousManifestID)
	dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)
	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+v2)

	before := e.manifestOf(t, prefix, v2)
	require.Equal(t, 2, before.ShardCount)
	merged := map[string]manifest.FileEntry{}
	shards := map[int]bool{}
	for _, f := range before.Files {
		if strings.Contains(f.S3Key, "uploads/"+v1+"/") {
			merged[path.Base(f.Path)] = f
			shards[f.ShardID] = true
		}
	}
	require.Len(t, merged, 4, "v2 lists v1's files")
	require.Equal(t, map[int]bool{0: true, 1: true, 2: true, 3: true}, shards,
		"the test needs v1's files in v2's two shards' IDs and past them")
	stored := e.keysUnder(t, prefix, v1)
	require.Len(t, stored, 4, "v1's chunks")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	note := fmt.Sprintf("🔗 4 files of other upload (%s) left where they are", v1)

	// The analysis, on stdout, says it: runOut reads stdout too.
	out, err = runOut(t, NewBalanceCmd(), url, "--format", "json", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, `"OtherUploadsFiles": 4`, "the JSON analysis counts them")
	out, err = runOut(t, NewBalanceCmd(), url, "--dry-run", "--threshold", "1.5", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, note, "the dry run names the files it leaves")

	out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--threshold", "1.5", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, note)
	assert.Empty(t, goneKeys(t, e, prefix, v1, stored), "v1's chunks are where they were:\n%s", out)
	after := e.manifestOf(t, prefix, v2)
	var files, size int64
	for _, f := range after.Files {
		if g, ok := merged[path.Base(f.Path)]; ok {
			assert.Equal(t, g, f, "%s's entry is as it was", f.Path)
		}
	}
	for _, s := range after.Shards {
		files, size = files+s.FileCount, size+s.UncompressedSize
	}
	assert.Equal(t, int64(2), files, "v2's shards count v2's files, g.dat and x.dat")
	assert.Equal(t, int64(len(want["g.dat"])+len(want["x.dat"])), size)
	restoresAll(t, url, want)
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
}
