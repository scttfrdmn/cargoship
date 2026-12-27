package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseWeakerEncryption_MoveToTheAWSManagedKey pins #2936: a write of
// the next version of a dataset whose data is under a customer managed key
// was refused only with no key; one under the AWS managed key alias/aws/s3
// (or its alias ARN) was taken as a rotation. Every principal in the account
// may use that key through S3, so s3:GetObject alone reads data stored under
// it. It is refused now, as a dropped key is, for sync, upload --incremental
// and an agent cycle alike, and names the recorded key only where a guard
// shows the data under it (#2844).
func TestRefuseWeakerEncryption_MoveToTheAWSManagedKey(t *testing.T) {
	const (
		cmk      = "arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
		aliasARN = "arn:aws:kms:us-east-1:111122223333:alias/aws/s3"
	)
	data := func(k string) *manifest.Manifest {
		return &manifest.Manifest{UploadID: "u1", Encryption: &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: k}}
	}
	for _, tc := range []struct {
		name    string
		prev    *manifest.Manifest
		key     string
		refused bool
	}{
		{"a customer key to the alias", data(cmk), "alias/aws/s3", true},
		{"a customer key to the alias ARN", data(cmk), aliasARN, true},
		{"a customer key's alias to the alias", data("alias/fleet"), "alias/aws/s3", true},
		{"padded with spaces", data(cmk), " alias/aws/s3 ", true},
		{"the AWS managed key kept", data("alias/aws/s3"), aliasARN, false},
		{"another customer key (rotation)", data(cmk), "alias/fleet-2", false},
		{"a plaintext predecessor", &manifest.Manifest{UploadID: "u0"}, "alias/aws/s3", false},
		{"a look-alike customer alias", data(cmk), "alias/aws/s3-archive", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseEncryptionDowngrade(tc.prev, tc.key, false, nil)
			if !tc.refused {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrUsage)
			assert.ErrorContains(t, err, strings.TrimSpace(tc.key)+", the AWS managed key")
			assert.ErrorContains(t, err, "s3:GetObject alone")
			assert.ErrorContains(t, err, "pass --kms-key-id with a customer managed key")
			assert.ErrorContains(t, err, "--force")
			assert.NotContains(t, err.Error(), cmk, "nothing shows the data under the recorded key, so it isn't named (#2844)")
		})
	}

	// #2844: the recorded key is named where a guard shows the data under it.
	err := refuseEncryptionDowngrade(data(cmk), "alias/aws/s3", false, func() string { return cmk })
	require.Error(t, err)
	assert.ErrorContains(t, err, "the previous version (upload u1) stored its data under KMS key "+cmk)

	// An agent cycle's way past is the config key, or drop_encryption.
	err = refuseWeakerEncryption(data(cmk), "the version this cycle builds on (upload u1)", fleetEncryptionWay(data(cmk)),
		"alias/aws/s3", false, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "s3_config.kms_key_id")
	assert.ErrorContains(t, err, "drop_encryption: true")
}
