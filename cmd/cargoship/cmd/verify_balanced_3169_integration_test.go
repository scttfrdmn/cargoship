//go:build integration

package cmd

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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

// storeChunk3169 stores hdrs, data as the tar chunk object at key, zstd
// compressed for a .zst key, and returns the stored bytes.
func (e *uploadEmulator) storeChunk3169(t *testing.T, key string, hdrs []*tar.Header, data map[string][]byte) []byte {
	t.Helper()
	var tarred bytes.Buffer
	tw := tar.NewWriter(&tarred)
	for _, h := range hdrs {
		require.NoError(t, tw.WriteHeader(h))
		_, err := tw.Write(data[h.Name])
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	body := tarred.Bytes()
	if strings.HasSuffix(key, ".zst") {
		enc, err := zstd.NewWriter(nil)
		require.NoError(t, err)
		body = enc.EncodeAll(body, nil)
		require.NoError(t, enc.Close())
	}
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader(body)})
	require.NoError(t, err)
	return body
}

// TestVerifyDeep_3169FailsWhatABalanceThisReleaseWroteNoLongerHolds pins
// what #3169 keeps. It removed verify --deep's check of the files a balance
// from v0.31.0 to v0.51.1 moved (#1940), which judged only an entry that
// names a chunk-rebalance chunk and records no origin: a balance of this
// release records each moved file's origin (RebalancedFrom), so the check
// never judged what it writes. What verify --deep does judge of such an
// upload is kept: a moved file whose bytes aren't its own fails it by its
// per-file checksum, though the chunk's digest is recorded again to match,
// and a moved file's chunk replaced fails it by the chunk's digest, with no
// per-file checksums. Restore fails such a file too, loudly.
func TestVerifyDeep_3169FailsWhatABalanceThisReleaseWroteNoLongerHolds(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string // the sync's
		// restamp records the damaged chunk's digest in the manifest, so
		// only the file's own checksum can catch it.
		restamp bool
		want    string // what verify --deep says
		restore string // what restore's failure says
	}{
		{name: "a moved file's bytes replaced, its chunk's digest recorded again", restamp: true,
			want: "CORRUPTED: expected ", restore: "checksum mismatch for "},
		{name: "a moved file's chunk replaced, with no per-file checksums", args: []string{"--no-file-checksums"},
			want: "CORRUPTED: expected ", restore: "but the manifest records"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "verify-balanced-3169-" + fmt.Sprint(tc.restamp)
			want := map[string]string{}
			for _, name := range []string{"f000.dat", "f001.dat", "f002.dat", "f003.dat"} {
				want[name] = strings.Repeat("cargoship-test 3169 "+name+"\n", 512)
			}
			src := writeSourceTree(t, want)
			require.NoError(t, e.sync(t, src, prefix, append([]string{"--shard-count", "4"}, tc.args...)...))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 1)
			id := vs[0].UploadID
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

			out, err := runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
			require.NoError(t, err, out)
			requireMovedFiles(t, out)
			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.NoError(t, err, "a balance this release wrote verifies:\n%s", out)

			m := e.manifestOf(t, prefix, id)
			fi := -1
			for i := range m.Files {
				if f := &m.Files[i]; manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, f.S3Key) {
					require.NotEmpty(t, f.RebalancedFrom, "%s: a balance of this release records its origin", f.Path)
					fi = i
				}
			}
			require.GreaterOrEqual(t, fi, 0, "the balance moved a file into a chunk of its own: %+v", m.Files)
			f := m.Files[fi]
			key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, f.S3Key)
			hdrs, data := e.chunkMembers(t, key)
			require.Contains(t, data, f.Path, "its chunk holds it")
			data[f.Path] = bytes.Repeat([]byte("x"), len(data[f.Path])) // another file's bytes, its size
			body := e.storeChunk3169(t, key, hdrs, data)
			if tc.restamp {
				sum := sha256.Sum256(body)
				for i := range m.Chunks {
					if c := &m.Chunks[i]; manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key) == key {
						c.Checksum, c.CompressedSize, c.Frames = hex.EncodeToString(sum[:]), int64(len(body)), nil
					}
				}
				require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
			}

			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.Error(t, err, "verify --deep fails the damage:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, out, tc.want)
			assert.Contains(t, out, "❌ Deep verification FAIL")

			out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--all", "--region", testRegion)
			require.Error(t, err, "restore fails the damage:\n%s", out)
			assert.Contains(t, out+err.Error(), tc.restore)
		})
	}
}
