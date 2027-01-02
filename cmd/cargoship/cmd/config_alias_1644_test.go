package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigAliasesAndNonScalars_UploadReadsOrRefuses pins #1644 through the
// CLI. The issue's repro: security: *sec, with sec setting
// require_encryption: true, read as no security section, so upload went on to
// the bucket with no KMS key. It now enforces the setting and refuses the run
// for want of a key, exit 2. A list where storage.kms_key_id takes one value
// read as no key; it is now refused, exit 2, naming the key.
func TestConfigAliasesAndNonScalars_UploadReadsOrRefuses(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))

	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		// #3171 review: through an alias of a read key's value. An anchor
		// under a name nothing reads is refused, as any such key is.
		{"require_encryption through an alias", "magika:\n  enabled: &t true\nsecurity:\n  require_encryption: *t\n",
			[]string{"sets security.require_encryption", "needs a KMS key"}},
		{"require_encryption through an alias of a template", "x-common: &sec\n  require_encryption: true\nsecurity: *sec\n",
			[]string{"x-common.require_encryption (line 2)", "is not a key CargoShip reads"}},
		{"require_encryption through a merge key", "base: &b\n  require_encryption: true\nsecurity:\n  <<: *b\n",
			[]string{"base.require_encryption (line 2)", "is not a key CargoShip reads"}},
		{"kms_key_id as a list", "storage:\n  kms_key_id: [alias/lab]\n",
			[]string{"storage.kms_key_id takes one value, not a list"}},
		// Review round 2: the file walk followed this for 2^64 paths, so
		// every command hung before it could refuse the file.
		{"a recursive alias", "a: &a {b: *a, c: *a}\n", []string{"a recursive alias"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := unparseableConfigHome(t, tc.text)
			out, err := runRoot(t, "upload", src, "s3://b/p", "--quiet")
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), path)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
		})
	}
}
