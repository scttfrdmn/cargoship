//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSync_RefusesToBuildOnAnEncryptedVersionNothingKeys pins the #2363
// review's first finding, on the emulator. v1 is plaintext, its data under
// SSE-S3; v2 is a sync with --kms-key-id K --encrypt-manifest. Someone who
// may write to the bucket and use another key the writer may decrypt with
// resealed v2 under it, naming no data of its own and tombstoning b.txt. The
// writer's check accepted it, since the data below it, outside KMS, shows no
// key, and the sync built v3 under K on it: every read refuses v3 (sealed
// under K over a version sealed under the other key), and every later sync
// built on v3, under the writer's own key.
func TestSync_RefusesToBuildOnAnEncryptedVersionNothingKeys(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "nothingkeys2363"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2363 review a\n",
		"b.txt": "cargoship-test 2363 review b\n",
	})
	require.NoError(t, e.sync(t, src, prefix))
	plain := e.manifestsUnder(t, prefix)
	require.Len(t, plain, 1)
	v1 := plain[0]
	touchFile(t, src, "c.txt", "cargoship-test 2363 review c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 1)
	v2 := vs[0]

	forged := *v2
	forged.Files, forged.Chunks = nil, nil
	forged.DeletedPaths = append(append([]string(nil), v2.DeletedPaths...), pathOf(t, v1, "b.txt"))
	e.sealUnder(t, &forged, other)
	touchFile(t, src, "d.txt", "cargoship-test 2363 review d\n", time.Now().Add(-time.Hour))

	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion,
		"--kms-key-id", key, "--encrypt-manifest")
	t.Log(out)
	require.Error(t, err, "a sync must not build on a version nothing ties to the dataset's key:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "sync refused: ", "#2363 review, nit 7: said as sync's own refusal")
	assert.Contains(t, err.Error(), other)
	assert.Contains(t, err.Error(), "--trust-manifest-key "+other)
	assert.Len(t, encryptedVersions(t, e, prefix), 1, "no version is built on it")
}

// sealContentUnder stores m, as it is, as its upload's encrypted manifest,
// sealed under key: unlike sealUnder, what it holds records whatever
// encryption m records, none for a nil m.Encryption.
func (e *uploadEmulator) sealContentUnder(t *testing.T, m *manifest.Manifest, key string) {
	t.Helper()
	ctx := context.Background()
	plain, err := m.ToJSON()
	require.NoError(t, err)
	sealed, err := encryption.EncryptManifestBytes(ctx, e.kms, key, plain, encryption.ManifestIdentity{UploadID: m.UploadID})
	require.NoError(t, err)
	body, err := json.Marshal(sealed)
	require.NoError(t, err)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, err = zw.Write(body)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key:  aws.String(manifest.UploadKey(m.Prefix, m.UploadID, manifest.EncryptedManifestFileNameGZ)),
		Body: bytes.NewReader(gz.Bytes()), ContentEncoding: aws.String("gzip"),
		ServerSideEncryption: s3types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(key)})
	require.NoError(t, err)
}

// TestSync_JudgesTheManifestObjectItBuildsOn pins the #2363 review's second
// finding. sync's check of the version it builds on found that version's
// manifest object by what the manifest says (encryption: none), not by the
// object the sync read it from. Someone who may write to the bucket and use
// another key the writer may decrypt with replaced v2's encrypted manifest
// with one sealed under it, recording no encryption and leaving c.txt out,
// and put a plaintext decoy beside it. The check judged the decoy, and with
// --trust-plaintext-manifest the sync built v3 on the content sealed under
// the other key. The object read is judged now, and content that disagrees
// with the form it was read in is refused, whatever is trusted. Round 2:
// that refusal comes first, as sync's own: the key refusal of the same
// version said to trust its key, which got only to this one.
func TestSync_JudgesTheManifestObjectItBuildsOn(t *testing.T) {
	e := newUploadEmulator(t)
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "readobject2363"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2363 review a\n",
		"b.txt": "cargoship-test 2363 review b\n",
	})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	touchFile(t, src, "c.txt", "cargoship-test 2363 review c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v2 := vs[1]

	forged := *v2
	forged.Encryption = nil
	var kept []manifest.FileEntry
	for _, f := range v2.Files {
		if filepath.Base(f.Path) != "c.txt" {
			kept = append(kept, f)
		}
	}
	forged.Files = kept
	e.sealContentUnder(t, &forged, other)
	decoy, err := forged.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v2.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(decoy)})
	require.NoError(t, err)

	touchFile(t, src, "d.txt", "cargoship-test 2363 review d\n", time.Now().Add(-time.Hour))
	sync := func(t *testing.T, args ...string) error {
		t.Helper()
		out, err := runOut(t, NewSyncCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion,
			"--kms-key-id", key, "--encrypt-manifest"}, args...)...)
		t.Log(out)
		assert.NotContains(t, out, "Delta:", "no delta is worked out against it")
		assert.Len(t, encryptedVersions(t, e, prefix), 2, "no version is built on it")
		return err
	}
	for _, args := range [][]string{nil, {"--trust-plaintext-manifest"}, {"--trust-manifest-key", other}} {
		t.Run(fmt.Sprintf("with %v", args), func(t *testing.T) {
			err := sync(t, args...)
			require.Error(t, err, "what it holds records no manifest encryption: no CargoShip writer seals that")
			assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
			assert.NotErrorIs(t, err, manifest.ErrManifestKeyNotTrusted, "no key trusted gets past it")
			assert.ErrorContains(t, err, "records no manifest encryption")
			assert.ErrorContains(t, err, "sync refused: ", "#2363 review 2, nit 6: said as sync's own refusal")
			assert.ErrorContains(t, err, other)
			assert.NotContains(t, err.Error(), "--trust-manifest-key", "no flag gets past it")
		})
	}
}

// TestSync_BuildsOnItsAliasAcrossARepoint pins the #2363 review's third
// finding. `sync --kms-key-id alias/backups` (sync's own help example) never
// matched the key KMS reports for a version, an ARN. The alias is resolved to
// the key it points at now, as the run seals under it. Round 2: after the
// alias is re-pointed to a new key, AWS's manual rotation, the versions
// sealed under the old key are built on with that key trusted, on each run,
// as after any move to a new key, until a full version under the new one.
func TestSync_BuildsOnItsAliasAcrossARepoint(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	k1, err := e.kms.CreateKey(ctx, &kms.CreateKeyInput{})
	require.NoError(t, err)
	k2, err := e.kms.CreateKey(ctx, &kms.CreateKeyInput{})
	require.NoError(t, err)
	alias := fmt.Sprintf("alias/cargoship-test-2363-%d", time.Now().UnixNano())
	_, err = e.kms.CreateAlias(ctx, &kms.CreateAliasInput{AliasName: aws.String(alias), TargetKeyId: k1.KeyMetadata.KeyId})
	require.NoError(t, err)
	const prefix = "alias2363"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2363 alias a\n"})
	target := aws.ToString(k1.KeyMetadata.Arn)
	restored := map[string]bool{}
	n := 0
	sync := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		n++
		touchFile(t, src, fmt.Sprintf("f%d.txt", n), "cargoship-test 2363 alias\n", time.Now().Add(-time.Hour))
		out, err := runOut(t, NewSyncCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion,
			"--kms-key-id", alias, "--encrypt-manifest"}, args...)...)
		t.Log(out)
		e.storeUnderARN(t, prefix, alias, target, restored)
		return out, err
	}
	for range 2 {
		out, err := sync(t)
		require.NoError(t, err, "sync %d:\n%s", n, out)
		assert.NotContains(t, out, "trusted on request")
	}
	_, err = e.kms.UpdateAlias(ctx, &kms.UpdateAliasInput{AliasName: aws.String(alias), TargetKeyId: k2.KeyMetadata.KeyId})
	require.NoError(t, err)
	old := target
	target = aws.ToString(k2.KeyMetadata.Arn)
	_, err = sync(t) // the first under k2, on versions sealed under k1
	assertRefusedUntrustedKey(t, err, encryptedVersions(t, e, prefix)[1].UploadID, old, target)
	for range 2 { // on one sealed under k2, which the alias names now, over those under k1
		out, err := sync(t, "--trust-manifest-key", old)
		require.NoError(t, err, "sync %d:\n%s", n, out)
		assert.Contains(t, out, "trusted on request (--trust-manifest-key "+old+")")
		assert.Contains(t, out, "not this writer's own key "+target, "the alias resolved")
	}
	out, err := sync(t, "--force")
	require.NoError(t, err, out)
	out, err = sync(t)
	require.NoError(t, err, "after a full version under k2:\n%s", out)
	assert.NotContains(t, out, "trusted on request")
	assert.Len(t, encryptedVersions(t, e, prefix), 6)
}

// storeUnderARN stores each object under prefix that isn't in done and is
// stored under alias again, in place, under arn, the key the alias names, and
// adds it to done. Real S3 reports the key ARN an SSE-KMS object is stored
// under whichever form the writer named it by; the emulator echoes the form
// sent (a documented divergence), which the guard can't tie to a manifest's
// key.
func (e *uploadEmulator) storeUnderARN(t *testing.T, prefix, alias, arn string, done map[string]bool) {
	t.Helper()
	ctx := context.Background()
	for _, k := range e.keys(t, prefix) {
		if done[k] {
			continue
		}
		done[k] = true
		head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		if aws.ToString(head.SSEKMSKeyId) != alias {
			continue
		}
		_, err = e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			CopySource: aws.String(e.bucket + "/" + k), ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
			SSEKMSKeyId: aws.String(arn), MetadataDirective: s3types.MetadataDirectiveCopy})
		require.NoError(t, err, "store %s under %s", k, arn)
	}
}

// TestRunOneSync_SaysWhatItTrusted pins the #2363 review's fourth finding: a
// ghostship cycle's check of the chain it builds on had no notes writer, so
// `ghostship run --trust-manifest-key` turned a refusal into nothing at all,
// in neither the agent's log nor the heartbeat. The note is the cycle's
// ParentNote now, which the agent logs and the heartbeat carries.
func TestRunOneSync_SaysWhatItTrusted(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key, other := e.newKey(t), e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2363 a\n", "b.txt": "cargoship-test 2363 b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w2363n", sourcePath: abs, region: testRegion,
		writerID: "w2363n", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin", trackDeletes: true,
		enc: syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: e.kms}}
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "c.txt", "cargoship-test 2363 c\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	vs := encryptedVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	forged := *vs[1]
	e.sealUnder(t, &forged, other)
	require.NoError(t, os.WriteFile(filepath.Join(src, "d.txt"), []byte("cargoship-test 2363 d\n"), 0o600))

	p.trustKeys = []string{other}
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "trusted, it builds on it")
	// #2430 review N1: an agent run with a config names the config's list.
	assert.Contains(t, res.ParentNote, "trusted on request (the config's trust_manifest_keys lists "+other+")")
	var ss fleet.SourceStatus
	recordCycleResult(&ss, res, time.Now())
	assert.Contains(t, ss.Note, "trusted on request (the config's trust_manifest_keys lists "+other+")", "the heartbeat says so")
	assert.True(t, ss.OK)
}

// TestResumes_NameTheCommandThatTrustsAManifestKey pins the #2363 review's
// sixth finding: `cargoship resume` and `create upload --resume` judge the
// chain they build on, but took no --trust-manifest-key, while the refusal
// said to pass it. create upload --resume's refusal names the `cargoship
// upload --resume --incremental` that takes it, as it does for
// --trust-plaintext-manifest. #2620: `cargoship resume` takes it, and its
// refusal names it. #2664: and create upload --resume's names that.
func TestResumes_NameTheCommandThatTrustsAManifestKey(t *testing.T) {
	e := newUploadEmulator(t)
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "resumeway2363"
	_, v2 := encryptedDataset2300(t, e, prefix, key)
	forged := *v2
	e.sealUnder(t, &forged, other)
	store := syncManifestStore{s3: e.s3, kms: e.kms, bucket: e.bucket, prefix: prefix,
		parent: parentCheck{writerKeys: writerKeysOf(key)}}
	for _, by := range []string{resumeByCommand, resumeByCreate} {
		t.Run(by, func(t *testing.T) {
			err := judgeParent(context.Background(), store, &forged, incrementalWay{resumed: "U", by: by})
			require.Error(t, err)
			assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
			if by == resumeByCommand {
				assert.ErrorContains(t, err, "run `cargoship resume U --trust-manifest-key "+other+"`")
				return
			}
			assert.ErrorContains(t, err, by+" takes no --trust-manifest-key")
			// #2664: the `cargoship resume` that takes it (#2620).
			assert.ErrorContains(t, err, "run `cargoship resume U --trust-manifest-key "+other+"`")
			assert.NotContains(t, err.Error(), "--prev-manifest")
		})
	}
}
