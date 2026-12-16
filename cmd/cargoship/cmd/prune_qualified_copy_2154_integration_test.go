//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// fixture2154 is a cross-version archive fixture (tests/e2e/testdata/
// archives, #322): what a released binary stored, under objects/, and its
// fixture.json.
type fixture2154 struct {
	dir string
	// UploadID and Prefix are fixture.json's.
	UploadID    string `json:"upload_id"`
	Prefix      string `json:"prefix"`
	ManifestKey string `json:"manifest_key"`
}

// loadFixture2154 reads the fixture of release version's chunked upload.
func loadFixture2154(t *testing.T, version string) fixture2154 {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "tests", "e2e", "testdata", "archives", version, "chunked")
	data, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	require.NoError(t, err)
	f := fixture2154{dir: dir}
	require.NoError(t, json.Unmarshal(data, &f))
	return f
}

// bucket is the bucket the fixture's manifest records, which its chunk keys
// name.
func (f fixture2154) bucket(t *testing.T) string {
	t.Helper()
	m, err := manifest.LoadManifestFromFile(filepath.Join(f.dir, "objects", filepath.FromSlash(f.ManifestKey)))
	require.NoError(t, err)
	require.NotEmpty(t, m.Bucket)
	return m.Bucket
}

// store puts each object of the fixture in bucket, at its key.
func (f fixture2154) store(t *testing.T, e *uploadEmulator, bucket string) {
	t.Helper()
	root := filepath.Join(f.dir, "objects")
	require.NoError(t, filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(bucket),
			Key: aws.String(filepath.ToSlash(rel)), Body: bytes.NewReader(data)})
		return err
	}))
}

// TestPrune_RefusesACopyWhoseChunkKeysNameAnotherBucket pins #2154. A
// release before v0.16.0 (format 2.0) recorded each chunk's key with the
// bucket it uploaded to in it, as a path-style URL here (v0.14.0 and v0.15.0,
// from the released binaries, #322). Such a version copied into another
// bucket, at the same prefix, and a version written on it there, are pruned
// there: prune checked each version's recorded prefix, not its bucket, so it
// compacted them. The compaction records the bucket prune runs in (#2090),
// which its old entries' keys don't name, so its chunk keys resolve to
// objects that don't exist. prune now refuses it before it writes or deletes
// anything. A copy whose keys don't name a bucket, as every release from
// v0.16.0 records them, is still pruned in the bucket it is copied to
// (TestPrune_PrunesADatasetCopiedFromAnotherBucketThere,
// TestPrune_CompactsAnOldRootChainRestorably), and so is this chain in the
// bucket its keys name. A prune of the copy that compacts nothing, as one
// keeping both versions doesn't, isn't refused (the #2437 review, N1): it
// has nothing to prune, as before.
func TestPrune_RefusesACopyWhoseChunkKeysNameAnotherBucket(t *testing.T) {
	for _, tc := range []struct {
		version string
		copied  bool // stored in another bucket than the one its keys name
		keep    int  // --keep-last, of the two versions
	}{
		{"v0.14.0", true, 1}, {"v0.15.0", true, 1}, {"v0.15.0", false, 1}, {"v0.15.0", true, 2},
	} {
		name := tc.version + ", in another bucket"
		if !tc.copied {
			name = tc.version + ", in the bucket its keys name"
		}
		if tc.keep > 1 {
			name += ", keeping both"
		}
		t.Run(name, func(t *testing.T) {
			f := loadFixture2154(t, tc.version)
			e := newUploadEmulator(t) // the copy's bucket, which the fixture's keys don't name
			if !tc.copied {
				e.useBucket(t, f.bucket(t))
			}
			f.store(t, e, e.bucket)

			// V2, on the copy: chunked, as V1 is (prune refuses a mixed
			// chain), and from another directory than V1's, which the
			// fixture's machine had.
			src := writeSourceTree(t, map[string]string{"added.txt": strings.Repeat("cargoship-test 2154\n", 6<<20/20)})
			prev := filepath.Join(f.dir, "objects", filepath.FromSlash(f.ManifestKey))
			out, err := e.upload(t, src, f.Prefix, "--incremental", "--prev-manifest", prev, "--allow-mixed-roots", "--direct-upload=false")
			require.NoError(t, err, out)
			v2 := e.newUploadID(t, f.Prefix, f.UploadID)
			before := objectsUnder2090(t, e.s3, e.bucket, f.Prefix)

			out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+f.Prefix, "--dataset-id", f.UploadID,
				"--keep-last", strconv.Itoa(tc.keep), "--force", "--allow-mixed-roots", "--region", testRegion)
			if tc.keep > 1 {
				require.NoError(t, err, "a prune that compacts nothing isn't refused:\n%s", out)
				assert.Contains(t, out, "Nothing to prune")
				assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, f.Prefix), "nothing written or deleted")
				return
			}
			if !tc.copied {
				require.NoError(t, err, "pruned where its keys point:\n%s", out)
				assert.Empty(t, e.manifest2151(t, f.Prefix, v2).PreviousManifestID, "V2 is compacted")
				return
			}
			require.Error(t, err, "a copy whose chunk keys name another bucket isn't pruned:\n%s", out)
			assert.Contains(t, err.Error(), "prune does not yet support a copy whose keys name the bucket it was copied from")
			assert.Contains(t, err.Error(), "compacting version "+v2+" merges version "+f.UploadID)
			assert.Contains(t, err.Error(), "keep the dataset unpruned here")
			for _, s := range []string{f.UploadID, `"` + f.bucket(t) + `"`, `"` + e.bucket + `"`} {
				assert.Contains(t, err.Error(), s)
			}
			assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, f.Prefix), "nothing written or deleted")
			m2 := e.manifest2151(t, f.Prefix, v2)
			assert.Equal(t, f.UploadID, m2.PreviousManifestID, "V2 still builds on V1")
		})
	}
}
