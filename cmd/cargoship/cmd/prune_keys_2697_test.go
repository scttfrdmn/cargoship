package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestOperatorKeys pins the #2697 review, round 3, 3: --kms-key-id adds to
// storage.kms_key_id, and takes more than one key, each named once.
func TestOperatorKeys(t *testing.T) {
	const flag, config = "--kms-key-id", "storage.kms_key_id in the config file"
	for _, tc := range []struct {
		name   string
		flag   []string
		config string
		want   []givenKey
	}{
		{name: "none"},
		{name: "the config file's", config: "k1", want: []givenKey{{"k1", config}}},
		{name: "the flag's", flag: []string{"k2"}, want: []givenKey{{"k2", flag}}},
		{name: "the flag's, and the config file's", flag: []string{"k2", "k3"}, config: "k1",
			want: []givenKey{{"k2", flag}, {"k3", flag}, {"k1", config}}},
		{name: "each once, as the flag names it", flag: []string{"k1", " k1 ", ""}, config: "k1",
			want: []givenKey{{"k1", flag}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, operatorKeys(tc.flag, tc.config))
		})
	}
}

// TestTrustedUnder pins the #2697 review, round 5, 3: on a trusted run, what
// CompactionKey found shows a manifest's KMS key to be the data's, or why it
// can't. Nothing found to show it by, as for a sealed chain, showed nothing
// to dataUnder, and the manifest was under any key unchecked.
func TestTrustedUnder(t *testing.T) {
	const key, other = "arn:aws:kms:us-east-1:123456789012:key/k1", "arn:aws:kms:us-east-1:123456789012:key/k2"
	kms := func(k string) manifest.ObjectEncryption {
		return manifest.ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: k}
	}
	storedOver := fmt.Errorf("data: %w", manifest.ErrDataStoredOver)
	for _, tc := range []struct {
		name    string
		enc     manifest.ObjectEncryption
		unkeyed bool
		err     error
		under   bool
		unshown error
	}{
		{name: "data under the key", enc: kms(key), under: true},
		{name: "data under another key", enc: kms(other)},
		{name: "data outside KMS, or none found", unkeyed: true},
		{name: "data under more than one key, the key one of them", err: &manifest.CompactionKeysError{
			Keys: []string{other, key}}, under: true},
		{name: "data under more than one key, none of them the key", err: &manifest.CompactionKeysError{
			Keys: []string{other}}},
		{name: "data stored over", err: storedOver, unshown: storedOver},
		{name: "a sealed chain, or none", unshown: errNoKeyShown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			under, unshown := trustedUnder(tc.enc, tc.unkeyed, tc.err, key)
			assert.Equal(t, tc.under, under)
			assert.Equal(t, tc.unshown, unshown)
		})
	}
}

// TestUnshownBy pins that a refusal says why the data's key can't be shown,
// and that another error is returned as it is.
func TestUnshownBy(t *testing.T) {
	w := &writersKeyError{what: "the backup of its manifest", key: "k"}
	err := unshownBy(w, errNoKeyShown)
	assert.ErrorContains(t, err, "nothing shows the data the compaction names to be under that key")
	assert.ErrorContains(t, err, errNoKeyShown.Error())
	wrapped := &writersKeyError{key: "k"}
	_ = unshownBy(fmt.Errorf("wrapped: %w", wrapped), errNoKeyShown)
	assert.ErrorIs(t, wrapped.unshown, errNoKeyShown, "wrapped too")

	other := errors.New("cargoship-test 2697: other")
	assert.Equal(t, other, unshownBy(other, errNoKeyShown))
	plain := &writersKeyError{key: "k"}
	assert.Equal(t, error(plain), unshownBy(plain, nil))
	assert.NoError(t, plain.unshown)
}
