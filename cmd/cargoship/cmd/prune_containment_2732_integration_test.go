//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_JudgesEveryKeyItDeletesAnObjectAt pins #2732 review finding 1:
// #2662's check judged only the key a pruned version's manifest names, and
// skipped it when S3 doesn't store it, but prune also deletes such an object
// at the other keys an earlier release stored it at: its pre-#1012 twin,
// p//rest for p/rest, and the copy a resume kept under the prefix with its
// // collapsed (#2126). A plant over v1 naming a key S3 doesn't store had
// prune delete the object at the other one, exit 0: another upload's
// manifest, stored at its pre-#1012 spelling, and another upload's file at
// the key a direct upload before #2052 stored it. Prune now judges each key
// it deletes such an object at: it refuses, with nothing changed, and
// --allow-outside-objects leaves the object in place. It deletes no twin of
// a key outside every upload's root, where no release stored one.
func TestPrune_JudgesEveryKeyItDeletesAnObjectAt(t *testing.T) {
	tests := []struct {
		name string
		// plant stores what the row needs under prefix, given another
		// upload stored there, and returns the key the plant names, which
		// S3 doesn't store, and the key of the object at its other key.
		plant func(t *testing.T, e *uploadEmulator, prefix string, other *manifest.Manifest) (named, at string)
		// cleaned is set when the row's prefix needs an interior "//".
		cleaned bool
		// refused is whether prune refuses: else it leaves the object at
		// the other key in place and prunes the rest.
		refused bool
		why     string
	}{
		{name: "another upload's manifest at its pre-#1012 spelling", refused: true, why: "manifest object",
			plant: func(t *testing.T, e *uploadEmulator, prefix string, other *manifest.Manifest) (string, string) {
				named := manifest.UploadKey(prefix, other.UploadID, manifest.ManifestFileNameGZ)
				at := prefix + "//uploads/" + other.UploadID + "/" + manifest.ManifestFileNameGZ
				e.putObject(t, at, string(e.objectBody(t, named)))
				e.deleteKeys(t, named)
				return named, at
			}},
		{name: "another upload's file where a direct upload before #2052 stored it", cleaned: true, refused: true,
			why: "whose manifest is stored there",
			plant: func(t *testing.T, e *uploadEmulator, prefix string, other *manifest.Manifest) (string, string) {
				named := manifest.UploadKey(prefix, other.UploadID, "files/extra.txt")
				at, _, ok := manifest.CleanedCopyKey(prefix, named)
				require.True(t, ok, "%s has a copy under the prefix cleaned", named)
				e.putObject(t, at, "cargoship-test 2732 another upload's file\n")
				return named, at
			}},
		{name: "the twin of a key in no upload's root",
			plant: func(t *testing.T, e *uploadEmulator, prefix string, _ *manifest.Manifest) (string, string) {
				named := prefix + "/notes/keep.txt"
				at := prefix + "//notes/keep.txt"
				e.putObject(t, at, "cargoship-test 2732 not the dataset's\n")
				return named, at
			}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("prune-keys-2732-%c-%d", 'a'+i, time.Now().UnixNano())
			if tt.cleaned {
				e.versioned2126(t) // the two spellings apart, as the #2126 pins keep them
				prefix += "//j"
			}
			v1, v2 := e.datasetOf2662(t, prefix)
			other := e.otherUpload2662(t, prefix)
			named, at := tt.plant(t, e, prefix, other)
			body := e.objectBody(t, at)
			e.plantKey2662(t, prefix, v1, named)
			require.False(t, e.stored2126(t, named), "S3 doesn't store %s", named)
			url := "s3://" + e.bucket + "/" + at

			if tt.refused {
				for _, dry := range []bool{true, false} {
					var args []string
					if dry {
						args = append(args, "--dry-run")
					}
					out, err := e.prune2614(t, prefix, v2.DatasetID, args...)
					t.Log(out)
					if !assert.Error(t, err, "dry run %v: prune passed, exit 0", dry) {
						continue
					}
					assert.Equal(t, ExitError, ExitCode(err), "%v", err)
					assert.ErrorContains(t, err, "so nothing was changed")
					assert.ErrorContains(t, err, url)
					assert.ErrorContains(t, err, tt.why)
					require.True(t, e.stored2126(t, at), "dry run %v: %s is as it was", dry, at)
				}
			}
			// With the flag where prune refuses: it leaves the object as
			// another upload's. Without it elsewhere: there is nothing to
			// refuse, as prune deletes nothing outside a root.
			var args []string
			if tt.refused {
				args = append(args, "--allow-outside-objects")
			}
			out, err := e.prune2614(t, prefix, v2.DatasetID, args...)
			t.Log(out)
			require.NoError(t, err, out)
			if tt.refused {
				assert.Contains(t, out, url, "the prune names what it leaves")
			}
			require.True(t, e.stored2126(t, at), "prune deleted %s, the object at another key of %s", at, named)
			assert.Equal(t, body, e.objectBody(t, at))
			assert.False(t, slices.ContainsFunc(deletionTestVersions(t, e, prefix), func(m *manifest.Manifest) bool {
				return m.UploadID == v1.UploadID
			}), "v1 is pruned")
		})
	}
}

// TestPrune_TheFlagTakesNothingOfAnotherUploadUnderThePrefix pins #2732
// review finding 2: --allow-outside-objects says it never deletes another
// upload's objects or manifest, but prune looked for an upload's root only
// in the prefix's own uploads/ trees. A manifest names any key under the
// prefix, so another dataset's upload stored at a prefix inside it, its
// manifest and its objects, and, from a dataset at the bucket root, another
// prefix's upload, were "in no upload's root", and the flag deleted them,
// exit 0. The flag now leaves an object in place in the root of any upload
// whose manifest is stored there, at any depth: a key resolves under the
// prefix, so that is every upload a manifest here can name.
func TestPrune_TheFlagTakesNothingOfAnotherUploadUnderThePrefix(t *testing.T) {
	tests := []struct {
		name string
		// root is set for a dataset at the bucket root.
		root bool
		// target returns the key the plant names, of an upload it stores
		// at another prefix, given the dataset's.
		target func(t *testing.T, e *uploadEmulator, prefix string) string
	}{
		{name: "an upload's manifest under a prefix inside this one",
			target: func(t *testing.T, e *uploadEmulator, prefix string) string {
				other := e.otherUpload2662(t, prefix+"/sub")
				return manifest.UploadKey(prefix+"/sub", other.UploadID, manifest.ManifestFileNameGZ)
			}},
		{name: "an object in the root of an upload under a prefix inside this one",
			target: func(t *testing.T, e *uploadEmulator, prefix string) string {
				other := e.otherUpload2662(t, prefix+"/sub")
				k := manifest.UploadKey(prefix+"/sub", other.UploadID, "extra.txt")
				e.putObject(t, k, "cargoship-test 2732 another upload's\n")
				return k
			}},
		{name: "another prefix's upload, from a dataset at the bucket root", root: true,
			target: func(t *testing.T, e *uploadEmulator, prefix string) string {
				other := e.otherUpload2662(t, prefix+"q")
				return manifest.UploadKey(prefix+"q", other.UploadID, manifest.ManifestFileNameGZ)
			}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			named := fmt.Sprintf("prune-flag-2732-%c-%d", 'a'+i, time.Now().UnixNano())
			prefix := named
			if tt.root {
				prefix = ""
			}
			v1, v2 := e.datasetOf2662(t, prefix)
			target := tt.target(t, e, named)
			body := e.objectBody(t, target)
			e.plantKey2662(t, prefix, v1, target)
			url := "s3://" + e.bucket + "/" + target

			for _, dry := range []bool{true, false} {
				args := []string{"--allow-outside-objects"}
				if dry {
					args = append(args, "--dry-run")
				}
				out, err := e.prune2614(t, prefix, v2.DatasetID, args...)
				t.Log(out)
				require.NoError(t, err, out)
				assert.Contains(t, out, "Not deleted: 1 object(s)", "dry run %v", dry)
				assert.Contains(t, out, url)
				assert.Equal(t, body, e.objectBody(t, target), "dry run %v: the flag deleted %s", dry, target)
			}
			assert.False(t, slices.ContainsFunc(e.versions2662(t, prefix), func(m *manifest.Manifest) bool {
				return m.UploadID == v1.UploadID
			}), "v1 is pruned")
		})
	}
}

// TestPrune_RefusesAVersionWhoseManifestRecordsAnotherUploadID pins what
// #2732 review finding 3 asked: the roots prune takes for a pruned version's
// own are those of the upload ID its manifest records, and a manifest stored
// at uploads/<id>/ that records another ID would have made that upload's
// root its own. The reader binds the two: a final manifest that records
// another ID than its key's is refused (manifest.DownloadFromS3WithOptions,
// #1426), so prune refuses, as for any manifest it can't read (#919), with
// nothing changed, and the upload whose ID the plant records is as it was.
func TestPrune_RefusesAVersionWhoseManifestRecordsAnotherUploadID(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("prune-id-2732-%d", time.Now().UnixNano())
	v1, v2 := e.datasetOf2662(t, prefix)
	other := e.otherUpload2662(t, prefix)
	planted := *v1
	planted.UploadID = other.UploadID
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	before := e.keys(t, prefix)

	for _, dry := range []bool{true, false} {
		var args []string
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, v2.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v: prune read a manifest that records another upload ID", dry)
		assert.ErrorContains(t, err, "could not be read")
		assert.ErrorContains(t, err, "records upload ID "+other.UploadID)
		assert.Equal(t, before, e.keys(t, prefix), "dry run %v: nothing written or deleted", dry)
	}
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + other.UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, "the upload the plant records is as it was:\n%s", out)
}
