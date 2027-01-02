package pipeline

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDirectUploader_SentKeys: the stage lists the key of every file it sent a
// PUT for, stored or not, so a failed upload's cleanup can delete them
// (#1338). A file a resumed run skipped as stored is not listed.
func TestDirectUploader_SentKeys(t *testing.T) {
	src := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte("cargoship-test "+name), 0o600))
	}
	client := &mockS3Client{}
	stage, err := NewDirectUploaderStage(&DirectUploaderConfig{
		S3Client: client, Bucket: "bkt", Prefix: "pfx", UploadID: "u", SourcePath: src,
		MaxRetries: 1,
		Stored: func(_ context.Context, f chunking.File, _ string) (bool, error) {
			return filepath.Base(f.Path) == "c.txt", nil
		},
	}, nil, nil)
	require.NoError(t, err)
	stage.pool = NewAdaptiveWorkerPool(context.Background(), &AdaptiveWorkerPoolConfig{MaxWorkers: 1})
	defer stage.pool.Stop()

	ctx := context.Background()
	require.NoError(t, stage.uploadFile(ctx, chunking.File{Path: filepath.Join(src, "a.txt"), Size: 18}, ""))
	client.failAfter = client.GetPutObjectCalls() + 1 // the next PUT fails
	require.Error(t, stage.uploadFile(ctx, chunking.File{Path: filepath.Join(src, "b.txt"), Size: 18}, ""))
	require.NoError(t, stage.uploadFile(ctx, chunking.File{Path: filepath.Join(src, "c.txt"), Size: 18}, ""))

	assert.Equal(t, []string{"pfx/uploads/u/files/a.txt", "pfx/uploads/u/files/b.txt"}, stage.SentKeys(),
		"the stored file and the failed one are listed, the skipped one isn't")
}

// TestKeepStoredTransferMode: a resume keeps the mode its partial manifest's
// objects were stored in, whatever the automatic choice would be (#1338).
func TestKeepStoredTransferMode(t *testing.T) {
	chunked := &manifest.Manifest{
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u/shard-0/chunk-1.tar.zst"}},
		Files:  []manifest.FileEntry{{Path: "/src/a", S3Key: "uploads/u/shard-0/chunk-1.tar.zst"}},
	}
	direct := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "/src/a", S3Key: "pfx/uploads/u/files/a", ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: "/src/b"}, // scanned, not stored
	}}
	scannedOnly := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "/src/a"}}}

	t.Run("chunks keep the upload chunked", func(t *testing.T) {
		cfg := &PipelineConfig{ForceDirectUpload: true, EnableDirectUpload: true}
		keepStoredTransferMode(cfg, chunked)
		assert.False(t, cfg.ForceDirectUpload)
		assert.False(t, cfg.EnableDirectUpload)
		assert.Negative(t, cfg.DirectUploadMaxFiles, "the automatic choice can't pick direct mode")
	})
	t.Run("stored files keep the upload direct", func(t *testing.T) {
		cfg := &PipelineConfig{DirectUploadMaxFiles: -1}
		keepStoredTransferMode(cfg, direct)
		assert.True(t, cfg.EnableDirectUpload)
	})
	t.Run("an encrypted manifest stays chunked", func(t *testing.T) {
		cfg := &PipelineConfig{EncryptManifest: true, DirectUploadMaxFiles: -1}
		keepStoredTransferMode(cfg, direct)
		assert.False(t, cfg.EnableDirectUpload, "#1037: an --encrypt-manifest upload never uses direct mode")
	})
	for name, m := range map[string]*manifest.Manifest{"nothing stored": scannedOnly, "no manifest": nil} {
		t.Run(name+" changes nothing", func(t *testing.T) {
			cfg := &PipelineConfig{DirectUploadMaxFiles: 1000}
			keepStoredTransferMode(cfg, m)
			assert.Equal(t, PipelineConfig{DirectUploadMaxFiles: 1000}, *cfg)
		})
	}
}

// TestCleanupIncompleteError: the error a cleanup that left objects returns
// (#1359) names each one with its S3 error code, up to cleanupErrorShown of
// them, and Result.CleanupError finds it among the run's errors.
func TestCleanupIncompleteError(t *testing.T) {
	failures := func(n int) []CleanupFailure {
		fs := make([]CleanupFailure, n)
		for i := range fs {
			fs[i] = CleanupFailure{Key: fmt.Sprintf("p/uploads/u/files/f%d", i), Code: "AccessDenied"}
		}
		return fs
	}
	for _, tc := range []struct {
		name    string
		err     *CleanupIncompleteError
		want    string
		notWant string
	}{
		{"one left", &CleanupIncompleteError{Bucket: "b", Deleted: 6, Total: 7, Failed: failures(1)},
			"cleanup incomplete: deleted 6 of 7 objects; 1 left: s3://b/p/uploads/u/files/f0 (AccessDenied)", ""},
		{"two left", &CleanupIncompleteError{Bucket: "b", Deleted: 1, Total: 3, Failed: []CleanupFailure{
			{Key: "k1", Code: "AccessDenied"}, {Key: "k2", Code: "InternalError"}}},
			"deleted 1 of 3 objects; 2 left: s3://b/k1 (AccessDenied), s3://b/k2 (InternalError)", ""},
		{"more than shown", &CleanupIncompleteError{Bucket: "b", Total: 12, Failed: failures(12)},
			"s3://b/p/uploads/u/files/f9 (AccessDenied) and 2 more", "f10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, tc.err.Error(), tc.want)
			if tc.notWant != "" {
				assert.NotContains(t, tc.err.Error(), tc.notWant)
			}
		})
	}

	ci := &CleanupIncompleteError{Bucket: "b", Total: 1, Failed: failures(1)}
	r := &Result{Errors: []error{errors.New("upload failed"), ci}}
	assert.Same(t, ci, r.CleanupError())
	assert.Nil(t, (&Result{Errors: []error{errors.New("upload failed")}}).CleanupError())
	assert.Nil(t, (*Result)(nil).CleanupError())
	wrapped := &Result{Errors: []error{fmt.Errorf("run: %w", ci)}}
	assert.Same(t, ci, wrapped.CleanupError())
}

// deleteObjectsServer is a minimal S3 endpoint for cleanup: it answers
// DeleteObjects with an <Error> for each key ending in one of refuse's suffixes
// (the value is the code), and lists each other key as deleted unless the
// request is quiet, as S3 does; or the whole request with status and code
// when status isn't 200.
func deleteObjectsServer(t *testing.T, status int, code string, refuse map[string]string) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == http.MethodHead { // #3137: cleanup asks first whether a final manifest is stored
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>refused</Message></Error>`, code)
			return
		}
		var req struct {
			Quiet   bool `xml:"Quiet"`
			Objects []struct {
				Key string `xml:"Key"`
			} `xml:"Object"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var b strings.Builder
		b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
		for _, o := range req.Objects {
			refused := false
			for suffix, c := range refuse {
				if strings.HasSuffix(o.Key, suffix) {
					fmt.Fprintf(&b, "<Error><Key>%s</Key><Code>%s</Code><Message>refused</Message></Error>", o.Key, c)
					refused = true
				}
			}
			if !refused && !req.Quiet {
				fmt.Fprintf(&b, "<Deleted><Key>%s</Key></Deleted>", o.Key)
			}
		}
		b.WriteString("</DeleteResult>")
		_, _ = w.Write([]byte(b.String()))
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
}

// TestCleanupPartialUpload_CountsOnlyRealDeletions pins #1359 in the cleanup
// itself: the keys a DeleteObjects response lists under Errors, or a whole
// request S3 refused, are not deleted, and the cleanup returns them.
func TestCleanupPartialUpload_CountsOnlyRealDeletions(t *testing.T) {
	chunks := []string{"uploads/u/shard-0/chunk-1.tar.zst", "uploads/u/shard-1/chunk-2.tar.zst", "uploads/u/shard-2/chunk-3.tar.zst"}
	partial := "p/uploads/u/" + manifest.PartialManifestFileNameGZ
	for _, tc := range []struct {
		name        string
		status      int
		code        string
		refuse      map[string]string
		wantDeleted int
		wantFailed  map[string]string // key → code
	}{
		{"all deleted", http.StatusOK, "", nil, 4, nil},
		{"two refused", http.StatusOK, "", map[string]string{"chunk-2.tar.zst": "AccessDenied", "chunk-3.tar.zst": "InternalError"}, 2,
			map[string]string{"p/uploads/u/shard-1/chunk-2.tar.zst": "AccessDenied", "p/uploads/u/shard-2/chunk-3.tar.zst": "InternalError"}},
		{"the request refused", http.StatusForbidden, "AccessDenied", nil, 0, map[string]string{
			"p/uploads/u/shard-0/chunk-1.tar.zst": "AccessDenied", "p/uploads/u/shard-1/chunk-2.tar.zst": "AccessDenied",
			"p/uploads/u/shard-2/chunk-3.tar.zst": "AccessDenied", partial: "AccessDenied"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{
				config: &PipelineConfig{
					S3Client: deleteObjectsServer(t, tc.status, tc.code, tc.refuse), S3Bucket: "b", S3Prefix: "p",
					UploadID: "u", UseRealS3: true, CleanupOnFailure: true,
				},
				uploadedKeys: append([]string(nil), chunks...),
			}
			err := p.cleanupPartialUpload(context.Background())
			if tc.wantFailed == nil {
				require.NoError(t, err)
				return
			}
			var ci *CleanupIncompleteError
			require.ErrorAs(t, err, &ci)
			assert.Equal(t, "b", ci.Bucket)
			assert.Equal(t, 4, ci.Total, "three chunks and the partial manifest")
			assert.Equal(t, tc.wantDeleted, ci.Deleted)
			got := map[string]string{}
			for _, f := range ci.Failed {
				got[f.Key] = f.Code
			}
			assert.Equal(t, tc.wantFailed, got)
		})
	}
}
