//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// storeDataUnder stores each object of upload id under prefix but its final
// manifests again, in place, under SSE-KMS key: what someone who may write to
// the bucket and use key can do to a version's data.
func (e *uploadEmulator) storeDataUnder(t *testing.T, prefix, id, key string) {
	t.Helper()
	from := prefix + "/uploads/" + id + "/"
	n := 0
	for _, k := range e.keys(t, prefix) {
		rest, ok := strings.CutPrefix(k, from)
		if !ok || isFinalManifestName(rest) {
			continue
		}
		_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			CopySource: aws.String(e.bucket + "/" + k), ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
			SSEKMSKeyId: aws.String(key), MetadataDirective: s3types.MetadataDirectiveCopy})
		require.NoError(t, err, "store %s under %s", k, key)
		n++
	}
	require.NotZero(t, n, "upload %s has data", id)
}

// syncUnder runs `cargoship sync src s3://bucket/prefix --kms-key-id key
// --encrypt-manifest ARGS...` in-process, after adding a file to src, and
// returns what it wrote.
func (e *uploadEmulator) syncUnder(t *testing.T, src, prefix, key string, args ...string) (string, error) {
	t.Helper()
	touchFile(t, src, fmt.Sprintf("f%d.txt", time.Now().UnixNano()), "cargoship-test 2363\n", time.Now().Add(-time.Hour))
	out, err := runOut(t, NewSyncCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion,
		"--kms-key-id", key, "--encrypt-manifest"}, args...)...)
	t.Log(out)
	return out, err
}

// assertRefusedUntrustedKey checks that err is a writer's refusal of upload
// id, sealed under other, which names key, the key it was judged against, and
// says to trust other only: trusting key, the writer's own, gets nothing past it.
func assertRefusedUntrustedKey(t *testing.T, err error, id, other, key string) {
	t.Helper()
	require.Error(t, err, "a writer must not build on a version sealed under a key it doesn't trust")
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "sync refused: ")
	assert.Contains(t, err.Error(), "upload "+id+"'s encrypted manifest")
	assert.Contains(t, err.Error(), other)
	assert.Contains(t, err.Error(), key)
	assert.Contains(t, err.Error(), "--trust-manifest-key "+other)
	assert.NotContains(t, err.Error(), "--trust-manifest-key "+key)
	assert.Contains(t, err.Error(), "tampered with")
}

// TestSync_RefusesToSealOverAVersionUnderAnUntrustedKey pins the #2363 review
// round 2's first finding, shape A, on the emulator. v1 is a plain sync; v2 a
// sync with --kms-key-id K --encrypt-manifest. Someone who may write to the
// bucket and use another key the writer may decrypt with resealed v2 under
// it, tombstoning b.txt, and stored v2's data again under it. The writer took
// that data for evidence of the key, and every sync under K built on v2: a
// version sealed under K over one sealed under the other key, which every read
// refuses. A writer now builds only on versions sealed under its own key or a
// key --trust-manifest-key names, whatever their data.
func TestSync_RefusesToSealOverAVersionUnderAnUntrustedKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "shapea2363"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2363 shape a, a\n",
		"b.txt": "cargoship-test 2363 shape a, b\n",
	})
	require.NoError(t, e.sync(t, src, prefix))
	plain := e.manifestsUnder(t, prefix)
	require.Len(t, plain, 1)
	v1 := plain[0]
	_, err := e.syncUnder(t, src, prefix, key)
	require.NoError(t, err)
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 1)
	v2 := vs[0]

	forged := *v2
	forged.DeletedPaths = append(append([]string(nil), v2.DeletedPaths...), pathOf(t, v1, "b.txt"))
	e.storeDataUnder(t, prefix, v2.UploadID, other)
	e.sealUnder(t, &forged, other)

	for _, args := range [][]string{nil, {"--trust-manifest-key", key}} {
		t.Run(fmt.Sprintf("with %v", args), func(t *testing.T) {
			_, err := e.syncUnder(t, src, prefix, key, args...)
			assertRefusedUntrustedKey(t, err, v2.UploadID, other, key)
			assert.Len(t, encryptedVersions(t, e, prefix), 1, "no version is built on it")
		})
	}
}

// TestSync_RefusesToBuildOnALinkToAnUntrustedKey pins the #2363 review round
// 2's first finding, shape B, on the emulator. v1 and v2 are syncs with
// --kms-key-id K --encrypt-manifest. Someone who may write to the bucket and
// use another key the writer may decrypt with resealed v1, the full version,
// under it, leaving b.txt out, and stored v1's data again under it. A version
// sealed under the writer's key was built on without its link to the one
// below, so the syncs went on, each counting a.txt unchanged: a.txt is read
// from v1, whose content the other key's holder chose. Every read refuses
// the v2 to v1 link, and said to trust K, the operator's own key, which let
// it through. The writer now refuses it, and trusting K gets nothing past it.
func TestSync_RefusesToBuildOnALinkToAnUntrustedKey(t *testing.T) {
	e := newUploadEmulator(t)
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "shapeb2363"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2363 shape b, a\n",
		"b.txt": "cargoship-test 2363 shape b, b\n",
	})
	_, err := e.syncUnder(t, src, prefix, key)
	require.NoError(t, err)
	_, err = e.syncUnder(t, src, prefix, key)
	require.NoError(t, err)
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]

	forged := *v1
	forged.Files = nil
	for _, f := range v1.Files {
		if filepath.Base(f.Path) != "b.txt" {
			forged.Files = append(forged.Files, f)
		}
	}
	require.Len(t, forged.Files, len(v1.Files)-1)
	e.storeDataUnder(t, prefix, v1.UploadID, other)
	e.sealUnder(t, &forged, other)

	for _, args := range [][]string{nil, {"--trust-manifest-key", key}} {
		t.Run(fmt.Sprintf("with %v", args), func(t *testing.T) {
			_, err := e.syncUnder(t, src, prefix, key, args...)
			assertRefusedUntrustedKey(t, err, v1.UploadID, other, key)
			assert.Contains(t, err.Error(), "upload "+v2.UploadID, "names the version above it too")
			assert.Len(t, encryptedVersions(t, e, prefix), 2, "no version is built on it")
		})
	}
}

// TestSync_TrustsTheOldKeyOnEachRunAfterAMove pins how a writer moves to a new
// key since the #2363 review round 2: the version it seals under the new key
// over one sealed under the old key is what someone planting a version
// writes, so it needs --trust-manifest-key OLD, on each run while a version
// sealed under the old key is in the chain it builds on. A full version
// under the new key (sync --force) builds on none.
func TestSync_TrustsTheOldKeyOnEachRunAfterAMove(t *testing.T) {
	e := newUploadEmulator(t)
	oldKey, newKey := e.newKey(t), e.newKey(t)
	const prefix = "move2363"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2363 move a\n"})
	_, err := e.syncUnder(t, src, prefix, oldKey)
	require.NoError(t, err)
	_, err = e.syncUnder(t, src, prefix, oldKey)
	require.NoError(t, err)
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)

	_, err = e.syncUnder(t, src, prefix, newKey)
	assertRefusedUntrustedKey(t, err, vs[1].UploadID, oldKey, newKey)
	out, err := e.syncUnder(t, src, prefix, newKey, "--trust-manifest-key", oldKey)
	require.NoError(t, err, out)
	assert.Contains(t, out, "trusted on request (--trust-manifest-key "+oldKey+")")
	assert.Len(t, encryptedVersions(t, e, prefix), 3)

	_, err = e.syncUnder(t, src, prefix, newKey)
	assertRefusedUntrustedKey(t, err, vs[1].UploadID, oldKey, newKey)
	out, err = e.syncUnder(t, src, prefix, newKey, "--trust-manifest-key", oldKey)
	require.NoError(t, err, out)
	out, err = e.syncUnder(t, src, prefix, newKey, "--force")
	require.NoError(t, err, out)
	out, err = e.syncUnder(t, src, prefix, newKey)
	require.NoError(t, err, "after a full version under the new key:\n%s", out)
	assert.NotContains(t, out, "trusted on request")
	assert.Len(t, encryptedVersions(t, e, prefix), 6)
}

// TestRunOneSync_RefusesALinkToAnUntrustedKeyAsTheCycleError pins shape B of
// the #2363 review round 2 for a ghostship cycle: it refuses, and the refusal
// is the cycle's error, which the heartbeat carries as its last_error, not a
// note.
func TestRunOneSync_RefusesALinkToAnUntrustedKeyAsTheCycleError(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key, other := e.newKey(t), e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2363 b2 a\n", "b.txt": "cargoship-test 2363 b2 b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w2363b", sourcePath: abs, region: testRegion,
		writerID: "w2363b", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin", trackDeletes: true,
		enc: syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: e.kms}}
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "c.txt", "cargoship-test 2363 b2 c\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	vs := encryptedVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	forged := *vs[0]
	e.storeDataUnder(t, p.prefix, vs[0].UploadID, other)
	e.sealUnder(t, &forged, other)
	require.NoError(t, os.WriteFile(filepath.Join(src, "d.txt"), []byte("cargoship-test 2363 b2 d\n"), 0o600))

	res, err := runOneSync(ctx, p)
	require.Error(t, err, "a cycle must not build on it")
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), other)
	assert.Contains(t, err.Error(), "tampered with")
	var ss fleet.SourceStatus
	recordCycleFailure(&ss, res, err)
	assert.False(t, ss.OK)
	assert.Contains(t, ss.LastError, other, "the heartbeat's error says so")
	assert.Empty(t, ss.Note)
	assert.Len(t, encryptedVersions(t, e, p.prefix), 2, "no version is built on it")
}

// TestResumes_PlanOnTheVersionTheyJudged pins the #2363 review round 2's
// fourth finding, and the read reuse of round 1, by the requests made of the
// version's manifest. judgeResumedVersion judges the encrypted manifest it
// read as read, not read again (round 1); and `cargoship resume` and
// `create upload --resume` worked out their plan and deletions on a read of
// the version made after that judgment (replanResume), which no guard
// judged. They plan on the version judged now.
func TestResumes_PlanOnTheVersionTheyJudged(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	const prefix = "judged2363"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2363 judged a\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	_, err = e.syncUnder(t, src, prefix, key)
	require.NoError(t, err)
	_, err = e.syncUnder(t, src, prefix, key)
	require.NoError(t, err)
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v2 := vs[1]
	touchFile(t, src, "new.txt", "cargoship-test 2363 judged new\n", time.Now().Add(-time.Hour))

	state := &resume.UploadState{UploadID: "20261215-0123456789abcdef", Bucket: e.bucket, Prefix: prefix, KMSKeyID: key,
		EncryptManifest: true, SourceDir: abs, Settings: &resume.UploadSettings{PreviousUploadID: v2.UploadID}}
	way := incrementalWay{resumed: state.UploadID, by: resumeByCommand}
	var reads atomic.Int64
	client := countingManifestReads(e.s3, v2.UploadID, &reads)
	judged, err := judgeResumedVersion(ctx, io.Discard, client, e.kms, state, way, prevFile{})
	require.NoError(t, err)
	require.NotNil(t, judged.m)
	assert.Equal(t, v2.UploadID, judged.m.UploadID)
	assert.True(t, judged.src.Encrypted)
	assert.Equal(t, int64(2), reads.Load(), "its read of the version, and the listing of the dataset's versions: "+
		"the version read is judged as read")

	reads.Store(0)
	cfg := &pipeline.PipelineConfig{}
	require.NoError(t, replanResume(ctx, io.Discard, client, e.kms, state, cfg, abs, way, judged, prevFile{}))
	assert.Zero(t, reads.Load(), "the plan is worked out on the version judged, not on another read of it")
	assert.True(t, cfg.ResumeReplanned)
}
