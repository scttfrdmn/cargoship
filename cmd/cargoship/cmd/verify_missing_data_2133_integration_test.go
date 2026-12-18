//go:build integration

package cmd

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestVerify_ADataObjectItFindsMissingFails pins #2133. Without --deep,
// verify HEADs a few of the data objects a plaintext manifest names, to see
// how they are stored (#1581). When S3 had none of them, it said "Manifest
// storage: not checked: … the data object isn't there", then "Validation:
// PASS", and exited 0, though a restore of that object fails. It names each
// key now, and fails. A HEAD S3 refuses shows nothing missing (S3 refuses a
// HEAD of a missing object to a caller without s3:ListBucket), so verify
// still says "not checked" and passes.
func TestVerify_ADataObjectItFindsMissingFails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		direct  bool
		refused bool // S3 refuses the HEAD of the object removed
	}{
		{name: "a chunk"},
		{name: "a direct file, the first sampled", direct: true},
		{name: "a chunk whose HEAD S3 refuses", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "lost"
			var m *manifest.Manifest
			var url string
			if tc.direct {
				out, err := e.upload(t, outputTree(t), prefix, "--force-direct-upload")
				require.NoError(t, err, out)
				ms := e.manifestsUnder(t, prefix)
				require.Len(t, ms, 1)
				m, url = ms[0], "s3://"+e.bucket+"/"+prefix+"/uploads/"+ms[0].UploadID
				require.Len(t, m.Files, 2, "the test needs a second file, which is found")
			} else {
				m, url = e.uploadChunked(t, prefix)
				require.Len(t, m.Chunks, 1)
			}
			at := manifest.NewObjectKeys(m, prefix)
			var key string
			if tc.direct {
				key = at.Key(m.Files[0].S3Key)
			} else {
				key = at.Key(m.Chunks[0].S3Key)
			}
			require.Contains(t, e.keys(t, prefix), key)
			e.deleteKeys(t, key)
			if tc.refused {
				proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method != http.MethodHead || !strings.Contains(r.URL.Path, "/shard-") {
						return false
					}
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(http.StatusForbidden)
					return true
				})
				cargoconfig.ClearGlobalCache()
				t.Cleanup(cargoconfig.ClearGlobalCache)
			}

			for _, mode := range []string{"", "--quick"} {
				args := []string{url, "--region", testRegion}
				if mode != "" {
					args = append(args, mode)
				}
				out, err := runOut(t, NewVerifyCmd(), args...)
				missing := "❌ Data object missing: s3://" + e.bucket + "/" + key + ": S3 has no object there"
				if tc.refused {
					require.NoError(t, err, out)
					assert.Contains(t, out, "Manifest storage: not checked: HEAD s3://"+e.bucket+"/"+key, mode)
					assert.Contains(t, out, "✅ Validation: PASS", mode)
					assert.NotContains(t, out, "Data object missing", mode)
					// #2527 review round 2: a retry doesn't get past S3's
					// refusal, so the line says none.
					assert.NotContains(t, out, retryCheckHint, mode)
					continue
				}
				require.Error(t, err, "verify %s of an upload whose data object %s is gone:\n%s", mode, key, out)
				assert.Equal(t, ExitError, ExitCode(err), mode)
				assert.Contains(t, out, missing, mode)
				assert.Contains(t, out, "❌ Validation: FAIL", mode)
				assert.Contains(t, out, "S3 has no object at 1 of the keys it names", mode)
				assert.NotContains(t, out, "✅ Validation: PASS", mode)
				if !tc.direct {
					assert.Contains(t, out, "Manifest storage: not checked: no data object it looked for was found (HEAD s3://"+e.bucket+"/"+key+
						": the data object isn't there)", mode)
				}
			}
		})
	}
}
