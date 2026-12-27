package cmd

import (
	"errors"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/launch"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSyncPipelineConfig_Encryption pins #990: sync built its pipeline config
// with no KMS field, so every sync and ghostship version used the bucket's
// default encryption.
func TestSyncPipelineConfig_Encryption(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:111122223333:key/k"
	client := &kms.Client{}

	plain := newSyncPipelineConfig(syncPipelineParams{fileChecksums: true})
	assert.Empty(t, plain.KMSKeyID)
	assert.False(t, plain.EncryptManifest)
	assert.Nil(t, plain.KMSClient, "no KMS client: a typed nil would pass the pipeline's nil check")

	data := newSyncPipelineConfig(syncPipelineParams{enc: syncEncryption{kmsKeyID: key}})
	assert.Equal(t, key, data.KMSKeyID)
	assert.False(t, data.EncryptManifest)
	assert.Zero(t, data.DirectUploadMaxFiles, "data-only encryption keeps the direct fast path")

	full := newSyncPipelineConfig(syncPipelineParams{enc: syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: client}})
	assert.Equal(t, key, full.KMSKeyID)
	assert.True(t, full.EncryptManifest)
	assert.Same(t, client, full.KMSClient)
	// #1037: direct mode would name objects after files.
	assert.False(t, full.EnableDirectUpload || full.ForceDirectUpload)
	assert.Equal(t, -1, full.DirectUploadMaxFiles)

	// The ghostship engine passes its source's encryption through.
	p := syncRunParams{enc: syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: client}}
	assert.Equal(t, p.enc, ghostshipPipelineParams(p, nil, "full", "", nil, "", 1).enc)
}

func TestSyncEncryption_ManifestKMSIsANilInterface(t *testing.T) {
	assert.Nil(t, syncEncryption{}.manifestKMS())
	assert.NotNil(t, syncEncryption{kmsClient: &kms.Client{}}.manifestKMS())
}

func TestRefuseEncryptionDowngrade(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:111122223333:key/k"
	data := &manifest.Manifest{UploadID: "u1", Encryption: &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}}
	both := &manifest.Manifest{UploadID: "u2", Encryption: &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key, ManifestEncrypted: true}}
	for _, tc := range []struct {
		name    string
		prev    *manifest.Manifest
		key     string
		encrypt bool
		wantErr string
	}{
		{name: "first sync", prev: nil},
		{name: "plaintext predecessor", prev: &manifest.Manifest{UploadID: "u0"}},
		{name: "plaintext predecessor, now encrypted", prev: &manifest.Manifest{UploadID: "u0"}, key: key, encrypt: true},
		{name: "keeps the key", prev: data, key: key},
		{name: "rotates the key", prev: data, key: "arn:aws:kms:us-east-1:111122223333:key/new"},
		{name: "drops the key", prev: data, wantErr: "--kms-key-id"},
		{name: "keeps both", prev: both, key: key, encrypt: true},
		{name: "drops manifest encryption", prev: both, key: key, wantErr: "--encrypt-manifest"},
		{name: "drops both", prev: both, wantErr: "--kms-key-id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseEncryptionDowngrade(tc.prev, tc.key, tc.encrypt, nil)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrUsage)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Contains(t, err.Error(), "--force")
		})
	}
}

func TestSync_EncryptManifestRequiresKMSKey(t *testing.T) {
	c := NewSyncCmd()
	c.SetOut(io.Discard)
	c.SetErr(io.Discard)
	c.SetArgs([]string{t.TempDir(), "s3://bucket/prefix", "--encrypt-manifest"})
	err := c.Execute()
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUsage)
	assert.Contains(t, err.Error(), "--kms-key-id")
}

// TestBuildRunPlan_AppliesS3Config pins #990's second half: the signed config's
// s3_config.storage_class and s3_config.kms_key_id were validated and never
// applied.
func TestBuildRunPlan_AppliesS3Config(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:111122223333:key/k"
	cfg := func(sc cargoshipconfig.StorageClass, kmsKey string, encrypt bool) *launch.GhostShipConfig {
		return &launch.GhostShipConfig{
			ID: "box", EncryptManifest: encrypt,
			S3Config: cargoshipconfig.S3Config{Bucket: "b", StorageClass: sc, KMSKeyID: kmsKey},
			WatchPaths: []launch.WatchPath{
				{Path: "/data/a"},
				{Path: "/data/b", StorageClass: "DEEP_ARCHIVE"},
			},
		}
	}
	d := runDefaults{storageClass: "STANDARD", shardCount: 1, shardStrategy: "round-robin"}

	_, src, _, err := buildRunPlan(cfg("GLACIER_IR", key, true), "", false, d)
	require.NoError(t, err)
	require.Len(t, src, 2)
	assert.Equal(t, "GLACIER_IR", src[0].storageClass, "s3_config.storage_class is the config's default")
	assert.Equal(t, "DEEP_ARCHIVE", src[1].storageClass, "a watch path's own class still wins")
	for _, s := range src {
		assert.Equal(t, syncEncryption{kmsKeyID: key, encryptManifest: true}, s.enc)
	}

	// No s3_config values: the flags decide.
	_, src, _, err = buildRunPlan(cfg("", "", false), "", false, runDefaults{storageClass: "STANDARD_IA", kmsKeyID: key, encryptManifest: true})
	require.NoError(t, err)
	assert.Equal(t, "STANDARD_IA", src[0].storageClass)
	assert.Equal(t, syncEncryption{kmsKeyID: key, encryptManifest: true}, src[0].enc)

	// The same key twice is fine; two different keys are ambiguous.
	_, _, _, err = buildRunPlan(cfg("", key, false), "", false, runDefaults{kmsKeyID: key})
	require.NoError(t, err)
	_, _, _, err = buildRunPlan(cfg("", key, false), "", false, runDefaults{kmsKeyID: "arn:aws:kms:us-east-1:111122223333:key/other"})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUsage))

	// encrypt_manifest without any key.
	_, _, _, err = buildRunPlan(cfg("", "", true), "", false, d)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "KMS key")
}

func TestGhostshipRun_EncryptManifestFlagRequiresKMSKey(t *testing.T) {
	_, err := runGhostship(t, "run", t.TempDir(), "s3://b/p", "--writer-id", "w1", "--encrypt-manifest", "--once")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUsage)
}
