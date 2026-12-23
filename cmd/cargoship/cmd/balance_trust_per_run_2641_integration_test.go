//go:build integration

package cmd

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// chunked2641 uploads n files of size random bytes under name, packed into
// chunks over 4 shards, with args, and returns the upload's manifest.
func (e *uploadEmulator) chunked2641(t *testing.T, name string, n, size int, args ...string) *manifest.Manifest {
	t.Helper()
	src := t.TempDir()
	for i := range n {
		buf := make([]byte, size)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	out, err := e.upload(t, src, name, append([]string{"--direct-upload=false", "--shard-count", "4"}, args...)...)
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, name)
	require.Len(t, ms, 1)
	return ms[0]
}

// defaultKMS2641 makes key the bucket's default encryption.
func (e *uploadEmulator) defaultKMS2641(t *testing.T, key string) {
	t.Helper()
	_, err := e.s3.PutBucketEncryption(context.Background(), &s3.PutBucketEncryptionInput{Bucket: aws.String(e.bucket),
		ServerSideEncryptionConfiguration: &s3types.ServerSideEncryptionConfiguration{Rules: []s3types.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &s3types.ServerSideEncryptionByDefault{
				SSEAlgorithm: s3types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(key)}}}}})
	require.NoError(t, err)
}

// chunkSSE2641 returns how the object at key is stored: its SSE algorithm,
// and its KMS key.
func (e *uploadEmulator) chunkSSE2641(t *testing.T, key string) (algorithm, kmsKey string) {
	t.Helper()
	h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	return string(h.ServerSideEncryption), aws.ToString(h.SSEKMSKeyId)
}

// TestBalance_AFlagThatTrustsNothingChangesNothing pins the #2641 review,
// round 4, 3: --trust-plaintext-manifest refused every --execute over data
// under a KMS key, whether or not it let a manifest through, so a genuine
// upload under the bucket's default KMS key, which balance stores its new
// chunks under, was refused with "a read refuses" its manifest, which a
// read doesn't. A flag's effect is per run: the run balances it as without
// the flag, its new chunks and its manifest under the bucket's key.
//
// Round 7, 1: and --trust-manifest-key naming the upload's key, which a
// run lets nothing through either, is as without the flag, a dry run too.
func TestBalance_AFlagThatTrustsNothingChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		flag func(key string) []string
	}{
		{"--trust-plaintext-manifest", func(string) []string { return []string{"--trust-plaintext-manifest"} }},
		{"--trust-manifest-key naming its key", func(key string) []string { return []string{"--trust-manifest-key", key} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			key := e.newKey(t)
			e.defaultKMS2641(t, key)
			const prefix = "balance2641pass"
			m := e.chunked2641(t, prefix, 12, 2048)
			require.Nil(t, m.Encryption, "the test needs an upload whose manifest records no key, which #903 balances")
			alg, under := e.manifestSSE2614(t, prefix, m.UploadID)
			require.Equal(t, "aws:kms", alg, "the bucket stores it under its default key")
			require.Equal(t, key, under)

			out, err := e.balance(t, prefix, m.UploadID, nil, append([]string{"--dry-run"}, tc.flag(key)...)...)
			t.Log(out)
			require.NoError(t, err, "a dry run with nothing for the flag to let through:\n%s", out)
			assert.NotContains(t, out, "would be REFUSED")
			assert.NotContains(t, out, "would refuse")
			out, err = e.balance(t, prefix, m.UploadID, nil, append([]string{"--execute", "--yes", "--threshold", "1.01"},
				tc.flag(key)...)...)
			t.Log(out)
			require.NoError(t, err, "nothing for the flag to let through, so nothing for it to refuse:\n%s", out)
			assert.NotContains(t, out, "trusted on request")
			assert.NotContains(t, out, "No files to move", "the test needs a balance that moves files")
			got, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, m.UploadID)
			require.NoError(t, err)
			for _, c := range got.Chunks {
				alg, under := e.chunkSSE2641(t, manifest.ResolveObjectKey(got.Prefix, got.Bucket, c.S3Key))
				assert.Equal(t, "aws:kms", alg, "chunk %s", c.S3Key)
				assert.Equal(t, key, under, "chunk %s is under the key", c.S3Key)
			}
			alg, under = e.manifestSSE2614(t, prefix, m.UploadID)
			assert.Equal(t, "aws:kms", alg)
			assert.Equal(t, key, under, "the manifest is stored as the bucket stores it")
		})
	}
}

// TestBalance_ATrustedRunStoresTheManifestAsItWasStored pins the #2641
// review, round 4, principle: what a run the flag let a manifest through
// stores of it is stored as that manifest was stored, so a read without the
// flag refuses it after as before. A version on a parent a read refuses, all
// of whose data is outside KMS, was balanced with --trust-plaintext-manifest,
// and its manifest stored as the bucket stores objects by default, under its
// KMS key since: a manifest a read took as genuine only on request, stored as
// CargoShip stores a genuine one.
//
// Round 6, 3: the run stored the manifest as it was, outside KMS, and wrote
// its new chunks as the bucket stores objects by default, under that key:
// every read after, and a balance without the flag, refused the upload, for
// data under a key its manifest isn't stored under. --execute refuses such a
// run now, exit 1, with nothing changed, and names the bucket's default; a
// dry run says it would. With the bucket's default SSE-S3, the run balances
// it, and stores the manifest as it was.
func TestBalance_ATrustedRunStoresTheManifestAsItWasStored(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "balance2641asread"
	files := map[string]string{"old.txt": "cargoship-test 2641 as read old\n"}
	src := writeSourceTree(t, files)
	store := func(args ...string) string {
		t.Helper()
		known := uploadIDs(e.keys(t, prefix), prefix)
		out, err := e.upload(t, src, prefix, append([]string{"--direct-upload=false", "--shard-count", "4"}, args...)...)
		require.NoError(t, err, out)
		return e.newUploadID(t, prefix, known...)
	}
	parent := store()
	for i := range 12 {
		name := fmt.Sprintf("f%03d.dat", i)
		files[name] = fmt.Sprintf("cargoship-test 2641 as read %d %s\n", i, time.Now())
		touchFile(t, src, name, files[name], time.Now().Add(-time.Hour))
	}
	child := store("--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, parent))
	// The parent's manifest stored again recording its data under a key it
	// isn't under, which a read refuses.
	pm, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, parent)
	require.NoError(t, err)
	pm.Encryption = &manifest.EncryptionMetadata{DataKMSKeyID: e.newKey(t)}
	e.storeOutsideKMS2614(t, pm)
	out, err := e.balance(t, prefix, child, nil, "--dry-run", "--threshold", "1.01")
	require.Error(t, err, "the test needs a parent a read refuses:\n%s", out)
	key := e.newKey(t)
	e.defaultKMS2641(t, key)
	alg, _ := e.manifestSSE2614(t, prefix, child)
	require.NotEqual(t, "aws:kms", alg, "the test needs the manifest stored outside KMS")

	before, etag := e.keys(t, prefix), e.manifestETag2641(t, prefix, child)
	out, err = e.balance(t, prefix, child, nil, "--dry-run", "--threshold", "1.01", "--trust-plaintext-manifest")
	t.Log(out)
	require.Error(t, err, "a dry run says --execute would be refused:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "⛔ This balance --execute would be REFUSED: refusing to balance "+child)
	assert.Contains(t, out, "SSE-KMS under "+key)
	out, err = e.balance(t, prefix, child, nil, "--execute", "--yes", "--threshold", "1.01",
		"--trust-plaintext-manifest")
	t.Log(out)
	require.Error(t, err, "its new chunks would be under the bucket's key, and its manifest outside it:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "refusing to balance "+child+", so nothing was changed")
	assert.ErrorContains(t, err, "writes its new chunks as the bucket stores objects by default, SSE-KMS under "+key)
	assert.Equal(t, before, e.keys(t, prefix), "nothing written or deleted")
	assert.Equal(t, etag, e.manifestETag2641(t, prefix, child), "the manifest is as it was")

	// With the bucket's default SSE-S3, the new chunks are stored as the
	// manifest is.
	e.defaultSSES32641(t)
	out, err = e.balance(t, prefix, child, nil, "--execute", "--yes", "--threshold", "1.01",
		"--trust-plaintext-manifest")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "trusted on request")
	assert.NotContains(t, out, "No files to move", "the test needs a balance that moves files")
	after, _ := e.manifestSSE2614(t, prefix, child)
	assert.Equal(t, alg, after, "stored as it was")
	out, err = e.balance(t, prefix, child, nil, "--dry-run", "--threshold", "1.01")
	assert.Error(t, err, "a read without the flag refuses it as before:\n%s", out)
}

// manifestETag2641 is the ETag of the stored manifest of upload id at
// prefix, as manifestETag, which only a unix build has.
func (e *uploadEmulator) manifestETag2641(t *testing.T, prefix, id string) string {
	t.Helper()
	head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	return aws.ToString(head.ETag)
}

// defaultSSES32641 makes SSE-S3 the bucket's default encryption.
func (e *uploadEmulator) defaultSSES32641(t *testing.T) {
	t.Helper()
	_, err := e.s3.PutBucketEncryption(context.Background(), &s3.PutBucketEncryptionInput{Bucket: aws.String(e.bucket),
		ServerSideEncryptionConfiguration: &s3types.ServerSideEncryptionConfiguration{Rules: []s3types.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &s3types.ServerSideEncryptionByDefault{
				SSEAlgorithm: s3types.ServerSideEncryptionAes256}}}}})
	require.NoError(t, err)
}

// TestBalance_RefusesToMoveChunksOutOfAKey pins the #2641 review, round 4,
// 4: the guard judges an upload by its first few objects, and balance
// --execute rewrites every chunk it moves files out of as the bucket stores
// objects by default, and deletes those it vacates. An upload whose first
// chunks are outside KMS and a later one under a key, as a resume before
// v0.51.0 that added the key left one (#1527), passed the guard on its first
// ones, and the chunk under the key was rewritten outside it, silently.
// Balance HEADs each chunk it moves files out of first, and refuses, exit 1,
// with nothing changed; a dry run says it would.
func TestBalance_RefusesToMoveChunksOutOfAKey(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "balance2641chunks"
	// Three chunks of a file each, which the guard judges the upload by, and
	// a fourth of nine smaller files, which balance moves files out of.
	src := t.TempDir()
	for i := range 12 {
		buf := make([]byte, 512<<10)
		if i < 3 {
			buf = make([]byte, 3<<20)
		}
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	out, err := e.createUpload(t, src, "--prefix", prefix, "--chunk-size-mb", "5")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	// #2784: the guard judges the upload by the first chunks its manifest
	// names, which are in the order their uploads completed, and that isn't
	// fixed: in CI the chunk balance moves files out of finished third, and
	// was among them. So the chunks it moves files out of are put last, as
	// an upload whose small files finish last stores them.
	e.putChunksLast2784(t, prefix, ms[0].UploadID, balanceSources2784(ctx, t, ms[0]))
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	sources := balanceSources2784(ctx, t, m)
	// The first three chunks, which the guard judges the upload by, stay
	// outside KMS; a later one balance moves files out of goes under a key.
	at := slices.IndexFunc(m.Chunks, func(c manifest.ChunkEntry) bool { return slices.Contains(sources, c.S3Key) })
	for i := range m.Chunks[min(3, len(m.Chunks)):] {
		if slices.Contains(sources, m.Chunks[3+i].S3Key) {
			at = 3 + i
		}
	}
	t.Logf("%d chunks, moving files out of %v", len(m.Chunks), sources)
	require.GreaterOrEqual(t, at, 3, "the test needs a chunk balance moves files out of past the guard's samples")
	key := e.newKey(t)
	chunk := manifest.ResolveObjectKey(m.Prefix, m.Bucket, m.Chunks[at].S3Key)
	_, err = e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(chunk),
		CopySource: aws.String(e.bucket + "/" + chunk), ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
		SSEKMSKeyId: aws.String(key), MetadataDirective: s3types.MetadataDirectiveCopy})
	require.NoError(t, err)
	before := e.keys(t, prefix)

	// The #2641 review, round 5, B3: a dry run says so, exit 1, as it
	// does each other refusal of --execute.
	out, err = e.balance(t, prefix, m.UploadID, nil, "--dry-run", "--threshold", "1.01")
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, out, "--execute would refuse")
	assert.Contains(t, out, "⛔ This balance --execute would be REFUSED: refusing to balance")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+chunk)
	assert.ElementsMatch(t, before, e.keys(t, prefix), "the dry run writes nothing")

	out, err = e.balance(t, prefix, m.UploadID, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out)
	require.Error(t, err, "balance must not move the chunk out of the key:\n%s", out)
	assert.Equal(t, 1, ExitCode(err))
	assert.ErrorContains(t, err, "so the files would be moved out of that key")
	assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+chunk)
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is written or deleted")
	alg, under := e.chunkSSE2641(t, chunk)
	assert.Equal(t, "aws:kms", alg)
	assert.Equal(t, key, under, "the chunk is still under the key")
}

// balanceSources2784 returns the keys of the chunks a balance of m at a
// threshold of 1.01 moves files out of.
func balanceSources2784(ctx context.Context, t *testing.T, m *manifest.Manifest) []string {
	t.Helper()
	plan, err := pipeline.RebalanceShards(ctx, m, &pipeline.RebalanceConfig{ImbalanceThreshold: 1.01, DryRun: true})
	require.NoError(t, err)
	require.NotNil(t, plan.Plan, "the test needs a balance that moves files")
	var sources []string
	for _, mv := range plan.Plan.Moves {
		sources = append(sources, mv.File.S3Key)
	}
	return sources
}

// putChunksLast2784 stores the manifest of upload id under prefix again with
// the chunks whose keys are in last after the others, each in the order it
// had (#2784). Its numbers are kept as they are written (json.Number).
func (e *uploadEmulator) putChunksLast2784(t *testing.T, prefix, id string, last []string) {
	t.Helper()
	obj, err := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(prefix + "/uploads/" + id + "/" + manifest.ManifestFileNameGZ)})
	require.NoError(t, err)
	defer func() { _ = obj.Body.Close() }()
	zr, err := gzip.NewReader(obj.Body)
	require.NoError(t, err)
	dec := json.NewDecoder(zr)
	dec.UseNumber()
	var raw map[string]any
	require.NoError(t, dec.Decode(&raw))
	chunks, ok := raw["chunks"].([]any)
	require.True(t, ok, "the manifest names its chunks")
	isLast := func(c any) bool {
		key, _ := c.(map[string]any)["s3_key"].(string)
		return slices.Contains(last, key)
	}
	moved := append(slices.DeleteFunc(slices.Clone(chunks), isLast),
		slices.DeleteFunc(slices.Clone(chunks), func(c any) bool { return !isLast(c) })...)
	require.Len(t, moved, len(chunks))
	raw["chunks"] = moved
	e.putRawManifest(t, prefix, id, raw)
}
