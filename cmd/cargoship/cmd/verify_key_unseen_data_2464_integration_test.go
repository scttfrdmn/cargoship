//go:build integration

package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestVerify_ThePlaintextHeadsKeyIsJudgedWhenItsDataIsMissing pins #2464 on
// the emulator. A sync outside KMS, then one under K, then v1's manifest
// replaced by an encrypted one sealed under OTHER, and v2's own data
// removed. Plain verify HEADs v2's data to judge v2 against v1's envelope
// key, and found it missing, and v1's data outside KMS: it named the missing
// object and said nothing of the key, which a restore, dvc, list and info
// refuse. It now says the manifest is not trusted, naming both keys, beside
// what is missing.
func TestVerify_ThePlaintextHeadsKeyIsJudgedWhenItsDataIsMissing(t *testing.T) {
	e := newUploadEmulator(t)
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "keyunseen2464"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2464 a\n",
		"b.txt": "cargoship-test 2464 b\n",
	})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "c.txt", "cargoship-test 2464 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	vs := e.versionsUnder(t, prefix, 2)
	v1, v2 := vs[0], vs[1]
	require.Equal(t, v1.UploadID, v2.PreviousManifestID)

	e.deleteKeys(t, manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ))
	e.sealUnder(t, v1, other)
	gone := dataKeysOf(e.keys(t, prefix+"/uploads/"+v2.UploadID))
	require.NotEmpty(t, gone, "v2 stores data of its own")
	e.deleteKeys(t, gone...)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	for _, tc := range []struct {
		name  string
		trust bool
	}{
		{name: "refused"},
		{name: "both keys trusted", trust: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{url, "--region", testRegion}
			if tc.trust {
				args = append(args, "--trust-manifest-key", key+","+other)
			}
			out, err := runOut(t, NewVerifyCmd(), args...)
			require.Error(t, err, "v2's data is missing:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Contains(t, out, "❌ Data object missing: s3://"+e.bucket+"/"+gone[0]+": S3 has no object there")
			if tc.trust {
				assert.NotContains(t, out, "The manifest is not trusted")
				assert.Contains(t, out, "trusted on request (--trust-manifest-key ")
				return
			}
			_, notTrusted, ok := strings.Cut(out, "⚠️  The manifest is not trusted: ")
			require.True(t, ok, "plain verify says why the key is doubtful:\n%s", out)
			for _, s := range []string{"upload " + v1.UploadID, "upload " + v2.UploadID, key, other,
				"--trust-manifest-key " + other} {
				assert.Contains(t, notTrusted, s)
			}
		})
	}
}
