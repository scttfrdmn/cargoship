//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestResume_AWriteOnlyRoleResumes pins #2270 end to end. Since #2201 a
// resume HEADed each chunk it would skip, and failed on any answer but a
// 404. A --write-only fleet writer's role may s3:GetObject its manifests
// alone, so `cargoship resume` of a failed cycle, the recovery the fleet
// guide gives (`docker compose run --rm ghostship resume <upload-id>`),
// failed on the first stored chunk with a 403. Here S3 refuses every HEAD
// and GET of a data object, as that role's policy does, and lets everything
// else through. The resume completes, skips the chunk the interrupted run
// stored without reading it, and leaves an upload that restores.
func TestResume_AWriteOnlyRoleResumes(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-2270-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261213-%016x", time.Now().UnixNano())
	e.interruptedPipelineUpload(t, src, prefix, id, "")

	pm, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err, "the interrupted run saves its partial manifest")
	var stored []string
	for _, c := range pm.Chunks {
		if c.S3Key != "" && !c.UploadedAt.IsZero() {
			stored = append(stored, prefix+"/"+c.S3Key)
		}
	}
	require.NotEmpty(t, stored, "the interrupted run recorded a stored chunk")

	var (
		mu     sync.Mutex
		denied []string
		resent []string
	)
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "/shard-") && !strings.Contains(r.URL.Path, "/files/") {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodHead, http.MethodGet:
			denied = append(denied, r.Method+" "+r.URL.Path)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
					`<Message>cargoship-test 2270: the writer's role reads only its manifests</Message></Error>`))
			}
			return true
		case http.MethodPut:
			for _, key := range stored {
				if strings.HasSuffix(r.URL.Path, "/"+key) {
					resent = append(resent, key)
				}
			}
		}
		return false
	})
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)

	out, err := runResumeCmd(t, id)
	mu.Lock()
	refused, sent := append([]string(nil), denied...), append([]string(nil), resent...)
	mu.Unlock()
	t.Logf("data reads the role refused: %v", refused)
	require.NoError(t, err, "a write-only role's resume must complete\n%s", out)
	assert.Empty(t, sent, "the stored chunk is skipped, not sent again")

	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err, out)
	require.Len(t, m.Files, interruptedFiles)
	named := map[string]bool{}
	for _, c := range m.Chunks {
		named[prefix+"/"+c.S3Key] = true
	}
	for key := range named {
		_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		assert.NoError(t, err, "the final manifest names %s, which must be stored", key)
	}
	for _, key := range stored {
		assert.True(t, named[key], "the final manifest keeps the stored chunk %s, which the resume skipped", key)
	}

	// Restored with a role that may read the data.
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	dest := t.TempDir()
	rout, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, dest, "--region", testRegion, "--all")
	require.NoError(t, err, rout)
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	require.Len(t, entries, interruptedFiles)
	for _, ent := range entries {
		want, err := os.ReadFile(filepath.Join(src, ent.Name()))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(dest, ent.Name()))
		require.NoError(t, err, "restore %s", ent.Name())
		require.True(t, bytes.Equal(want, got), "restored %s differs", ent.Name())
	}
}
