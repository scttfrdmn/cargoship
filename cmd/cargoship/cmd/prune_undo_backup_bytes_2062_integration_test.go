//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// withUnknownField2062 is gz, a compressed manifest, with a field this
// release doesn't know, as a later release stores one: bytes this release's
// encoding of the manifest doesn't give back.
func withUnknownField2062(t *testing.T, gz []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	require.NoError(t, err)
	j, err := io.ReadAll(zr)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(j, []byte("{")))
	j = append([]byte(`{"cargoship_test_2062":"a field a later release stores, which this one doesn't know",`), j[1:]...)
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	_, err = zw.Write(j)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return b.Bytes()
}

// undoProxy2062 fronts the emulator for the commands the test runs through
// the CLI (AWS_ENDPOINT_URL). Once a prune's copy of a manifest to its
// backup is answered, it stores rewrite at rewriteKey, once, as another
// command storing another manifest of that version, so the prune undoes its
// compaction. It refuses (403) each request refuse picks. *hookErr is the
// rewrite's error.
func undoProxy2062(t *testing.T, e *uploadEmulator, rewriteKey string, rewrite []byte, refuse func(*http.Request) bool,
	hookErr *error) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse(r) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
				`<Message>cargoship-test #2062</Message></Error>`)
			return
		}
		rp.ServeHTTP(w, r)
		if isBackupCopy(r) {
			once.Do(func() {
				_, *hookErr = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(rewriteKey), Body: bytes.NewReader(rewrite)})
			})
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// isBackupRequest2062 picks each request of method for a compaction's
// backup.
func isBackupRequest2062(method string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == method && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
	}
}

// TestPrune_AnUndoIsItsBackupByteForByte pins #2062. A write-only writer has
// v1, v2 and v3. A `cargoship balance --execute` of a later release rewrote
// v3, storing its manifest in bytes this release doesn't encode it in, with
// a field this one doesn't know, and a cycle within the entry's age
// recorded it. A `dataset prune --keep-last 1` compacted v3, and v2's
// manifest was rewritten meanwhile, so the prune undid the compaction, and
// S3 refused the delete of its backup, which is kept.
//
// The undo stored v3's manifest as this release encodes it, not the backup's
// bytes: it was another size than the backup, and the writer, which judges a
// manifest at the backup's size a copy of it, not a compaction (#2057), took
// the undo for the compaction of the manifest it recorded. Once v2 was
// deleted, the cycle reported no change, on a dataset that didn't restore.
// The undo is now the backup's bytes, so it is of the backup's size and
// ETag, and the cycle uploads a full version.
func TestPrune_AnUndoIsItsBackupByteForByte(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, want, _ := writeOnlyPackedWriter(t, e)
	src := p.sourcePath
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v2 := res.Result.UploadID
	want["b.dat"], want["c.dat"] = randomText(t, 5<<20+1<<19), randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	v3 := res.Result.UploadID

	out, err := e.balance(t, p.prefix, v3, nil, "--execute")
	require.NoError(t, err, out)
	key := p.prefix + "/uploads/" + v3 + "/" + manifest.ManifestFileNameGZ
	e.putObject(t, key, string(withUnknownField2062(t, e.object(t, key))))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	require.Equal(t, []string{v3}, rewritesOf(t, p), "a cycle within the entry's age recorded the balance")

	v2Key := p.prefix + "/uploads/" + v2 + "/" + manifest.ManifestFileNameGZ
	var hookErr error
	undoProxy2062(t, e, v2Key, withUnknownField2062(t, e.object(t, v2Key)), isBackupRequest2062(http.MethodDelete), &hookErr)
	vs := deletionTestVersions(t, e, p.prefix)
	require.NotEmpty(t, vs)
	out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+p.prefix, "--dataset-id", vs[0].DatasetID,
		"--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, hookErr, "the rewrite of v2's manifest during the compaction")
	require.Error(t, err, out)
	require.Contains(t, err.Error(), "so the compaction is undone")
	bak := key + preCompactBackupSuffix
	require.Contains(t, e.keysUnder(t, p.prefix, v3), bak, "S3 refused the backup's delete, so it is kept")

	assert.Equal(t, len(e.object(t, bak)), len(e.object(t, key)), "the undo is of the backup's size")
	assert.Equal(t, etagOf(t, e, bak), etagOf(t, e, key), "the undo is of the backup's ETag")
	assert.True(t, bytes.Equal(e.object(t, bak), e.object(t, key)), "the undo is the backup, byte for byte")
	assertDeleteSeen2051(t, e, p, want, v2)
}

// TestPrune_AnUndoWhoseBackupCantBeReadIsTheManifestRead pins #2062's
// fallback: when the backup of a compaction prune undoes can't be read (S3
// refuses its GET), nothing of a write of its bytes is sent, and the undo is
// the manifest prune read, as this release encodes it, as before. The prune
// says so, and that the undo may then be another size than the backup.
func TestPrune_AnUndoWhoseBackupCantBeReadIsTheManifestRead(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-undo-unread-2062"
	want, kept, pruned, dataset := compactionRaceDataset(t, e, prefix, 1)
	ancestor := manifest.UploadKey(prefix, pruned, manifest.ManifestFileNameGZ)
	var hookErr error
	undoProxy2062(t, e, ancestor, withUnknownField2062(t, e.object(t, ancestor)), isBackupRequest2062(http.MethodGet),
		&hookErr)
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
		"--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, hookErr, "the rewrite of the version it builds on during the compaction")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "so the compaction is undone")
	assert.Contains(t, out, "Warning: the undo of the compaction of "+kept+" falls back to storing the re-encoding "+
		"of the manifest prune read, as this release encodes it, not the bytes of its backup")
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, kept)
	require.NoError(t, err)
	assert.Equal(t, pruned, m.PreviousManifestID, "the undo: the kept version builds on the first as before")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
