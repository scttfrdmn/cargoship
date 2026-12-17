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

// TestStoredOverBelowASealedVersion_NoTrustFlagGetsPastIt pins #2541's case
// C on the emulator. A dataset synced under K, plaintext (v1) and then with
// --encrypt-manifest (v2), has v1's data stored again outside KMS, after
// v1's manifest: data stored over (#2397), which s3:PutObject alone can do.
// v2 is judged by the key of each data below it (#2515), and that key isn't
// shown. A read refused v2 under K alone, which --trust-manifest-key K got
// past, and with it any key v1's data was under, as a writer with
// --trust-plaintext-manifest did. No trust flag gets past it now. The ways
// out are the ones the refusal names: store the data again under K, or write
// a full version, which builds on none, after which reads and writers need
// no flag.
func TestStoredOverBelowASealedVersion_NoTrustFlagGetsPastIt(t *testing.T) {
	for _, way := range []string{"store it again under the key", "write a full version"} {
		t.Run(way, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			key := e.newKey(t)
			const prefix = "stored-over-below-2541"
			src := writeSourceTree(t, map[string]string{
				"a.txt": "cargoship-test 2541 a\n",
				"b.txt": "cargoship-test 2541 b\n",
			})
			require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
			_, err := e.syncUnder(t, src, prefix, key)
			require.NoError(t, err)
			ev := encryptedVersions(t, e, prefix)
			require.Len(t, ev, 1)
			v1, v2 := ev[0].PreviousManifestID, ev[0].UploadID
			require.NotEmpty(t, v1)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2

			from := prefix + "/uploads/" + v1 + "/"
			var data []string
			for _, k := range e.keys(t, prefix) {
				if rest, ok := strings.CutPrefix(k, from); ok && !isFinalManifestName(rest) {
					data = append(data, k)
				}
			}
			require.NotEmpty(t, data, "v1 has data")
			// S3 dates an object to the second: store it again after v1's
			// manifest.
			head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ))})
			require.NoError(t, err)
			time.Sleep(time.Until(aws.ToTime(head.LastModified).Add(1100 * time.Millisecond)))
			restore := func(in *s3.CopyObjectInput) {
				for _, k := range data {
					in.Key, in.CopySource, in.MetadataDirective = aws.String(k), aws.String(e.bucket+"/"+k),
						s3types.MetadataDirectiveCopy
					in.Bucket = aws.String(e.bucket)
					_, err := e.s3.CopyObject(ctx, in)
					require.NoError(t, err, k)
				}
			}
			restore(&s3.CopyObjectInput{ServerSideEncryption: s3types.ServerSideEncryptionAes256})

			trusting := []string{"--trust-manifest-key", key, "--trust-plaintext-manifest"}
			// what is the refusal's text: a restore's error, verify --deep's
			// output, which its error, ErrSilent, leaves it to.
			assertRefused := func(t *testing.T, what string, err error) {
				t.Helper()
				require.Error(t, err, "no trust flag gets past data stored over below a sealed version:\n%s", what)
				assert.Contains(t, what, "couldn't be checked against how the data of upload "+v1)
				assert.Contains(t, what, "no trust flag gets past this")
				assert.NotContains(t, what, "--trust-manifest-key", "no flag gets past it, so none is named")
			}
			out, err := runOut(t, NewVerifyCmd(), append([]string{url, "--deep", "--region", testRegion}, trusting...)...)
			t.Log(out)
			assertRefused(t, out, err)
			assert.Contains(t, out, "Deep verification FAIL")
			out, err = runOut(t, NewRestoreCmd(), append([]string{url, t.TempDir(), "--all", "--region", testRegion},
				trusting...)...)
			t.Log(out)
			require.Error(t, err)
			assert.ErrorIs(t, err, manifest.ErrManifestUnchecked)
			assertRefused(t, err.Error(), err)
			out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion)
			t.Log(out)
			assert.Contains(t, out, "couldn't be checked against how the data of upload "+v1, "plain verify says so")
			_, err = e.syncUnder(t, src, prefix, key, "--trust-plaintext-manifest")
			require.Error(t, err, "a writer doesn't build on it either")
			assert.ErrorIs(t, err, manifest.ErrManifestUnchecked)
			assert.ErrorIs(t, err, manifest.ErrDataStoredOver)
			require.Len(t, encryptedVersions(t, e, prefix), 1, "nothing is stored")

			switch way {
			case "store it again under the key":
				restore(&s3.CopyObjectInput{ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
					SSEKMSKeyId: aws.String(key)})
			default:
				_, err = e.syncUnder(t, src, prefix, key, "--force")
				require.NoError(t, err, "a full version builds on none")
				ev = encryptedVersions(t, e, prefix)
				require.Len(t, ev, 2)
				full := ev[len(ev)-1] // the newest: encryptedVersions sorts oldest first
				require.Empty(t, full.PreviousManifestID, "a full version")
				url = "s3://" + e.bucket + "/" + prefix + "/uploads/" + full.UploadID
			}
			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			t.Log(out)
			require.NoError(t, err, "a read needs no flag:\n%s", out)
			assert.Contains(t, out, "Deep verification PASS")
			out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--all", "--region", testRegion)
			require.NoError(t, err, out)
			_, err = e.syncUnder(t, src, prefix, key)
			require.NoError(t, err, "and a writer needs none")
		})
	}
}
