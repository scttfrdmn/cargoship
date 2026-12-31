package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// etagGetter answers GetObject with body and its ETag.
type etagGetter struct {
	body []byte
	etag string
}

func (g *etagGetter) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(g.body)), ETag: aws.String(g.etag)}, nil
}

// TestManifestWriteFailed_RecordsTheStampItReadBack pins #1843's review
// round 2 (N1). A final manifest write whose every response was lost, and
// whose read-back found this run's bytes at the key, completed the upload,
// but reported no stamp of the manifest (Result.ManifestStamp), where a write
// whose response arrived reports one: the read-back's ETag was dropped. A
// write-only writer's next expiry then found the version unstamped, and
// uploaded a full version.
func TestManifestWriteFailed_RecordsTheStampItReadBack(t *testing.T) {
	const etag = `"cargoship-test-1830-etag"`
	p := &Pipeline{config: &PipelineConfig{S3Client: &etagGetter{body: sentManifest.Body, etag: etag}, S3Bucket: "b",
		UploadID: "u", Quiet: true}}
	result := &Result{Success: true}
	sent := sentManifest
	_ = captureStderr(t, func() {
		p.manifestWriteFailed(context.Background(), result, &sent, false, errors.New("read tcp: connection reset by peer"))
	})
	require.True(t, result.Success, "errors: %v", result.Errors)
	require.NotNil(t, result.ManifestStamp, "the manifest the read-back found is recorded")
	assert.Equal(t, manifest.ObjectStamp{Key: sentManifest.Key, Size: int64(len(sentManifest.Body)), ETag: etag},
		*result.ManifestStamp)
}
