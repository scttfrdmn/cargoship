package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestKeysRefusal_AHEADThatFailedNamesNoKeyToTrust pins #2421's review 3,
// item 5: when the only refusal of the commands that read manifests alone
// is a HEAD of a plaintext manifest that failed (ErrManifestUnchecked),
// dvc export, list, info and the dataset commands told the user to pass
// --trust-manifest-key, which can't clear it. They name it only for a key
// refused.
func TestKeysRefusal_AHEADThatFailedNamesNoKeyToTrust(t *testing.T) {
	unchecked := fmt.Errorf("upload v2: %w", manifest.ErrManifestUnchecked)
	keyed := &manifest.ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/manifest.encrypted.json.gz",
		Key: "arn:aws:kms:us-west-2:111122223333:key/one", Want: "arn:aws:kms:us-west-2:111122223333:key/two", Parent: "v0",
		Sealed: true}

	for _, tc := range []struct {
		name string
		err  error
		hint bool
	}{
		{name: "a HEAD that failed", err: unchecked},
		{name: "a key refused", err: keyed, hint: true},
		{name: "both", err: errors.Join(keyed, unchecked), hint: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w bytes.Buffer
			err := keysRefusal(&w, "reading the manifest", nil, tc.err)
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.err)
			var shown bytes.Buffer
			warnManifestKeys(&shown, nil, tc.err)
			if tc.hint {
				assert.Contains(t, err.Error(), trustKeyHint)
				assert.Contains(t, shown.String(), trustKeyHint)
				return
			}
			assert.NotContains(t, err.Error(), "--trust-manifest-key", "no key trusted clears a HEAD that failed")
			assert.NotContains(t, shown.String(), "--trust-manifest-key", "no key trusted clears a HEAD that failed")
		})
	}
}
