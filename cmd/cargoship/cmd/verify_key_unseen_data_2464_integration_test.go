//go:build integration

package cmd

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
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
	e, url, key, other, v1, v2, gone := keyOverStore2464(t)
	e.deleteKeys(t, gone...)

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
			assert.Equal(t, 1, strings.Count(out, "The manifest is not trusted"), "said once:\n%s", out)
			for _, s := range []string{"upload " + v1.UploadID, "upload " + v2.UploadID, key, other,
				"--trust-manifest-key " + other} {
				assert.Contains(t, notTrusted, s)
			}
		})
	}
}

// keyOverStore2464 stores #2464's dataset: a sync outside KMS, then one
// under key, then v1's manifest replaced by an encrypted one sealed under
// other. It returns v2's url, and the keys of v2's own data, gone.
func keyOverStore2464(t *testing.T) (e *uploadEmulator, url, key, other string, v1, v2 *manifest.Manifest, gone []string) {
	t.Helper()
	e = newUploadEmulator(t)
	key, other = e.newKey(t), e.newKey(t)
	const prefix = "keyunseen2464"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2464 a\n",
		"b.txt": "cargoship-test 2464 b\n",
	})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "c.txt", "cargoship-test 2464 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	vs := e.versionsUnder(t, prefix, 2)
	v1, v2 = vs[0], vs[1]
	require.Equal(t, v1.UploadID, v2.PreviousManifestID)

	e.deleteKeys(t, manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ))
	e.sealUnder(t, v1, other)
	gone = dataKeysOf(e.keys(t, prefix+"/uploads/"+v2.UploadID))
	require.NotEmpty(t, gone, "v2 stores data of its own")
	return e, "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID, key, other, v1, v2, gone
}

// TestVerify_ThePlaintextHeadsKeyIsJudgedWhenAHEADOfItsDataFails pins the
// #2491 review, Nit 1: a HEAD of v2's data that fails other than as missing
// or refused, here S3's 503 SlowDown, ended plain verify's walk. It said
// "Manifest storage: not checked", and nothing of the key, which dvc, list
// and info refuse or warn of. It now says the manifest is not trusted, once,
// naming both keys. Plain verify warns of a refusal, and exits 0, as for any
// (#1581).
//
// #2505: the HEAD that failed was printed inside the refusal, as a line of
// it, and nothing said the check was incomplete. It is a line of its own
// now, after the refusal: the storage check wasn't finished, why, and that
// running verify again may finish it.
func TestVerify_ThePlaintextHeadsKeyIsJudgedWhenAHEADOfItsDataFails(t *testing.T) {
	e, url, key, other, v1, v2, gone := keyOverStore2464(t)
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodHead || !strings.HasSuffix(r.URL.Path, "/"+gone[0]) {
			return false
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	})
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)

	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Data object missing", "nothing was found missing")
	_, notTrusted, ok := strings.Cut(out, "⚠️  The manifest is not trusted: ")
	require.True(t, ok, "plain verify says why the key is doubtful:\n%s", out)
	assert.Equal(t, 1, strings.Count(out, "The manifest is not trusted"), "said once:\n%s", out)
	notTrusted, unchecked, ok := strings.Cut(notTrusted, "\n   Manifest storage: not fully checked: ")
	require.True(t, ok, "a line of its own says the check is incomplete, after the refusal:\n%s", out)
	for _, s := range []string{"upload " + v1.UploadID, "upload " + v2.UploadID, key, other, "--trust-manifest-key " + other} {
		assert.Contains(t, notTrusted, s)
	}
	head := "HEAD s3://" + e.bucket + "/" + gone[0]
	assert.NotContains(t, notTrusted, head, "the failed HEAD isn't laid out as part of the refusal:\n%s", out)
	line, rest, _ := strings.Cut(unchecked, "\n")
	assert.Contains(t, line, head)
	assert.Contains(t, rest, "run verify again")
}
