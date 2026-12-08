//go:build integration

package cmd

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// heldUnder returns the data objects stored under upload id at prefix, and
// the bytes of the files they hold, each copy counted.
func (e *uploadEmulator) heldUnder(t *testing.T, prefix, id string) (objects, bytesHeld int64) {
	t.Helper()
	ctx := context.Background()
	pager := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket),
		Prefix: aws.String(manifest.UploadKey(prefix, id, ""))})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		require.NoError(t, err)
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			if !strings.Contains(key, "/chunk-") {
				continue
			}
			objects++
			out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, err)
			raw, err := io.ReadAll(out.Body)
			_ = out.Body.Close()
			require.NoError(t, err)
			var r io.Reader = bytes.NewReader(raw)
			if strings.HasSuffix(key, ".zst") {
				dec, err := zstd.NewReader(r)
				require.NoError(t, err)
				r = dec
				defer dec.Close()
			}
			tr := tar.NewReader(r)
			for {
				hdr, err := tr.Next()
				if err == io.EOF {
					break
				}
				require.NoError(t, err, "chunk %s", key)
				if hdr.Typeflag == tar.TypeReg && hdr.Name != ".padding" {
					bytesHeld += hdr.Size
				}
			}
		}
	}
	return objects, bytesHeld
}

// TestResumes_AStoredFileDeletedRecordWhatS3Holds pins #1959's budget record.
// A file the interrupted upload stored was deleted before the resume. Its
// entry kept the stored chunk in the final manifest, and the chunk's other
// files were stored again in new chunks, so S3 held them twice, in one more
// object than the ledger recorded, while the ledger counted the deleted file
// and each other one once. The resume now leaves the file and the chunk out,
// and deletes the chunk, so what each resume records, bytes and objects, is
// what S3 holds under the upload.
//
// #1959 review round 1, M8: with the delete refused, the chunk stays, and
// each resume records it too.
func TestResumes_AStoredFileDeletedRecordWhatS3Holds(t *testing.T) {
	type resumeCase struct {
		name           string
		resume         func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
		deletesRefused bool
	}
	var cases []resumeCase
	for _, rc := range []resumeCase{
		{name: "cargoship resume", resume: func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{name: "upload --resume", resume: func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--project", "delproj")
		}},
		{name: "create upload --resume", resume: func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id, "--project", "delproj")
		}},
	} {
		refused := rc
		refused.name, refused.deletesRefused = rc.name+", the delete refused", true
		cases = append(cases, rc, refused)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resume-1959-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "delproj")
			runBudgetCmd(t, "set", "delproj", "--volume", "1")

			partial, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			var deleted string
			for _, fe := range partial.Files {
				if fe.S3Key != "" {
					deleted = filepath.Base(fe.Path)
					break
				}
			}
			require.NotEmpty(t, deleted, "the interrupted upload must have stored a file")
			require.NoError(t, os.Remove(filepath.Join(src, deleted)))
			if tc.deletesRefused {
				// As a policy that denies s3:DeleteObject answers.
				proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
						return false
					}
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
						`<Message>Access Denied (cargoship-test 1959)</Message></Error>`))
					return true
				})
				cargoconfig.ClearGlobalCache()
				t.Cleanup(cargoconfig.ClearGlobalCache)
			}

			out, err := tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			assert.Len(t, m.Files, interruptedFiles-1, "the version lists the files of the source")

			objects, held := e.heldUnder(t, prefix, id)
			if tc.deletesRefused {
				assert.Equal(t, int64(len(m.Chunks)+1), objects, "the chunk that held the deleted file stays")
			} else {
				assert.Equal(t, int64(len(m.Chunks)), objects, "the chunk that held the deleted file is deleted")
			}
			var raw, recorded int64
			for _, en := range ledgerEntriesOf(t, id) {
				raw += en.RawBytes
				recorded += en.Objects
			}
			assert.Equal(t, held, raw, "the bytes the ledger records are those S3 holds")
			assert.Equal(t, objects, recorded, "the objects the ledger records are those S3 holds")
		})
	}
}
