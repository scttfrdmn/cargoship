//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDirectUpload_AutoTierSelectsPerFile pins the direct-mode half of #1014.
// #1054 made both multi-prefix paths store each chunk in the class --auto-tier
// selects, but the direct uploader still wrote every object in the flat
// --storage-class, so a file untouched for a year was stored STANDARD. Each
// direct object is one file, so the selector now picks its class from that
// file's own access time.
func TestDirectUpload_AutoTierSelectsPerFile(t *testing.T) {
	client, bucket, region := directNamespaceClient(t)
	src := t.TempDir()
	files := map[string]time.Time{
		"cold.dat": time.Now().Add(-400 * 24 * time.Hour), // past --tier-archive-days
		"warm.dat": time.Now().Add(-100 * 24 * time.Hour), // past --tier-cold-days
		"hot.dat":  time.Now().Add(-time.Hour),
	}
	for name, at := range files {
		p := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test direct tier "+name+"\n"), 0o600))
		require.NoError(t, os.Chtimes(p, at, at))
	}
	prefix := fmt.Sprintf("direct-tier-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
		UploadID: uploadID, EnableManifest: true,
		SourcePath: src, FileChecksums: true, ForceDirectUpload: true,
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
		S3StorageClass: string(types.StorageClassStandard),
		TierSelector: &StorageTierSelector{
			Enabled: true, DefaultClass: types.StorageClassStandard,
			HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true,
		},
	})
	require.NoError(t, err)
	r, err := runClosed(context.Background(), p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)

	want := map[string]types.StorageClass{
		"cold.dat": types.StorageClassDeepArchive,
		"warm.dat": types.StorageClassGlacier,
		"hot.dat":  types.StorageClassStandard,
	}
	for name, class := range want {
		key := manifest.UploadKey(prefix, uploadID, DirectFilesSegment+"/"+name)
		t.Cleanup(func() {
			_, _ = client.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		})
		h, err := client.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		require.NoError(t, err, "direct object %s", key)
		got := h.StorageClass
		if got == "" {
			got = types.StorageClassStandard // S3 omits the header for STANDARD
		}
		assert.Equal(t, class, got, "%s: direct object stored in the wrong class", name)
	}
	_, _ = client.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(bucket),
		Key: aws.String(manifest.UploadKey(prefix, uploadID, manifest.ManifestFileNameGZ))})
}
