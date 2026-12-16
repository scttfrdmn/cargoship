package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestManifestKeys_TakesOneKeyEach pins --trust-manifest-key's value (#2300):
// a key ARN or key ID, repeatable; an alias is refused, since it names
// whichever key it points at now, and the refusal says how to find the ARN.
func TestManifestKeys_TakesOneKeyEach(t *testing.T) {
	const arn = "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	for _, tc := range []struct {
		in      string
		wantErr bool
	}{
		{in: arn},
		{in: " " + arn + " "},
		{in: "1234abcd-12ab-34cd-56ef-1234567890ab"},
		{in: "arn:aws:kms:us-west-2:111122223333:key/mrk-1234abcd"},
		{in: "alias/my-key", wantErr: true},
		{in: "arn:aws:kms:us-west-2:111122223333:alias/my-key", wantErr: true},
		{in: "arn:aws:s3:::bucket", wantErr: true},
		{in: "", wantErr: true},
	} {
		t.Run(tc.in, func(t *testing.T) {
			var k manifestKeys
			err := k.Set(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "describe-key")
				assert.Empty(t, k)
				return
			}
			require.NoError(t, err)
			require.Len(t, k, 1)
		})
	}
	var k manifestKeys
	require.NoError(t, k.Set(arn))
	require.NoError(t, k.Set("1234abcd-12ab-34cd-56ef-1234567890ab"))
	assert.Equal(t, arn+",1234abcd-12ab-34cd-56ef-1234567890ab", k.String(), "repeatable")

	// #2300 review: a comma list is the keys it lists, each checked, not one
	// key that names none.
	var list manifestKeys
	require.NoError(t, list.Set(arn+", 1234abcd-12ab-34cd-56ef-1234567890ab"))
	assert.Equal(t, manifestKeys{arn, "1234abcd-12ab-34cd-56ef-1234567890ab"}, list)
	var bad manifestKeys
	require.Error(t, bad.Set(arn+",alias/my-key"))
	assert.Empty(t, bad, "nothing is taken from a list with a key it refuses")
	require.Error(t, bad.Set(arn+","))
	assert.Empty(t, bad)
}

// TestVerify_RefusesAnAliasAsATrustedKey pins that an alias given to
// --trust-manifest-key is a flag error, which the root command exits 2 for,
// before anything is read.
func TestVerify_RefusesAnAliasAsATrustedKey(t *testing.T) {
	c := NewVerifyCmd()
	c.SetArgs([]string{"s3://b/p/uploads/u", "--trust-manifest-key", "alias/my-key"})
	c.SilenceUsage, c.SilenceErrors = true, true
	err := c.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid argument")
	assert.Contains(t, err.Error(), "doesn't name one KMS key")
}

// TestManifestTrustHint names the opt-out for each kind of refusal (#2300):
// --trust-plaintext-manifest doesn't trust a key, so a key's refusal names
// --trust-manifest-key, and both are named for both.
func TestManifestTrustHint(t *testing.T) {
	plain := &manifest.UnauthenticatedManifestError{UploadID: "v2"}
	sealed := &manifest.ManifestKeyError{UploadID: "v3", Key: "arn:aws:kms:us-west-2:111122223333:key/two"}
	assert.Equal(t, trustPlaintextHint, manifestTrustHint(plain))
	assert.Equal(t, trustKeyHint, manifestTrustHint(sealed))
	assert.Equal(t, trustPlaintextHint+"; "+trustKeyHint, manifestTrustHint(errors.Join(plain, sealed)))

	// #2404 review round 4, nit a: a check that couldn't run, for a failure
	// S3 or the network may not repeat, is run again, not trusted past.
	unchecked := &manifest.ManifestUncheckedError{UploadID: "v1", Err: errors.New("api error SlowDown")}
	assert.Equal(t, retryCheckHint, manifestTrustHint(unchecked))
	assert.Equal(t, trustKeyHint+"; "+retryCheckHint, manifestTrustHint(errors.Join(sealed, unchecked)))
}
