//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestCreateUpload_ResumeRefusesAPlaintextPartialBesideAnEncryptedOne pins
// the #2403 review's item 1. `create upload --resume` read only the
// plaintext partial manifest, and asked about an encrypted one only when
// there was none. So a plaintext partial planted beside an --encrypt-manifest
// upload's encrypted one, recording no encryption, resumed the upload
// unencrypted: it wrote a plaintext manifest naming every file and stored
// the chunks again under the bucket's default encryption, over the ones
// stored under the upload's key. An upload with an encrypted partial manifest
// is resumed as one started with --encrypt-manifest, whatever is beside it.
func TestCreateUpload_ResumeRefusesAPlaintextPartialBesideAnEncryptedOne(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := interruptedSource(t)
	abs, err := filepath.Abs(src)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		// args are create upload's resume flags for upload id.
		args func(id string) []string
		// source is the source the plant records; "" for none.
		source string
		// refused checks the refusal of upload id under prefix.
		refused func(t *testing.T, err error, prefix, id string)
	}{
		{name: "named by --upload-id", args: func(id string) []string { return []string{"--resume", "--upload-id", id} },
			refused: func(t *testing.T, err error, prefix, id string) {
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, "--encrypt-manifest")
				assert.ErrorContains(t, err, "cargoship resume "+id)
				assert.ErrorContains(t, err, manifest.UploadKey(prefix, id, manifest.PartialEncryptedManifestFileNameGZ))
				assert.ErrorContains(t, err, "plaintext partial manifest beside it ("+manifest.PartialManifestFileNameGZ+
					") is not read", "the refusal names the plaintext partial it doesn't trust")
			}},
		// The plant records the source, but the auto-detection takes an
		// upload with an encrypted partial manifest for an encrypted one,
		// whatever is beside it, and doesn't choose it. It refused before
		// the fix too: this pins it.
		{name: "auto-detected", args: func(string) []string { return []string{"--resume"} }, source: abs,
			refused: func(t *testing.T, err error, _, id string) {
				assert.ErrorContains(t, err, "with an encrypted manifest (--encrypt-manifest), "+id)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("create-resume-beside-2364-%d", time.Now().UnixNano())
			id := e.partialOnlyUpload(t, src, prefix, func(cfg *pipeline.PipelineConfig) {
				cfg.KMSKeyID, cfg.EncryptManifest, cfg.KMSClient = key, true, e.kms
			})
			plant := &manifest.Manifest{UploadID: id, Bucket: e.bucket, Prefix: prefix, SourcePath: tc.source}
			data, err := plant.ToJSONCompressed()
			require.NoError(t, err)
			_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ)), Body: bytes.NewReader(data)})
			require.NoError(t, err)
			before := e.chunkEncryption(t, prefix, id)

			out, err := e.createUpload(t, append([]string{src, "--prefix", prefix}, tc.args(id)...)...)
			require.Error(t, err, "a plaintext partial manifest beside an encrypted one must not resume the upload "+
				"unencrypted: %s", out)
			tc.refused(t, err, prefix, id)
			for _, k := range e.keys(t, prefix) {
				assert.False(t, strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ), "no plaintext manifest is written: %s", k)
			}
			assert.Equal(t, before, e.chunkEncryption(t, prefix, id), "no chunk is stored again")
		})
	}
}
