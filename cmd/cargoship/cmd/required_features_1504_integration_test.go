//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// putRawManifest stores raw, gzipped, as upload id's manifest under prefix.
func (e *uploadEmulator) putRawManifest(t *testing.T, prefix, id string, raw map[string]any) {
	t.Helper()
	data, err := json.Marshal(raw)
	require.NoError(t, err)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err = zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(prefix + "/uploads/" + id + "/" + manifest.ManifestFileNameGZ), Body: bytes.NewReader(buf.Bytes())})
	require.NoError(t, err)
}

// withAddedName returns raw with name appended to its list field.
func withAddedName(raw map[string]any, field, name string) map[string]any {
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		out[k] = v
	}
	list, _ := raw[field].([]any)
	out[field] = append(append([]any(nil), list...), name)
	return out
}

// TestReaders_RefuseAnUnknownRequiredFeature pins #1504: a reader checked only
// the manifest's major format version and ignored its features, so a manifest
// using a feature this cargoship doesn't know, one that changes how it must be
// read, was read anyway, possibly wrongly. A manifest now lists the features a
// reader must understand in required_features, and a reader refuses a name
// there it doesn't know ("this archive needs a newer cargoship", exit 1). An
// unknown name in format_features is still ignored.
func TestReaders_RefuseAnUnknownRequiredFeature(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1504 a\n", "d/b.txt": "cargoship-test 1504 b\n"})
	const prefix = "features-1504"
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	require.True(t, ms[0].IsDirectUpload(), "a small upload is direct")
	id := ms[0].UploadID
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	raw := e.rawManifest(t, prefix, id)

	readers := []struct {
		name string
		cmd  func() *cobra.Command
		args func(t *testing.T) []string // a fresh destination each run
	}{
		{"info", NewInfoCmd, func(*testing.T) []string { return []string{url} }},
		{"list", NewListCmd, func(*testing.T) []string { return []string{url} }},
		{"verify", NewVerifyCmd, func(*testing.T) []string { return []string{url} }},
		{"restore", NewRestoreCmd, func(t *testing.T) []string { return []string{url, t.TempDir(), "--all"} }},
		{"download", NewDownloadCmd, func(t *testing.T) []string { return []string{url, t.TempDir()} }},
	}

	t.Run("an upload lists the features a reader needs", func(t *testing.T) {
		assert.Equal(t, "2.3", raw["version"])
		assert.Contains(t, raw["required_features"], "direct")
		assert.Contains(t, raw["format_features"], "direct")
	})

	t.Run("an unknown format feature is ignored", func(t *testing.T) {
		e.putRawManifest(t, prefix, id, withAddedName(raw, "format_features", "cargoship-test-future-hint"))
		for _, r := range readers {
			out, err := runOut(t, r.cmd(), append(r.args(t), "--region", testRegion)...)
			assert.NoError(t, err, "%s: %s", r.name, out)
		}
	})

	t.Run("a chunked upload with frames requires frames", func(t *testing.T) {
		// #1627: 64KiB is the smallest frame size, so 81 KB a file for frames.
		body := strings.Repeat("cargoship-test 1504 framed\n", 3000)
		src := writeSourceTree(t, map[string]string{"a.txt": body, "b.txt": body, "c.txt": body})
		const prefix = "framed-1504"
		out, err := e.upload(t, src, prefix, "--direct-upload=false", "--frame-size", "64KiB")
		require.NoError(t, err, out)
		ms := e.manifestsUnder(t, prefix)
		require.Len(t, ms, 1)
		assert.Equal(t, []string{manifest.FormatFeatureFrames, manifest.FormatFeatureFloor}, ms[0].RequiredFeatures,
			"frames, and the format floor every manifest requires (#3166)")
	})

	t.Run("an encrypted manifest requires encrypted-manifest", func(t *testing.T) {
		const prefix = "sealed-1504"
		out, err := e.upload(t, src, prefix, "--kms-key-id", e.newKey(t), "--encrypt-manifest")
		require.NoError(t, err, out)
		id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
		m, err := manifest.DownloadFromS3WithDecryption(context.Background(), e.s3, e.kms, e.bucket, prefix, id)
		require.NoError(t, err)
		assert.Contains(t, m.RequiredFeatures, manifest.FormatFeatureEncryptedManifest)
		assert.Contains(t, m.FormatFeatures, manifest.FormatFeatureEncryptedManifest)
	})

	t.Run("an unknown required feature is refused", func(t *testing.T) {
		e.putRawManifest(t, prefix, id, withAddedName(raw, "required_features", "cargoship-test-future-layout"))
		for _, r := range readers {
			out, err := runOut(t, r.cmd(), append(r.args(t), "--region", testRegion)...)
			if !assert.Error(t, err, "%s read a manifest that needs a newer cargoship: %s", r.name, out) {
				continue
			}
			assert.Equal(t, ExitError, ExitCode(err), r.name)
			assert.Contains(t, err.Error(), "this archive needs a newer cargoship", r.name)
			assert.Contains(t, err.Error(), "cargoship-test-future-layout", r.name)
		}
	})
}
