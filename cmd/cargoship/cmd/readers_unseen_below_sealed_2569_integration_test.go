//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// ownFiles2569 returns the recorded paths of the files of upload id, an
// encrypted version under prefix, whose data is under its own root.
func ownFiles2569(t *testing.T, e *uploadEmulator, prefix, id string) []string {
	t.Helper()
	var m *manifest.Manifest
	for _, v := range encryptedVersions(t, e, prefix) {
		if v.UploadID == id {
			m = v
		}
	}
	require.NotNil(t, m, "upload %s is an encrypted version", id)
	var out []string
	for _, f := range m.Files {
		at := manifest.ResolveObjectKeyAt(m.Prefix, prefix, e.bucket, f.S3Key)
		if strings.HasPrefix(at, prefix+"/uploads/"+id+"/") {
			out = append(out, f.Path)
		}
	}
	require.NotEmpty(t, out, "upload %s has data of its own", id)
	return out
}

// assertUnseenRefused2569 checks what, a read's refusal (its error, or
// verify's output), err its error: upload sealed is unchecked for the data of
// upload below, which wasn't seen, whatever is trusted, and the refusal names
// both ways out (#2569).
func assertUnseenRefused2569(t *testing.T, what string, err error, below string) {
	t.Helper()
	require.Error(t, err, "no trust flag gets past data unseen below a sealed version:\n%s", what)
	assert.Contains(t, what, "couldn't be checked against how the data of upload "+below)
	assert.Contains(t, what, "wasn't seen")
	assert.Contains(t, what, "no trust flag gets past this")
	assert.Contains(t, what, "store upload "+below+"'s missing data objects again")
	assert.Contains(t, what, "or write a full version, which builds on none")
	assert.NotContains(t, what, "--trust-manifest-key", "no flag gets past it, so none is named")
	// #2573 review, N2: nor does running it again, as the hint said.
	assert.NotContains(t, what, retryCheckHint, "the objects stay missing")
	assert.Contains(t, what, lostDataHint)
}

// TestReaders_RefuseASealedVersionOverAVersionWhoseDataIsGone pins #2569 on
// the emulator, shapes D, A and B of its body. A dataset synced under kds
// (#2515's genuine2515) has a version sealed under ka, a planter's key,
// written over its first version g1: straight over it (D), over a
// deletion-only plant (A), or over a plant with data under ka (B). g1's data
// is then deleted. Nothing below the sealed version shows a key, so it passed
// on the seal key alone, and `restore` of its own file, the plant's payload,
// wrote it with no flag and no note, as browse did, and download wrote it
// before it failed on g1's. Every read refuses it now, whatever is trusted,
// and so does a writer under ka. (restore --all, and browse of every file,
// fail at the pre-flight HEAD of g1's objects, which 404s, before the guard
// reads anything, and write nothing either way.)
func TestReaders_RefuseASealedVersionOverAVersionWhoseDataIsGone(t *testing.T) {
	trusting := func(p *plant2515) []string {
		return []string{"--trust-manifest-key", p.ka, "--trust-manifest-key", p.kds, "--trust-plaintext-manifest"}
	}
	for _, shape := range []string{"D", "A", "B"} {
		t.Run(shape, func(t *testing.T) {
			p := genuine2515(t)
			e := p.e
			switch shape {
			case "D":
				// v3 straight over g1, with g2's manifest out of the way. The
				// writer under ka refuses g1's data under kds unless kds is
				// trusted; the planter writes the same objects by hand.
				e.deleteKeys(t, manifest.UploadKey(p.prefix, p.g2.UploadID, manifest.EncryptedManifestFileNameGZ))
				_, err := e.syncUnder(t, p.src, p.prefix, p.ka, "--trust-manifest-key", p.kds)
				require.NoError(t, err)
				ev := encryptedVersions(t, e, p.prefix)
				require.Len(t, ev, 1)
				require.Equal(t, p.g1.UploadID, ev[0].PreviousManifestID, "v3 builds on g1")
				p.v3 = ev[0].UploadID
			default:
				p.deletionOnly = shape == "A"
				p.plant(t)
			}
			gone := p.dataKeys(t, p.g1.UploadID)
			require.NotEmpty(t, gone)
			e.deleteKeys(t, gone...)
			url := p.url(p.v3)
			own := ownFiles2569(t, e, p.prefix, p.v3)

			t.Run("restore of its own file", func(t *testing.T) {
				for _, flags := range [][]string{nil, trusting(p)} {
					dest := t.TempDir()
					out, err := runOut(t, NewRestoreCmd(), append([]string{url, dest, "--file", own[0], "--region",
						testRegion}, flags...)...)
					t.Log(out)
					require.Error(t, err, "restore of %s, the sealed version's own file, with %v:\n%s", own[0], flags, out)
					assert.ErrorIs(t, err, manifest.ErrManifestUnchecked)
					assertUnseenRefused2569(t, err.Error(), err, p.g1.UploadID)
					assertNoFiles(t, dest)
				}
			})
			t.Run("download", func(t *testing.T) {
				dest := t.TempDir()
				out, err := runOut(t, NewDownloadCmd(), append([]string{url, dest, "--region", testRegion},
					trusting(p)...)...)
				t.Log(out)
				require.Error(t, err)
				assertUnseenRefused2569(t, err.Error(), err, p.g1.UploadID)
				assertNoFiles(t, dest)
			})
			t.Run("browse of its own file", func(t *testing.T) {
				dest := t.TempDir()
				out, err := runOut(t, newBrowseCmd(selectPaths(own[0])), append([]string{url, dest, "--region", testRegion},
					trusting(p)...)...)
				t.Log(out)
				require.Error(t, err)
				assertUnseenRefused2569(t, err.Error(), err, p.g1.UploadID)
				assertNoFiles(t, dest)
			})
			t.Run("verify --deep", func(t *testing.T) {
				out, err := runOut(t, NewVerifyCmd(), append([]string{url, "--deep", "--region", testRegion},
					trusting(p)...)...)
				t.Log(out)
				assertUnseenRefused2569(t, out, err, p.g1.UploadID)
				assert.NotContains(t, out, "Deep verification PASS")
			})
			t.Run("verify", func(t *testing.T) {
				out, _ := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
				t.Log(out)
				assert.Contains(t, out, "Manifest storage: not checked: ")
				assert.Contains(t, out, "couldn't be checked against how the data of upload "+p.g1.UploadID,
					"plain verify says so")
				assert.Contains(t, out, "❌ Data object missing: s3://"+e.bucket+"/"+gone[0], "and names what is missing")
				assert.NotContains(t, out, retryCheckHint, "#2573 review, N2: the objects stay missing")
				assert.Contains(t, out, "💡 "+lostDataHint)
			})
			t.Run("a writer under ka", func(t *testing.T) {
				versions := len(encryptedVersions(t, e, p.prefix))
				out, err := e.syncUnder(t, p.src, p.prefix, p.ka, trusting(p)...)
				require.Error(t, err, "a writer doesn't build on it:\n%s", out)
				assert.ErrorIs(t, err, manifest.ErrManifestUnchecked)
				assert.Contains(t, err.Error(), "upload "+p.g1.UploadID)
				assert.Contains(t, err.Error(), "wasn't seen")
				assert.Contains(t, err.Error(), "store upload "+p.g1.UploadID+"'s missing data objects again")
				assert.Len(t, encryptedVersions(t, e, p.prefix), versions, "nothing is written")
			})
		})
	}
}

// TestReaders_AGenuineVersionWhoseObjectsAreLostBelowASealedOne is #2569's
// accepted cost, and the ways out its refusal names. A genuine dataset
// under one key, a plaintext version v1 and a version v2 sealed over it,
// loses v1's objects. v2 is unchecked for every read, whatever is trusted,
// as for a planted chain, since nothing tells the two apart, and a writer
// doesn't build on it. Storing v1's objects again under the key makes reads
// and writers need no flag; so does writing a full version, for the new
// version, while v2 is still refused (#2573 review, N3).
func TestReaders_AGenuineVersionWhoseObjectsAreLostBelowASealedOne(t *testing.T) {
	for _, way := range []string{"store the objects again", "write a full version"} {
		t.Run(way, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			key := e.newKey(t)
			const prefix = "unseen-below-2569"
			src := writeSourceTree(t, map[string]string{
				"a.txt": "cargoship-test 2569 a\n",
				"b.txt": "cargoship-test 2569 b\n",
			})
			require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
			_, err := e.syncUnder(t, src, prefix, key)
			require.NoError(t, err)
			ev := encryptedVersions(t, e, prefix)
			require.Len(t, ev, 1)
			v1, v2 := ev[0].PreviousManifestID, ev[0].UploadID
			require.NotEmpty(t, v1)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
			own := ownFiles2569(t, e, prefix, v2)

			from := prefix + "/uploads/" + v1 + "/"
			lost := map[string][]byte{}
			for _, k := range e.keys(t, prefix) {
				if rest, ok := strings.CutPrefix(k, from); ok && !isFinalManifestName(rest) {
					obj, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
					require.NoError(t, err, k)
					body, err := io.ReadAll(obj.Body)
					_ = obj.Body.Close()
					require.NoError(t, err, k)
					lost[k] = body
					e.deleteKeys(t, k)
				}
			}
			require.NotEmpty(t, lost, "v1 has data")

			trusting := []string{"--trust-manifest-key", key, "--trust-plaintext-manifest"}
			for _, flags := range [][]string{nil, trusting} {
				dest := t.TempDir()
				out, err := runOut(t, NewRestoreCmd(), append([]string{url, dest, "--file", own[0], "--region",
					testRegion}, flags...)...)
				t.Log(out)
				require.Error(t, err, "restore of v2's own file with %v:\n%s", flags, out)
				assert.ErrorIs(t, err, manifest.ErrManifestUnchecked)
				assertUnseenRefused2569(t, err.Error(), err, v1)
				assertNoFiles(t, dest)
			}
			out, err := runOut(t, NewVerifyCmd(), append([]string{url, "--deep", "--region", testRegion}, trusting...)...)
			t.Log(out)
			assertUnseenRefused2569(t, out, err, v1)
			out, _ = runOut(t, NewVerifyCmd(), url, "--region", testRegion)
			t.Log(out)
			assert.Contains(t, out, "couldn't be checked against how the data of upload "+v1, "plain verify says so")
			_, err = e.syncUnder(t, src, prefix, key, "--trust-plaintext-manifest")
			require.Error(t, err, "a writer doesn't build on it either")
			assert.ErrorIs(t, err, manifest.ErrManifestUnchecked)
			require.Len(t, encryptedVersions(t, e, prefix), 1, "nothing is stored")

			switch way {
			case "store the objects again":
				for k, body := range lost {
					_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
						Body: bytes.NewReader(body), ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
						SSEKMSKeyId: aws.String(key)})
					require.NoError(t, err, k)
				}
			default:
				_, err = e.syncUnder(t, src, prefix, key, "--force")
				require.NoError(t, err, "a full version builds on none")
				ev = encryptedVersions(t, e, prefix)
				require.Len(t, ev, 2)
				full := ev[len(ev)-1] // the newest: encryptedVersions sorts oldest first
				require.Empty(t, full.PreviousManifestID, "a full version")
				// #2573 review, N3: only the new version reads; v2 builds on
				// v1 still, and a read that selects it is refused.
				out, err = runOut(t, NewVerifyCmd(), append([]string{url, "--deep", "--region", testRegion},
					trusting...)...)
				t.Log(out)
				assertUnseenRefused2569(t, out, err, v1)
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
