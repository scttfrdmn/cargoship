package pipeline

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// recordedRequests is a transport that answers every request 204 No Content
// and records its method and path, so an S3 client on it sends nothing over
// the network.
type recordedRequests struct {
	mu   sync.Mutex
	reqs []string
}

func (rr *recordedRequests) RoundTrip(r *http.Request) (*http.Response, error) {
	rr.mu.Lock()
	rr.reqs = append(rr.reqs, r.Method+" "+r.URL.Path)
	rr.mu.Unlock()
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusNoContent, Status: "204 No Content", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r,
	}, nil
}

func (rr *recordedRequests) sent() []string {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	return append([]string(nil), rr.reqs...)
}

// recordingS3Client is an S3 client whose requests rr answers.
func recordingS3Client(rr *recordedRequests) *s3.Client {
	return s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String("http://s3.cargoship-test.invalid"),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
		UsePathStyle: true,
		HTTPClient:   &http.Client{Transport: rr},
	})
}

// TestDeletePartialManifest_SkippedWhenNeverWritten is the #657 guard.
//
// A partial manifest is only written when EnablePartialManifest && manifestBuilder !=
// nil && UseRealS3. The cleanup used to run unconditionally, which was invisible for
// most identities (S3 DeleteObject on a missing key succeeds) but made a delete-free
// write-only fleet agent (#613) log a 403 AccessDenied warning on every healthy cycle.
//
// The S3 client records what it is sent: with the gate, the cleanup sends
// nothing unless a partial manifest may have been written, and then deletes
// exactly its keys. #870: this test used a nil client and recovered the
// panic, which on Windows is an access violation recovered mid-run.
func TestDeletePartialManifest_SkippedWhenNeverWritten(t *testing.T) {
	builder, err := manifest.NewBuilder("u1", "/src", "b", "writers/w1", "us-east-1")
	require.NoError(t, err)
	cases := []struct {
		name    string
		cfg     PipelineConfig
		builder *manifest.Builder
		want    []string
	}{
		{
			name:    "partial manifests disabled (the ghostship/sync default)",
			cfg:     PipelineConfig{EnablePartialManifest: false, UseRealS3: true},
			builder: builder,
		},
		{
			name:    "enabled but not a real S3 run",
			cfg:     PipelineConfig{EnablePartialManifest: true, UseRealS3: false},
			builder: builder,
		},
		{
			// The third clause of the write gate: no builder means nothing was
			// ever written, so there is nothing to clean up.
			name: "enabled, but no manifest builder",
			cfg:  PipelineConfig{EnablePartialManifest: true, UseRealS3: true},
		},
		{
			name:    "written: its key is deleted",
			cfg:     PipelineConfig{EnablePartialManifest: true, UseRealS3: true},
			builder: builder,
			want:    []string{"DELETE /b/writers/w1/uploads/u1/" + manifest.PartialManifestFileNameGZ},
		},
		{
			// #913: and a plaintext one a run before it may have left.
			name:    "written encrypted: both keys are deleted",
			cfg:     PipelineConfig{EnablePartialManifest: true, UseRealS3: true, EncryptManifest: true},
			builder: builder,
			want: []string{
				"DELETE /b/writers/w1/uploads/u1/" + manifest.PartialEncryptedManifestFileNameGZ,
				"DELETE /b/writers/w1/uploads/u1/" + manifest.PartialManifestFileNameGZ,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := &recordedRequests{}
			cfg := tc.cfg
			cfg.S3Client, cfg.S3Bucket, cfg.S3Prefix, cfg.UploadID = recordingS3Client(rr), "b", "writers/w1", "u1"
			p := &Pipeline{config: &cfg}
			if tc.builder != nil {
				p.manifestBuilder = tc.builder
			}
			p.deletePartialManifest(context.Background())
			assert.Equal(t, tc.want, rr.sent(), "the cleanup touches S3 only when a partial manifest may have been written")
		})
	}
}
