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
// skipped it when S3 doesn't store it, but prune also deleted such an object
// at another key an earlier release stored it at, p//rest for p/rest. A
// plant over v1 naming a key S3 doesn't store had prune delete the object at
// the other one, exit 0: another upload's manifest, stored at that spelling.
// Since #3167 prune deletes an object only at the key a manifest names: it
// leaves one at another spelling of it in place and says nothing of it. An
// upload's manifest at p//uploads/, where a release before v0.58.0 stored
// it, is an upload the floor refuses: prune refuses, as it refuses beside
// any upload stored in a removed layout, with nothing changed. A plant that
// names a key in no upload's root records a form no release since v0.58.0
// writes (#3168), and is refused as it is read, with nothing changed.
func TestPrune_JudgesEveryKeyItDeletesAnObjectAt(t *testing.T) {
	tests := []struct {
		name string
		// plant stores what the row needs under prefix, given another
		// upload stored there, and returns the key the plant names, which
		// S3 doesn't store, and the key of the object at its other key.
		plant func(t *testing.T, e *uploadEmulator, prefix string, other *manifest.Manifest) (named, at string)
		// refused is set when what the plant stores is an upload the floor
		// refuses, so prune refuses the run.
		refused bool
		// recorded is set when the plant records a key of no form a
		// release since v0.58.0 writes, so prune refuses the run.
		recorded bool
	}{
		{name: "another upload's manifest under the prefix with an empty segment", refused: true,
			plant: func(t *testing.T, e *uploadEmulator, prefix string, other *manifest.Manifest) (string, string) {
				named := manifest.UploadKey(prefix, other.UploadID, manifest.ManifestFileNameGZ)
				at := prefix + "//uploads/" + other.UploadID + "/" + manifest.ManifestFileNameGZ
				e.putObject(t, at, string(e.objectBody(t, named)))
				e.deleteKeys(t, named)
				return named, at
			}},
		{name: "a key with an empty segment in no upload's root", recorded: true,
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
			v1, v2 := e.datasetOf2662(t, prefix)
			other := e.otherUpload2662(t, prefix)
			named, at := tt.plant(t, e, prefix, other)
			body := e.objectBody(t, at)
			e.plantKey2662(t, prefix, v1, named)
			require.False(t, e.stored2126(t, named), "S3 doesn't store %s", named)
			if tt.refused {
				before := e.keys(t, prefix)
				out, err := e.prune2614(t, prefix, v2.DatasetID)
				t.Log(out)
				assertPreFloorRefusal3167(t, e, out, err, at)
				assert.Equal(t, before, e.keys(t, prefix), "nothing written or deleted")
				return
			}
			if tt.recorded {
				before := e.keys(t, prefix)
				out, err := e.prune2614(t, prefix, v2.DatasetID)
				t.Log(out)
				require.Error(t, err, out)
				assert.ErrorContains(t, err, "the manifest is refused (#3168)")
				assert.Equal(t, before, e.keys(t, prefix), "nothing written or deleted")
				return
			}
			out, err := e.prune2614(t, prefix, v2.DatasetID)
			t.Log(out)
			require.NoError(t, err, out)
			assert.NotContains(t, out, at, "prune says nothing of a key it doesn't delete at")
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
// prefix, so that is every upload a manifest here can name. #3168: a
// manifest names a key of its prefix's uploads/ tree alone now, so a plant
// naming one of another prefix's upload is refused as it is read, the flag
// or not, and nothing is deleted.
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

			for _, dry := range []bool{true, false} {
				args := []string{"--allow-outside-objects"}
				if dry {
					args = append(args, "--dry-run")
				}
				out, err := e.prune2614(t, prefix, v2.DatasetID, args...)
				t.Log(out)
				require.Error(t, err, out)
				assert.ErrorContains(t, err, "the manifest is refused (#3168)", "dry run %v", dry)
				assert.Equal(t, body, e.objectBody(t, target), "dry run %v: the flag deleted %s", dry, target)
			}
			assert.True(t, e.stored2126(t, manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ)),
				"v1 is not pruned")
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
