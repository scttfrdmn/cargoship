package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRefuseWeakerEncryption_NamesOnlyAShownKey pins #2844 below the
// commands: the refusal of a write without a KMS key names the key the
// version's manifest records only when a guard showed its data stored under
// that key, and otherwise says to pass the key the data is stored under,
// naming none. shown is asked only for that refusal.
func TestRefuseWeakerEncryption_NamesOnlyAShownKey(t *testing.T) {
	const arn = "arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	const id, other = "1234abcd-12ab-34cd-56ef-1234567890ab", "arn:aws:kms:us-east-1:111122223333:key/other"
	const alias = "alias/dataset"
	for _, tc := range []struct {
		name, recorded, shown string
		noGuard, named        bool
	}{
		{name: "no guard", recorded: arn, noGuard: true},
		{name: "nothing shown", recorded: arn},
		{name: "shown under the key recorded", recorded: arn, shown: arn, named: true},
		{name: "shown under the key recorded, by its ID", recorded: id, shown: arn, named: true},
		{name: "shown under another key", recorded: arn, shown: other},
		{name: "an alias recorded", recorded: alias, shown: arn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := &manifest.Manifest{UploadID: "u1",
				Encryption: &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: tc.recorded}}
			asked := 0
			shown := func() string { asked++; return tc.shown }
			if tc.noGuard {
				shown = nil
			}
			err := refuseEncryptionDowngrade(prev, "", false, shown)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
			assert.ErrorContains(t, err, "pass --kms-key-id to keep encrypting this dataset, or --force")
			if tc.named {
				assert.ErrorContains(t, err, "the previous version (upload u1) stored its data under KMS key "+tc.recorded+";")
				assert.NotContains(t, err.Error(), "the key its data is stored under")
			} else {
				assert.NotContains(t, err.Error(), tc.recorded, "the key the manifest records isn't named")
				assert.ErrorContains(t, err, "the previous version (upload u1) records that its data is under a KMS key;")
				assert.ErrorContains(t, err, "The key to give is the key its data is stored under, which a HEAD of one "+
					"of its data objects shows (aws s3api head-object reports it as SSEKMSKeyId)")
				assert.ErrorContains(t, err, "The key its manifest records isn't named")
			}
			if tc.shown != "" {
				assert.NotContains(t, err.Error(), other, "nor the key shown, when it isn't the one recorded")
			}
			if !tc.noGuard {
				assert.Equal(t, 1, asked)
			}

			asked = 0
			require.NoError(t, refuseEncryptionDowngrade(prev, other, false, shown), "a run with a key")
			sealed := &manifest.Manifest{UploadID: "u1", Encryption: &manifest.EncryptionMetadata{Enabled: true,
				DataKMSKeyID: tc.recorded, ManifestEncrypted: true}}
			assert.ErrorContains(t, refuseEncryptionDowngrade(sealed, other, false, shown), "has an encrypted manifest")
			assert.Zero(t, asked, "shown is asked only for the refusal that names the key")
		})
	}
}

// TestStartedKey pins which key a refusal of the new upload that supersedes
// a completed one may name (#2844): the one this machine's resume state
// records too, as the upload was started under it.
func TestStartedKey(t *testing.T) {
	const arn = "arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	const id = "1234abcd-12ab-34cd-56ef-1234567890ab"
	was := &resume.UploadState{UploadID: "u", KMSKeyID: arn}
	assert.Empty(t, startedKey(was, nil), "no local state: the final manifest alone records it")
	assert.Empty(t, startedKey(was, &resume.UploadState{UploadID: "u"}), "a state with no key")
	assert.Empty(t, startedKey(was, &resume.UploadState{UploadID: "u", KMSKeyID: "alias/other"}), "another key")
	assert.Equal(t, arn, startedKey(was, &resume.UploadState{UploadID: "u", KMSKeyID: arn}))
	assert.Equal(t, arn, startedKey(was, &resume.UploadState{UploadID: "u", KMSKeyID: id}), "by its ID")
	assert.Empty(t, startedKey(&resume.UploadState{UploadID: "u"}, &resume.UploadState{UploadID: "u"}), "no key")
}

// TestSupersedeEncryption_NamesNoUnstartedKey pins #2844 for a resume that
// finds its upload completed and its source changed since: with no key it
// may name (startedKey), the refusal names KEY, the key the data is stored
// under, in the place of the key the final manifest records.
func TestSupersedeEncryption_NamesNoUnstartedKey(t *testing.T) {
	const k = "arn:aws:kms:us-east-1:111122223333:key/recorded"
	const advice = "KEY is the key its data is stored under, which a HEAD of one of its data objects shows"
	keyed := &resume.UploadState{UploadID: "u", Bucket: "b", Prefix: "p", KMSKeyID: k}
	sealed := &resume.UploadState{UploadID: "u", Bucket: "b", Prefix: "p", KMSKeyID: k, EncryptManifest: true}
	for _, tc := range []struct {
		name       string
		was        *resume.UploadState
		f          encryptionFlags
		by         string
		want       []string
		noAdvice   bool
		describeAs string
	}{
		{name: "a KMS key", was: keyed, describeAs: "stored with a KMS key, and",
			want: []string{"so it would be stored without a KMS key. Pass --kms-key-id KEY to store it encrypted as before"}},
		{name: "--encrypt-manifest", was: sealed, describeAs: "stored with a KMS key and an encrypted manifest, and",
			want: []string{"Pass --kms-key-id KEY --encrypt-manifest to store it encrypted as before"}},
		{name: "--encrypt-manifest, --kms-key-id", was: sealed, f: encryptionFlags{kmsKeyID: "alias/run", keySet: true},
			describeAs: "stored with a KMS key and an encrypted manifest, and", noAdvice: true,
			want: []string{"Pass --encrypt-manifest to store it encrypted as before"}},
		{name: "create, a KMS key", was: keyed, by: resumeByCreate, describeAs: "stored with a KMS key, and",
			want: []string{"so it would be stored without one. Pass --kms-key-id KEY to store it encrypted as before"}},
		{name: "create, --encrypt-manifest", was: sealed, by: resumeByCreate,
			describeAs: "stored with a KMS key and an encrypted manifest, and",
			want:       []string{"Run `cargoship upload /src s3://b/p --kms-key-id KEY --encrypt-manifest`"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := supersedeEncryption(tc.was, "", tc.f, tc.by, "/src", false)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
			assert.NotContains(t, err.Error(), k, "the key the final manifest records isn't named")
			assert.ErrorContains(t, err, "upload u already completed, "+tc.describeAs)
			for _, w := range tc.want {
				assert.ErrorContains(t, err, w)
			}
			if tc.noAdvice {
				assert.NotContains(t, err.Error(), "KEY", "it names no KEY to pass")
				return
			}
			assert.ErrorContains(t, err, advice)
			assert.ErrorContains(t, err, "The key its final manifest records isn't named: this machine's resume "+
				"state of the upload doesn't record it, and whoever stored that manifest chose it")
		})
	}
}

// TestResumeEncryptionNamed_NamesNoUnstartedKey pins the #2846 review: a
// resume's refusal over the key an upload was started with names that key
// only as named, as create upload --resume of a completed upload with no
// local state names none of the key its final manifest records. Named, each
// refusal reads as resumeEncryptionOr's.
func TestResumeEncryptionNamed_NamesNoUnstartedKey(t *testing.T) {
	const k, other = "arn:aws:kms:us-east-1:111122223333:key/recorded", "arn:aws:kms:us-east-1:111122223333:key/other"
	const restart = "or run it without --resume to start a new upload"
	started := &resume.UploadState{UploadID: "u", KMSKeyID: k}
	for _, tc := range []struct {
		name         string
		f            encryptionFlags
		named, plain string // in the refusal, named and with none named
	}{
		{"--kms-key-id \"\"", encryptionFlags{keySet: true},
			"was started with --kms-key-id " + k + `, and --kms-key-id "" would store the rest without it; resume it without the flag`,
			`was started with a KMS key, and --kms-key-id "" would store the rest without it; resume it without the flag`},
		{"storage.kms_key_id names another", encryptionFlags{kmsKeyID: other, configKeyID: other},
			"resume it with --kms-key-id " + k + ", which overrides the config file",
			"resume it with the key it was started with, passed as --kms-key-id, which overrides the config file"},
		{"--kms-key-id names another", encryptionFlags{kmsKeyID: other, keySet: true},
			"resume it with the same key, written as it was then (" + k + ": an alias, key ID or ARN of the same key " +
				"counts as another), or without --kms-key-id to take it",
			"was started with a KMS key, not --kms-key-id " + other + "; resume it with the key it was started with, " +
				"written as it was then (an alias, key ID or ARN of the same key counts as another), or without " +
				"--kms-key-id to take it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := resumeEncryptionNamed(started, tc.f, restart, k)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
			assert.ErrorContains(t, err, tc.named)
			_, _, orErr := resumeEncryptionOr(started, tc.f, restart)
			assert.EqualError(t, orErr, err.Error(), "named, it reads as resumeEncryptionOr's")

			_, _, err = resumeEncryptionNamed(started, tc.f, restart, "")
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
			assert.NotContains(t, err.Error(), k, "the key the final manifest records isn't named")
			assert.ErrorContains(t, err, tc.plain)
			assert.ErrorContains(t, err, restart+". The key it was started with is the key its data is stored under")
		})
	}
	key, _, err := resumeEncryptionNamed(started, encryptionFlags{}, restart, "")
	require.NoError(t, err, "a run that names no key takes the one it was started with")
	assert.Equal(t, k, key)
}
