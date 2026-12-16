//go:build integration

package cmd

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chunkMembers reads the tar members of the chunk object at key, or at its
// pre-#1012 twin, "<p>//uploads/…", where a release before v0.44.0 stored
// it (#1012), decoded by its extension.
func (e *uploadEmulator) chunkMembers(t *testing.T, key string) (hdrs []*tar.Header, data map[string][]byte) {
	t.Helper()
	if _, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key)}); err != nil && manifest.IsNotFound(err) {
		key = strings.Replace(key, "/uploads/", "//uploads/", 1)
	}
	raw := e.object(t, key)
	var in io.Reader = bytes.NewReader(raw)
	if strings.HasSuffix(key, ".zst") {
		dec, err := zstd.NewReader(in)
		require.NoError(t, err)
		defer dec.Close()
		in = dec
	}
	data = map[string][]byte{}
	tr := tar.NewReader(in)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return hdrs, data
		}
		require.NoError(t, err)
		b, err := io.ReadAll(tr)
		require.NoError(t, err)
		hdrs, data[hdr.Name] = append(hdrs, hdr), b
	}
}

// fileChunk is the object key of the chunk m names for the file whose base
// name is name, its path in m (sync records the absolute one), and its entry.
func (e *uploadEmulator) fileChunk(t *testing.T, m *manifest.Manifest, name string) (key, p string, entry int) {
	t.Helper()
	for i := range m.Files {
		if path.Base(m.Files[i].Path) == name {
			return manifest.ResolveObjectKey(m.Prefix, m.Bucket, m.Files[i].S3Key), m.Files[i].Path, i
		}
	}
	t.Fatalf("%s isn't in %s's manifest", name, m.UploadID)
	return "", "", 0
}

// oldBalance stores, in the stored manifest of upload id at prefix, what a
// balance of a release from v0.31.0 to v0.51.1 left when it moved f000.dat
// (#1930): a chunk-rebalance chunk beside f000.dat's chunk holding f000.dat
// as body, and f000.dat's entry naming it, with no origin recorded, as no
// release before v0.52.0 records one. Such a balance of a compacted version
// read the file from the first chunk with the ID of its own, so body is
// another version's bytes. With vacate, f000.dat's chunk is vacated too:
// each of its files moves, and it is deleted, as that balance deleted the
// chunks it vacated. It returns the rebalance chunk's key, as recorded.
func (e *uploadEmulator) oldBalance(t *testing.T, prefix, id string, body []byte, vacate bool) string {
	t.Helper()
	return e.oldBalanceOf(t, prefix, id, "f000.dat", body, vacate)
}

// oldBalanceOf is oldBalance of the file name.
func (e *uploadEmulator) oldBalanceOf(t *testing.T, prefix, id, name string, body []byte, vacate bool) string {
	t.Helper()
	ctx := context.Background()
	m := e.manifestOf(t, prefix, id)
	srcKey, f000, fi := e.fileChunk(t, m, name)
	ci := -1
	for i := range m.Chunks {
		if manifest.ResolveObjectKey(m.Prefix, m.Bucket, m.Chunks[i].S3Key) == srcKey {
			ci = i
		}
	}
	require.GreaterOrEqual(t, ci, 0, "the manifest lists %s's chunk", name)
	hdrs, data := e.chunkMembers(t, srcKey)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	offsets := map[string]int64{}
	var moved []string
	for _, h := range hdrs {
		if h.Name != f000 && !vacate {
			continue
		}
		b := data[h.Name]
		if h.Name == f000 {
			require.Len(t, body, len(b), "the other version's %s is the same size", name)
			b = body
		}
		hdr := *h
		hdr.Size = int64(len(b))
		require.NoError(t, tw.WriteHeader(&hdr)) // the header is written out at once
		offsets[h.Name] = int64(buf.Len())
		_, err := tw.Write(b)
		require.NoError(t, err)
		moved = append(moved, h.Name)
	}
	require.NoError(t, tw.Close())
	sum := sha256.Sum256(buf.Bytes())

	src := m.Chunks[ci]
	rKey := path.Dir(src.S3Key) + "/chunk-rebalance-900.tar"
	require.True(t, manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, rKey), rKey)
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.ResolveObjectKey(m.Prefix, m.Bucket, rKey)), Body: bytes.NewReader(buf.Bytes())})
	require.NoError(t, err)

	r := src
	r.ID, r.S3Key, r.FilePaths, r.FileCount = 900, rKey, moved, len(moved)
	r.UncompressedSize, r.CompressedSize, r.Checksum, r.Frames = int64(buf.Len()), int64(buf.Len()), hex.EncodeToString(sum[:]), nil
	r.CreatedAt, r.UploadedAt = time.Now().UTC(), time.Now().UTC()
	m.Chunks = append(m.Chunks, r)
	for i := range m.Files {
		f := &m.Files[i]
		if off, ok := offsets[f.Path]; ok && manifest.ResolveObjectKey(m.Prefix, m.Bucket, f.S3Key) == srcKey {
			f.S3Key, f.ChunkID, f.ShardID, f.ArchiveOffset, f.RebalancedFrom = rKey, r.ID, r.ShardID, off, ""
		}
	}
	require.Equal(t, rKey, m.Files[fi].S3Key)
	m.TotalChunks++
	if vacate {
		m.Chunks = append(m.Chunks[:ci], m.Chunks[ci+1:]...)
		m.TotalChunks--
		_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(srcKey)})
		require.NoError(t, err)
	}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	return rKey
}

// TestVerifyDeep_ChecksTheFilesAnOldBalanceMoved pins #1940's detection, PR
// 3 of its design. A balance of a release from v0.31.0 to v0.51.1 of a
// version prune compacted could read a file it moved from another version's
// chunk of the same ID (#1930), and stored those bytes as the file, under a
// digest of the chunk it built. With no per-file checksum (sync before
// v0.38.0, or --no-file-checksums), verify --deep passed it, and restore
// restored another version's bytes. verify --deep now checks each entry such
// a balance left (a chunk-rebalance chunk, no origin recorded): by when it
// was balanced against the compaction, from the compaction's backup, then by
// its content against the copy in its original chunk. A file whose bytes
// differ is MISBALANCED, and one at risk that nothing vouches for is
// UNRESOLVED: both fail, exit 1, and name the remedies there are. One whose
// order can't be told, with the backup gone, is a warning, exit 0.
func TestVerifyDeep_ChecksTheFilesAnOldBalanceMoved(t *testing.T) {
	for _, tc := range []struct {
		name         string
		compact      bool // prune compacts the version first
		vacate       bool // the balance vacated f000.dat's chunk, and deleted it
		dropBackup   bool // the compaction's backup is gone
		archive      bool // a lifecycle rule moved the compaction's backup to GLACIER
		right        bool // the balance stored f000.dat's own bytes
		fails        bool
		want, absent []string
	}{
		{
			name: "a version balanced while plain: cleared by its order", right: true,
			want: []string{"🔎 Files a balance before v0.52.0 moved (#1940): 1", "1 cleared by when they were balanced",
				"✅ Balanced files PASS"},
			absent: []string{"MISBALANCED", "UNRESOLVED", "order unknown"},
		},
		{
			name: "compacted, then balanced, with another version's bytes: misbalanced", compact: true, fails: true,
			want: []string{"f000.dat MISBALANCED: its bytes differ from those of its original chunk",
				"❌ Balanced files FAIL", "For a file it can't repair, if the source still holds it, `cargoship sync --force`",
				"Until then, dataset prune and delete refuse the version (older releases don't). Don't otherwise balance it either"},
		},
		{
			name: "compacted, then balanced, with its own bytes: vouched by its original chunk", compact: true, right: true,
			want:   []string{"0 by their chunk's mark, 1 by their content", "✅ Balanced files PASS"},
			absent: []string{"MISBALANCED", "UNRESOLVED"},
		},
		{
			name: "compacted, then balanced, its original chunk vacated: unresolved", compact: true, vacate: true, fails: true,
			want: []string{"f000.dat UNRESOLVED: no per-file checksum, and no stored chunk of the manifest holds it",
				"❌ Balanced files FAIL", "For a file it can't repair, if the source still holds it, `cargoship sync --force`",
				"Until then, dataset prune and delete refuse the version (older releases don't). Don't otherwise balance it either"},
		},
		{
			name: "compacted, the backup gone, its original chunk vacated: order unknown, a warning", compact: true,
			vacate: true, dropBackup: true, right: true,
			want: []string{"✅ Balanced files PASS", "⚠️  order unknown: 1 moved files: ", "f000.dat. When the balance ran",
				"the manifest's noncurrent version from before the balance", "`cargoship sync --force`"},
			absent: []string{"UNRESOLVED", "MISBALANCED"},
		},
		{
			// #2032 review round 3, L1: an archived backup failed the check
			// ("couldn't run", exit 1), with no word of restoring it.
			name:    "compacted, the backup archived, its original chunk vacated: order unknown, and it says to restore the backup",
			compact: true, vacate: true, archive: true, right: true,
			want: []string{"✅ Balanced files PASS", "⚠️  order unknown: 1 moved files: ",
				"manifest.json.gz.pre-compact.bak is in the GLACIER storage class and can't be read until it is restored: " +
					"restore it (S3 RestoreObject), then run verify --deep again"},
			absent: []string{"UNRESOLVED", "MISBALANCED", "couldn't run"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "verify-rebalanced-1940"
			_, ids, dataset := compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
			v1, kept := e.manifestOf(t, prefix, ids[0]), ids[1]
			v1Key, p, _ := e.fileChunk(t, v1, "f000.dat")
			_, v1Data := e.chunkMembers(t, v1Key)
			body := v1Data[p]
			require.NotEmpty(t, body, "v1's chunk holds f000.dat")
			if tc.right {
				v2 := e.manifestOf(t, prefix, kept)
				k, p, _ := e.fileChunk(t, v2, "f000.dat")
				_, own := e.chunkMembers(t, k)
				body = own[p]
			}
			if tc.compact {
				out, err := e.pruneKeeping(t, prefix, dataset, 1)
				require.NoError(t, err, out)
				require.Contains(t, out, "Compacted upload "+kept)
			}
			if tc.archive {
				ctx := context.Background()
				key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix
				got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				require.NoError(t, err)
				data, err := io.ReadAll(got.Body)
				_ = got.Body.Close()
				require.NoError(t, err)
				_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
					Body: bytes.NewReader(data), StorageClass: types.StorageClassGlacier})
				require.NoError(t, err)
			}
			if tc.dropBackup {
				_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix)})
				require.NoError(t, err)
			}
			e.oldBalance(t, prefix, kept, body, tc.vacate)

			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
			out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			if tc.fails {
				require.Error(t, err, out)
				assert.Contains(t, out, "\n   cargoship balance "+url+" --repair\n", "the repair is named")
			} else {
				require.NoError(t, err, out)
				assert.NotContains(t, out, "--repair\n")
			}
			if tc.dropBackup {
				assert.Contains(t, out, "\n   cargoship balance "+url+" --repair --execute --accept-unresolved\n")
			}
			for _, w := range tc.want {
				assert.Contains(t, out, w)
			}
			for _, a := range tc.absent {
				assert.NotContains(t, out, a)
			}
		})
	}
}
