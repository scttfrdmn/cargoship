//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRelocatedChain_AVersionBuiltOnACopyInAnotherBucketRestoresTheParentsChunks
// pins the #2151 delta review's L1 end to end. An uploader before v0.16.0
// (format 2.0) recorded each chunk's key qualified with its bucket,
// "a/y/uploads/<V1>/…", or as a path-style URL of it, and a reader strips the
// bucket the manifest records. V1, so written to bucket a under y, is copied
// to bucket b at y, and a sync of the source, or an incremental upload naming
// V1, writes V2 on it there. The merged view of V2's chain stripped b, V2's
// bucket, and read V1's chunk at y/a/y/uploads/<V1>/…, which was never
// written: V2's restore --all and verify --deep failed. Each entry is now
// read by the bucket its own version records, as V1 read on its own is.
func TestRelocatedChain_AVersionBuiltOnACopyInAnotherBucketRestoresTheParentsChunks(t *testing.T) {
	for _, form := range []struct {
		name string
		key  func(bucket, prefix, rel string) string
	}{
		{name: "a bucket-qualified chunk key", key: func(b, p, rel string) string { return b + "/" + p + "/" + rel }},
		{name: "a path-style URL", key: func(b, p, rel string) string { return "https://s3.amazonaws.com/" + b + "/" + p + "/" + rel }},
	} {
		for _, w := range writers2151 {
			t.Run(form.name+", "+w.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				a, y := e.bucket, fmt.Sprintf("reloc-2151-%d", time.Now().UnixNano())
				src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2151 old\n"})
				v1 := e.uploadedIDWith(t, src, y, "--direct-upload=false")
				e.qualifiedChunkKeys2151(t, e.manifest2151(t, y, v1), func(rel string) string { return form.key(a, y, rel) })

				keys := e.keys(t, y)
				e.useBucket(t, fmt.Sprintf("reloc2151-%d", time.Now().UnixNano()))
				for _, k := range keys {
					_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
						CopySource: aws.String(a + "/" + k), Key: aws.String(k)})
					require.NoError(t, err)
				}
				m1 := e.manifest2151(t, y, v1)
				require.Equal(t, a, m1.Bucket, "the copy records the bucket V1 was written to")
				require.NotEmpty(t, m1.Chunks)
				require.Equal(t, form.key(a, y, "uploads/"+v1), m1.Chunks[0].S3Key[:len(form.key(a, y, "uploads/"+v1))])

				require.NoError(t, os.WriteFile(filepath.Join(src, "new.txt"), []byte("cargoship-test 2151 new\n"), 0o600))
				require.NoError(t, w.write(t, e, src, y, v1))
				e.assertRestores2151(t, y, e.newUploadID(t, y, v1))
			})
		}
	}
}

// qualifiedChunkKeys2151 makes m a manifest an uploader before v0.16.0
// wrote: of format 2.0, recording each chunk's key as key returns it for the
// key m records, relative to its prefix. The chunks stay where they are. m
// is stored again.
func (e *uploadEmulator) qualifiedChunkKeys2151(t *testing.T, m *manifest.Manifest, key func(rel string) string) {
	t.Helper()
	require.NotEmpty(t, m.Chunks, "V1 is chunked")
	for i := range m.Chunks {
		m.Chunks[i].S3Key = key(m.Chunks[i].S3Key)
	}
	for i := range m.Files {
		m.Files[i].S3Key = key(m.Files[i].S3Key)
	}
	for i := range m.Shards {
		for j := range m.Shards[i].ChunkKeys {
			m.Shards[i].ChunkKeys[j] = key(m.Shards[i].ChunkKeys[j])
		}
	}
	m.Version = "2.0"
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
}
