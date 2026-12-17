//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestVerify_NamesDataMissingBelowARefusedVersion pins #2404 review round 8,
// R1, on the emulator. A dataset synced twice under a KMS key lost v1's first
// data object, and v2's data was stored again outside KMS, as a copy to a
// bucket whose default is SSE-S3 stores it: after v2's manifest (refused as
// stored over, #2397), or before v2's manifest was stored again outside KMS
// too (refused by how it is stored, as it records the key, #2404 review item
// 4). Plain verify said the manifest is not trusted, and exited 0: its HEADs
// ended at v2, so v1's missing object went unnamed (#2133). It names it now,
// beside the warning, and fails.
func TestVerify_NamesDataMissingBelowARefusedVersion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest bool // v2's manifest is stored again outside KMS too, after its data
		reason   string
	}{
		{name: "v2's data stored again outside KMS", reason: "or stored over, since its manifest was written"},
		{name: "v2's data, then its manifest, stored again outside KMS", manifest: true,
			reason: "records its data stored with SSE-KMS under"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			key := e.newKey(t)
			const prefix = "missing-below-2404"
			src := writeSourceTree(t, map[string]string{
				"a.txt": "cargoship-test 2404 a\n",
				"b.txt": "cargoship-test 2404 b\n",
			})
			require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
			touchFile(t, src, "c.txt", "cargoship-test 2404 c\n", time.Now().Add(-time.Hour))
			require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			v1, v2 := vs[0].UploadID, vs[1].UploadID

			dataOf := func(id string) []string {
				from := prefix + "/uploads/" + id + "/"
				var out []string
				for _, k := range e.keys(t, prefix) {
					if rest, ok := strings.CutPrefix(k, from); ok && !isFinalManifestName(rest) {
						out = append(out, k)
					}
				}
				require.NotEmpty(t, out, "upload %s has data", id)
				return out
			}
			dated := func(k string) time.Time {
				out, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
				require.NoError(t, err, k)
				return aws.ToTime(out.LastModified)
			}
			// S3 dates an object to the second: store each after the last.
			after := func(k string) {
				time.Sleep(time.Until(dated(k).Add(1100 * time.Millisecond)))
			}
			outsideKMS := func(k string) {
				_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
					CopySource: aws.String(e.bucket + "/" + k), ServerSideEncryption: s3types.ServerSideEncryptionAes256,
					MetadataDirective: s3types.MetadataDirectiveCopy})
				require.NoError(t, err, k)
			}

			lost := dataOf(v1)[0]
			e.deleteKeys(t, lost)
			m2 := manifest.UploadKey(prefix, v2, manifest.ManifestFileNameGZ)
			after(m2)
			data := dataOf(v2)
			for _, k := range data {
				outsideKMS(k)
			}
			if tc.manifest {
				after(data[len(data)-1])
				outsideKMS(m2)
				require.False(t, dated(data[0]).After(dated(m2)), "v2's data predates its manifest")
			} else {
				require.True(t, dated(data[0]).After(dated(m2)), "v2's data is dated after its manifest")
			}

			out, err := runOut(t, NewVerifyCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v2, "--region", testRegion)
			t.Log(out)
			require.Error(t, err, "a data object missing fails verify, whatever the warning:\n%s", out)
			assert.Contains(t, out, "❌ Data object missing: s3://"+e.bucket+"/"+lost)
			assert.Contains(t, out, "The manifest is not trusted")
			assert.Contains(t, out, tc.reason)
			assert.Contains(t, out, "❌ Validation: FAIL")
		})
	}
}
