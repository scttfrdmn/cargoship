package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
