package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSupersedeEncryption pins #1786 review round 7, I2, below the commands:
// the new upload a resume starts, once it finds its upload completed and the
// source changed since, keeps the encryption the upload was stored with
// unless the run names its own. want is in the exit-2 refusal, "" for none.
func TestSupersedeEncryption(t *testing.T) {
	const k = "alias/stored"
	keyed := &resume.UploadState{UploadID: "u", Bucket: "b", Prefix: "p", KMSKeyID: k}
	sealed := &resume.UploadState{UploadID: "u", Bucket: "b", Prefix: "p", KMSKeyID: k, EncryptManifest: true}
	for _, tc := range []struct {
		name string
		was  *resume.UploadState
		f    encryptionFlags
		by   string
		want []string
	}{
		{"a plaintext upload", &resume.UploadState{UploadID: "u"}, encryptionFlags{}, "", nil},
		{"a KMS key, no flags", keyed, encryptionFlags{}, "",
			[]string{"stored with KMS key " + k, "it would be stored without a KMS key. Pass --kms-key-id " + k + " to store"}},
		{"a KMS key, the config file's", keyed, encryptionFlags{kmsKeyID: "alias/file", configKeyID: "alias/file"}, "", nil},
		{"a KMS key, --kms-key-id", keyed, encryptionFlags{kmsKeyID: "alias/other", keySet: true}, "", nil},
		{"a KMS key, --kms-key-id \"\"", keyed, encryptionFlags{keySet: true}, "", nil},
		{"--encrypt-manifest, no flags", sealed, encryptionFlags{}, "",
			[]string{"without a KMS key and with its manifest, which lists every file's path, in plaintext",
				"Pass --kms-key-id " + k + " --encrypt-manifest"}},
		{"--encrypt-manifest, the config file's key", sealed, encryptionFlags{kmsKeyID: "alias/file", configKeyID: "alias/file"}, "",
			[]string{"it would be stored with its manifest, which lists every file's path, in plaintext"}},
		{"--encrypt-manifest, --encrypt-manifest", sealed, encryptionFlags{encryptManifest: true, manifestSet: true}, "", nil},
		// Round 7b (a): a key named without --encrypt-manifest would write the
		// manifest in plaintext.
		{"--encrypt-manifest, --kms-key-id", sealed, encryptionFlags{kmsKeyID: k, keySet: true}, "",
			[]string{"this run names no --encrypt-manifest, so it would be stored with its manifest, which lists every " +
				"file's path, in plaintext. Pass --encrypt-manifest to store"}},
		{"--encrypt-manifest, --kms-key-id --encrypt-manifest=false", sealed,
			encryptionFlags{kmsKeyID: k, keySet: true, manifestSet: true}, "", nil},
		{"create, a KMS key, no flags", keyed, encryptionFlags{}, resumeByCreate,
			[]string{"names no KMS key for it, so it would be stored without one. Pass --kms-key-id " + k}},
		{"create, a KMS key, --kms-key-id", keyed, encryptionFlags{kmsKeyID: "alias/other", keySet: true}, resumeByCreate, nil},
		{"create, a KMS key, the config file's", keyed, encryptionFlags{kmsKeyID: "alias/file", configKeyID: "alias/file"},
			resumeByCreate, nil},
		{"create, --encrypt-manifest, --kms-key-id", sealed, encryptionFlags{kmsKeyID: k, keySet: true}, resumeByCreate,
			[]string{"it takes no --encrypt-manifest",
				"Run `cargoship upload /src s3://b/p --kms-key-id " + k + " --encrypt-manifest`"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := supersedeEncryption(tc.was, tc.f, tc.by, "/src", false)
			if tc.want == nil {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
			assert.ErrorContains(t, err, "upload u already completed")
			assert.ErrorContains(t, err, "/src changed since, so --resume starts a new upload")
			for _, w := range tc.want {
				assert.ErrorContains(t, err, w)
			}
		})
	}
}

// TestUploadCompletedHolds_AnAnsweredPromptIsNoResumeFlag pins #1786 review
// round 7b (d): a run that answered "yes" at the resume prompt passed no
// --resume, so its refusal says "resuming", and that answering no starts the
// unencrypted new upload. It said "--resume starts a new upload", and to run
// without --resume.
func TestUploadCompletedHolds_AnAnsweredPromptIsNoResumeFlag(t *testing.T) {
	done := &pipeline.CompletedUploadError{UploadID: "u", Bucket: "b", Key: "p/uploads/u/manifest.json.gz"}
	keyed := &resume.UploadState{UploadID: "u", Bucket: "b", Prefix: "p", KMSKeyID: "alias/stored"}
	asked := resumeAsked{changed: func(string) bool { return false }}
	err := uploadCompletedHolds(nil, done, keyed, asked, "p", "/src", true).superseding(&manifest.Manifest{})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
	assert.ErrorContains(t, err, "/src changed since, so resuming it starts a new upload")
	assert.ErrorContains(t, err, "or answer no to the prompt to start an unencrypted new upload")
	assert.NotContains(t, err.Error(), "--resume")

	err = uploadCompletedHolds(nil, done, keyed, asked, "p", "/src", false).superseding(&manifest.Manifest{})
	require.Error(t, err)
	assert.ErrorContains(t, err, "/src changed since, so --resume starts a new upload")
	assert.ErrorContains(t, err, "or run the command without --resume to start an unencrypted new upload")
}

// TestStoredEncryption: what a completed upload was stored with is what its
// final manifest or its local state records, either one saying it is
// encrypted being taken (#1786 review round 7).
func TestStoredEncryption(t *testing.T) {
	plain := &pipeline.CompletedUploadError{UploadID: "u", Bucket: "b", Key: "p/uploads/u/manifest.json.gz"}
	sealedKey := &pipeline.CompletedUploadError{UploadID: "u", Bucket: "b", Key: "p/uploads/u/manifest.encrypted.json.gz"}
	recorded := &manifest.Manifest{Encryption: &manifest.EncryptionMetadata{DataKMSKeyID: "alias/m", ManifestEncrypted: true}}
	for _, tc := range []struct {
		name     string
		done     *pipeline.CompletedUploadError
		stored   *manifest.Manifest
		state    *resume.UploadState
		key      string
		manifest bool
	}{
		{"the manifest's record", plain, recorded, nil, "alias/m", true},
		{"no record, no state", plain, &manifest.Manifest{}, nil, "", false},
		{"the state's key", plain, &manifest.Manifest{}, &resume.UploadState{KMSKeyID: "alias/s"}, "alias/s", false},
		{"the manifest's key before the state's", plain, recorded, &resume.UploadState{KMSKeyID: "alias/s"}, "alias/m", true},
		{"an encrypted manifest's name", sealedKey, &manifest.Manifest{}, nil, "", true},
		{"the state's --encrypt-manifest", plain, &manifest.Manifest{}, &resume.UploadState{EncryptManifest: true}, "", true},
		{"no manifest read", plain, nil, nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			was := storedEncryption(tc.done, "p", tc.stored, tc.state)
			assert.Equal(t, "u", was.UploadID)
			assert.Equal(t, "b", was.Bucket)
			assert.Equal(t, "p", was.Prefix)
			assert.Equal(t, tc.key, was.KMSKeyID)
			assert.Equal(t, tc.manifest, was.EncryptManifest)
		})
	}
}

// TestResumeStorageClassOr_ATieredUploadRefusesAClass: create upload keeps a
// tiered upload's tiers, so a --storage-class on a resume of one would be
// taken and not used; it exits 2, in create upload's words (#1786 review
// round 7, I1).
func TestResumeStorageClassOr_ATieredUploadRefusesAClass(t *testing.T) {
	tiered := &resume.UploadState{UploadID: "u", StorageClass: "STANDARD",
		Settings: &resume.UploadSettings{Tier: &resume.TierSettings{HotDays: 30}}}
	_, err := resumeStorageClassOr(tiered, "GLACIER", true, true, "or run it without --resume to start a new upload")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
	assert.ErrorContains(t, err, "so --storage-class GLACIER would not be used; resume it without --storage-class, "+
		"or run it without --resume to start a new upload")
	got, err := resumeStorageClassOr(tiered, "STANDARD", false, true, "")
	require.NoError(t, err, "no --storage-class")
	assert.Equal(t, "STANDARD", got)
}
