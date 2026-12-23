package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPruneDataKeys pins prune's --trust-manifest-key (#2657): key ARNs and
// key IDs, as readers take them, and "none", which names no key and vouches
// for a kept chain under no KMS key; anything else is refused.
func TestPruneDataKeys(t *testing.T) {
	const arn = "arn:aws:kms:us-east-1:123456789012:key/0f3c2a4e-2657-4c1a-9a7e-2a1b3c4d5e6f"
	const id = "0f3c2a4e-2657-4c1a-9a7e-2a1b3c4d5e70"
	for _, tc := range []struct {
		name    string
		vals    []string
		keys    []string
		none    bool
		refused string
	}{
		{name: "a key ARN", vals: []string{arn}, keys: []string{arn}},
		{name: "none", vals: []string{"none"}, none: true},
		{name: "a comma list of both", vals: []string{arn + ", none," + id}, keys: []string{arn, id}, none: true},
		{name: "repeated", vals: []string{"none", arn}, keys: []string{arn}, none: true},
		{name: "an alias", vals: []string{"alias/cargoship-test-2657"}, refused: "or none for data under no KMS key"},
		{name: "None, in any case", vals: []string{"None"}, none: true},
		{name: "a name with a colon", vals: []string{"arn:cargoship-test"}, refused: "doesn't name one KMS key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var k pruneDataKeys
			var err error
			for _, v := range tc.vals {
				if err = k.Set(v); err != nil {
					break
				}
			}
			if tc.refused != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tc.refused)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.keys, []string(k.keys))
			assert.Equal(t, tc.none, k.none)
		})
	}
}
