//go:build integration

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// withS3Middleware returns base with f run on each request, before it leaves
// the process.
func withS3Middleware(base *s3.Client, f func(context.Context, middleware.InitializeInput,
	middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error)) *s3.Client {
	m := middleware.InitializeMiddlewareFunc("cargoshipTest1652", f)
	return s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error { return st.Initialize.Add(m, middleware.After) })
	})
}

// requestKey is the key a GetObject or HeadObject asks for; "" for any other
// request.
func requestKey(in middleware.InitializeInput) string {
	switch p := in.Parameters.(type) {
	case *s3.GetObjectInput:
		return aws.ToString(p.Key)
	case *s3.HeadObjectInput:
		return aws.ToString(p.Key)
	}
	return ""
}

// noListBucket is base as a role without s3:ListBucket sees S3: a GET or HEAD
// of a key that isn't there is refused with 403 AccessDenied, not 404.
func noListBucket(base *s3.Client) *s3.Client {
	return withS3Middleware(base, func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		if requestKey(in) != "" && manifest.IsNotFound(err) {
			return out, md, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return out, md, err
	})
}

// isEncryptedManifestKey reports whether key names a final encrypted manifest.
func isEncryptedManifestKey(key string) bool {
	return strings.HasSuffix(key, "/"+manifest.EncryptedManifestFileNameGZ) ||
		strings.HasSuffix(key, "/"+manifest.EncryptedManifestFileName)
}

// incrementalChainOf uploads src under prefix with flags, then n-1
// incremental versions on it, each changing a.txt, and returns their upload
// IDs, oldest first.
func (e *uploadEmulator) incrementalChainOf(t *testing.T, src, prefix string, n int, flags ...string) []string {
	t.Helper()
	_, err := e.upload(t, src, prefix, flags...)
	require.NoError(t, err)
	ids := []string{e.newUploadID(t, prefix)}
	for i := 1; i < n; i++ {
		touchFile(t, src, "a.txt", "cargoship-test 1652 a, v"+string(rune('1'+i))+"\n", time.Now().Add(-time.Duration(n-i)*time.Hour))
		args := append([]string{"--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, ids[len(ids)-1])}, flags...)
		out, err := e.upload(t, src, prefix, args...)
		require.NoError(t, err, out)
		ids = append(ids, e.newUploadID(t, prefix, ids...))
	}
	return ids
}

// TestJudgeIncrementalParent_APlaintextChainWithoutListBucket pins the #1652
// review's first two findings. Every upload has a KMS client, so each
// version of the chain was read encrypted first, four GETs of keys that
// aren't there for a plaintext one. And a role without s3:ListBucket gets
// 403 for those, so a plaintext chain read as AccessDenied, which a role that
// can't read the chain may skip: a planted ancestor wasn't judged at all. A
// plaintext version is read plaintext first, and the encrypted form only
// when that isn't there or is refused.
func TestJudgeIncrementalParent_APlaintextChainWithoutListBucket(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	ctx := context.Background()
	k := e.newKey(t)
	const prefix = "incr-guard-1652-nolist"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	ids := e.incrementalChainOf(t, src, prefix, 2, "--kms-key-id", k)
	prev, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, ids[1])
	require.NoError(t, err)
	store := func(c *s3.Client) syncManifestStore {
		return syncManifestStore{s3: c, kms: e.kms, bucket: e.bucket, prefix: prefix, parent: parentCheck{notes: &bytes.Buffer{}}}
	}

	t.Run("no GET of an encrypted manifest", func(t *testing.T) {
		var encryptedGets atomic.Int32
		counted := withS3Middleware(e.s3, func(ctx context.Context, in middleware.InitializeInput,
			next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			if _, ok := in.Parameters.(*s3.GetObjectInput); ok && isEncryptedManifestKey(requestKey(in)) {
				encryptedGets.Add(1)
			}
			return next.HandleInitialize(ctx, in)
		})
		require.NoError(t, judgeIncrementalParent(ctx, store(counted), prev, incrementalWay{}))
		assert.Zero(t, encryptedGets.Load(), "a plaintext chain is read plaintext")
	})

	e.reputWithoutSSE(t, manifest.UploadKey(prefix, ids[0], manifest.ManifestFileNameGZ))
	t.Run("a planted ancestor, for a role without s3:ListBucket", func(t *testing.T) {
		err := judgeIncrementalParent(ctx, store(noListBucket(e.s3)), prev, incrementalWay{})
		require.Error(t, err, "the ancestor is read, so it is judged")
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ErrorContains(t, err, ids[0])
	})
}

// TestJudgeIncrementalParent_AnUnreadableAncestor pins the #1652 review's
// seventh finding: for a role that can't read part of the chain, one
// ancestor it can't read skipped the whole check. The versions it read are
// still judged, and the one it can't is named.
func TestJudgeIncrementalParent_AnUnreadableAncestor(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	ctx := context.Background()
	k := e.newKey(t)
	const prefix = "incr-guard-1652-unread"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	ids := e.incrementalChainOf(t, src, prefix, 3, "--kms-key-id", k)
	prev, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, ids[2])
	require.NoError(t, err)
	e.reputWithoutSSE(t, manifest.UploadKey(prefix, ids[1], manifest.ManifestFileNameGZ))
	oldest := manifest.UploadsPrefix(prefix) + ids[0] + "/"
	role := fleetRoleS3(e.s3, prefix, func(key string) bool { return !strings.HasPrefix(key, oldest) })

	var notes bytes.Buffer
	err = judgeIncrementalParent(ctx, syncManifestStore{s3: role, kms: e.kms, bucket: e.bucket, prefix: prefix,
		parent: parentCheck{notes: &notes}}, prev, incrementalWay{})
	require.Error(t, err, "the planted version it can read is judged: %s", notes.String())
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.ErrorContains(t, err, ids[1])
	assert.Contains(t, notes.String(), ids[0], "the version it can't read is named")
	assert.Contains(t, notes.String(), "can't be read")
}

// TestJudgeIncrementalParent_AnEncryptedManifestThatCantBeHeaded pins the
// #1652 review's fifth finding: a HEAD of --prev-manifest's encrypted
// manifest that failed for any reason but a denial fell back to its plaintext
// form, so a 500 next to a plaintext copy was refused as "holds only a
// plaintext one". Only a manifest that isn't there falls back.
func TestJudgeIncrementalParent_AnEncryptedManifestThatCantBeHeaded(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	ctx := context.Background()
	k := e.newKey(t)
	const prefix = "incr-guard-1652-head500"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n"})
	_, err := e.upload(t, src, prefix, "--kms-key-id", k, "--encrypt-manifest")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, prefix, v1)
	require.NoError(t, err)
	plain := *prev
	enc := *prev.Encryption
	enc.ManifestEncrypted = false
	plain.Encryption = &enc
	data, err := plain.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(data)})
	require.NoError(t, err)

	failing := withS3Middleware(e.s3, func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if _, ok := in.Parameters.(*s3.HeadObjectInput); ok && isEncryptedManifestKey(requestKey(in)) {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "InternalError", Message: "cargoship-test InternalError"}
		}
		return next.HandleInitialize(ctx, in)
	})
	err = judgeIncrementalParent(ctx, syncManifestStore{s3: failing, kms: e.kms, bucket: e.bucket, prefix: prefix,
		parent: parentCheck{notes: &bytes.Buffer{}}}, prev, incrementalWay{})
	require.Error(t, err)
	assert.NotErrorIs(t, err, manifest.ErrManifestDowngrade, "a HEAD that failed doesn't show the manifest is gone: %v", err)
	assert.ErrorContains(t, err, "InternalError")
}

// TestUpload_IncrementalNoWeakerThanAnUnreadableHead pins the #1652 review's
// third finding: a HEAD whose encrypted manifest can't be read wasn't among
// the versions the new one is held to, so a plaintext version was written
// over it. A manifest that can't be read may be the dataset's newest, so the
// new version is held to the encryption it is stored with.
func TestUpload_IncrementalNoWeakerThanAnUnreadableHead(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	ctx := context.Background()
	k := e.newKey(t)
	const prefix = "incr-guard-1652-unreadhead"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	_, err := e.upload(t, src, prefix)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev := e.prevManifestFile(t, prefix, v1)
	touchFile(t, src, "a.txt", "cargoship-test 1652 a, v2\n", time.Now().Add(-time.Hour))
	out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev, "--kms-key-id", k, "--encrypt-manifest")
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key:  aws.String(manifest.UploadKey(prefix, v2, manifest.EncryptedManifestFileNameGZ)),
		Body: strings.NewReader("cargoship-test not a manifest")})
	require.NoError(t, err)

	touchFile(t, src, "b.txt", "cargoship-test 1652 b, v3\n", time.Now().Add(-30*time.Minute))
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev)
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, v2)
	assert.ErrorContains(t, err, "--encrypt-manifest")
	assert.Len(t, versionsUnder(t, e, prefix), 2, "no version is written under weaker encryption than one that may be HEAD")
}

// TestUpload_IncrementalNoWeakerThanASibling pins the #1652 review's fourth
// finding: the new version was held only to the versions numbered as the
// dataset's newest, and only when that was above --prev-manifest's. A
// sibling of --prev-manifest, another version at its number, stored under a
// KMS key, wasn't one, so a version without the key became the dataset's
// newest above it.
func TestUpload_IncrementalNoWeakerThanASibling(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	ctx := context.Background()
	k := e.newKey(t)
	const prefix = "incr-guard-1652-sibling"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	ids := e.incrementalChainOf(t, src, prefix, 2)
	touchFile(t, src, "b.txt", "cargoship-test 1652 b, v3\n", time.Now().Add(-90*time.Minute))
	out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, ids[1]), "--kms-key-id", k)
	require.NoError(t, err, out)
	sibling := e.newUploadID(t, prefix, ids...)
	// Make it a fork: version 2, built on version 1, as a second writer's is.
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, sibling)
	require.NoError(t, err)
	require.Equal(t, 3, m.VersionOrdinal)
	m.VersionOrdinal, m.PreviousManifestID = 2, ids[0]
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))

	touchFile(t, src, "a.txt", "cargoship-test 1652 a, v4\n", time.Now().Add(-30*time.Minute))
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, ids[1]))
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, sibling)
	assert.ErrorContains(t, err, "--kms-key-id")
	assert.Len(t, versionsUnder(t, e, prefix), 3, "no version is written under weaker encryption than a sibling")
}

// TestUpload_IncrementalWithNoChangesChecksNoParent pins the #1652 review's
// sixth finding: the version --prev-manifest names was listed and judged
// before the scan, even when the scan found nothing to upload and no version
// was written. A run with no changes now reads no more than it needs, so one
// on a version the check refuses ends as "No changes", as there are none, and
// writes nothing; with a change it is refused.
func TestUpload_IncrementalWithNoChangesChecksNoParent(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k := e.newKey(t)
	const prefix = "incr-guard-1652-nochange"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	_, err := e.upload(t, src, prefix, "--kms-key-id", k)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev := e.prevManifestFile(t, prefix, v1)
	e.reputWithoutSSE(t, manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ))

	out, err := e.upload(t, src, prefix, "--kms-key-id", k, "--incremental", "--prev-manifest", prev)
	require.NoError(t, err, out)
	assert.Equal(t, []string{v1}, versionsUnder(t, e, prefix))

	touchFile(t, src, "a.txt", "cargoship-test 1652 a, v2\n", time.Now().Add(-time.Hour))
	out, err = e.upload(t, src, prefix, "--kms-key-id", k, "--incremental", "--prev-manifest", prev)
	require.Error(t, err, out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.Equal(t, []string{v1}, versionsUnder(t, e, prefix))
}

// TestUpload_IncrementalWithNoChangesKeepsTheEncryption pins what the #1652
// review's third round, second finding, documents: the encryption check
// against --prev-manifest's own version comes before the scan, so a run that
// finds nothing to upload is refused without the version's --kms-key-id too
// (exit 2), and with it ends as "No changes".
func TestUpload_IncrementalWithNoChangesKeepsTheEncryption(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k := e.newKey(t)
	const prefix = "incr-guard-1652-nochange-enc"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n"})
	_, err := e.upload(t, src, prefix, "--kms-key-id", k)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev := e.prevManifestFile(t, prefix, v1)

	out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev)
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "--kms-key-id")
	out, err = e.upload(t, src, prefix, "--kms-key-id", k, "--incremental", "--prev-manifest", prev)
	require.NoError(t, err, out)
	assert.Equal(t, []string{v1}, versionsUnder(t, e, prefix))
}

// TestJudgeIncrementalParent_AReplacedEncryptedManifestWithoutListBucket pins
// the #1652 review's third round, first finding: S3 answers a role without
// s3:ListBucket with 403, not 404, for the HEAD of an encrypted manifest that
// isn't there, so the plaintext one that may have replaced it wasn't looked
// for. The refusal read as a role that can't read the manifest, which goes on
// with a warning, and the upload built on the plaintext one. A refused HEAD of
// the encrypted form looks for the plaintext one too.
func TestJudgeIncrementalParent_AReplacedEncryptedManifestWithoutListBucket(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	ctx := context.Background()
	k := e.newKey(t)
	const prefix = "incr-guard-1652-nolist-replaced"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n"})
	_, err := e.upload(t, src, prefix, "--kms-key-id", k, "--encrypt-manifest")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, prefix, v1)
	require.NoError(t, err)
	var notes bytes.Buffer
	store := syncManifestStore{s3: noListBucket(e.s3), kms: e.kms, bucket: e.bucket, prefix: prefix,
		parent: parentCheck{notes: &notes}}

	require.NoError(t, judgeIncrementalParent(ctx, store, prev, incrementalWay{}), "the encrypted manifest is there")
	e.replaceEncryptedManifest(t, prefix, v1)
	err = judgeIncrementalParent(ctx, store, prev, incrementalWay{})
	require.Error(t, err, "a refused HEAD of the encrypted manifest doesn't skip the check: %s", notes.String())
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.ErrorContains(t, err, "holds only a plaintext one")
}

// TestUpload_ResumedIncrementalRefusalsNameForceRestart pins the #1652
// review's third round, third finding: a resumed `upload --incremental`
// refused to build on its version was told to upload without --incremental,
// or to pass --kms-key-id, and a resume refuses both: it keeps the
// --incremental and the encryption the upload started with
// (resumeIncremental, resumeEncryption). It is told to start over with
// --force-restart.
func TestUpload_ResumedIncrementalRefusalsNameForceRestart(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	ctx := context.Background()
	k := e.newKey(t)
	src := interruptedSource(t)
	const prefix = "incr-guard-1652-resumed"
	_, err := e.upload(t, src, prefix, "--direct-upload=false", "--kms-key-id", k)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	prev := e.prevManifestFile(t, prefix, v1)
	// Two of the three chunks' worth of files change, so an incremental
	// upload on v1 is interrupted after its first chunk with one to go.
	var changed []string
	for i := 0; i < 2*interruptedFiles/3; i++ {
		rel := fmt.Sprintf("f%04d.dat", i)
		buf := make([]byte, 4<<10)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, fmt.Sprintf("cargoship-test 1652 resumed %04d v2\n", i))
		require.NoError(t, os.WriteFile(filepath.Join(src, rel), buf, 0o600))
		changed = append(changed, rel)
	}
	onV1 := func(key string) func(*pipeline.PipelineConfig) {
		return func(cfg *pipeline.PipelineConfig) {
			cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
			cfg.IncludeOnlyFiles = changed
			cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 2
			cfg.KMSKeyID = key
		}
	}
	refused := func(t *testing.T) error {
		t.Helper()
		before := e.keys(t, prefix)
		out, err := e.upload(t, src, prefix, "--resume", "--incremental", "--prev-manifest", prev)
		require.Error(t, err, out)
		assert.ErrorContains(t, err, "--force-restart")
		assert.NotContains(t, err.Error(), "upload without --incremental", "a resume keeps --incremental")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused resume stores nothing")
		return err
	}

	t.Run("weaker encryption than the version it builds on", func(t *testing.T) {
		e.interruptedUploadWith(t, src, prefix, "20261206-1652aaaaaaaa0001", onV1(""))
		err := refused(t)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.NotContains(t, err.Error(), "pass --kms-key-id", "a resume keeps the encryption it started with")
	})
	t.Run("a version the chain judgment refuses", func(t *testing.T) {
		e.interruptedUploadWith(t, src, prefix, "20261206-1652aaaaaaaa0002", onV1(k))
		e.reputWithoutSSE(t, manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ))
		err := refused(t)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	})
}
