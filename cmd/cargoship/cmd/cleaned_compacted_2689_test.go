package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rootRefusingTargets is keyTargets, with a file of a compacted version's
// root whose read couldn't check it among its targets (#2689 review, 2).
type rootRefusingTargets struct {
	keyTargets
	err error
}

func (r rootRefusingTargets) CompactedRootErr([]string) error { return r.err }

// headCountingS3 is frozenS3, counting its HEADs.
type headCountingS3 struct {
	frozenS3
	heads int
}

func (f *headCountingS3) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.heads++
	return f.frozenS3.HeadObject(ctx, in, opts...)
}

// TestGlacierPreflight_RefusesAFileItCantTellIsTheDatasets pins #2689
// review, 2, for restore and browse: their pre-flight refuses a restore of a
// file of a compacted version's root that the read couldn't check, with the
// read's error, before it HEADs anything, and requests nothing.
func TestGlacierPreflight_RefusesAFileItCantTellIsTheDatasets(t *testing.T) {
	denied := errors.New("list s3://b/x/y/uploads/: AccessDenied")
	client := &headCountingS3{}
	run := restoreRun{se: rootRefusingTargets{err: denied}, targets: []string{"a.tar.zst"}}
	_, err := glacierPreflight(context.Background(), io.Discard, s3pkg.NewGlacierRestorer(client, 0), "b", run,
		s3pkg.RestoreTierStandard, 0)
	require.ErrorIs(t, err, denied)
	assert.Contains(t, err.Error(), "restore failed: ")
	assert.Contains(t, err.Error(), "nothing was read, and no retrieval was requested")
	assert.Zero(t, client.heads, "HEADs")
	assert.Zero(t, client.restores, "retrievals")
}

// TestCompactedRootErr_NoneForAManifestWithNoSuchFile: verify's check finds
// nothing to refuse in a manifest whose files are its own.
func TestCompactedRootErr_NoneForAManifestWithNoSuchFile(t *testing.T) {
	m := &manifest.Manifest{Version: "2.2", UploadID: "v2", DatasetID: "v1", Prefix: "x//y", SourcePath: "/src",
		Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: "x//y/uploads/v2/files/a.txt"}}}
	require.NoError(t, compactedRootErr(m, "x//y"))
}

// TestTagDataObject_NeverTagsACompactedRootFile pins #2689 review, 3, for
// lifecycle: a file of a compacted version's root is never tagged, and the
// refusal says why, without reading it.
func TestTagDataObject_NeverTagsACompactedRootFile(t *testing.T) {
	o := dataObject{key: "x/y/uploads/v1/files/data.bin", cleaned: true, own: true, root: true}
	tagged, err := tagDataObject(context.Background(), nil, nil, "b", o, false)
	require.Error(t, err)
	assert.False(t, tagged)
	assert.Contains(t, err.Error(), "not tagged at x/y/uploads/v1/files/data.bin")
	assert.Contains(t, err.Error(), "a file of an upload a prune before v0.52.0 merged into a version it compacted")
	assert.NotContains(t, err.Error(), "shaped like an upload's chunk")
}

// TestBudgetReconcile_CountsACompactedVersionAsV054Did pins #2689 review
// round 4, item 2. Reconcile reads each listed manifest on its own, and
// lists none of the cleaned prefix's trees for it (markCompactedAncestors
// runs on the readers' loads alone), so a compacted version's entries of the
// uploads a prune before v0.52.0 merged into it resolve under the prefix as
// typed, as v0.54.0 resolved them. The version is refused, as v0.54.0
// refused it: none of its data counted, its entry left unmeasured, with the
// warning that the key is in neither of its roots, not that it is shaped
// like an upload's own object, as OwnObjectInCleanedPrefix reports such a
// file for the readers. Each of v0.51.1's two prunes: the one that kept two
// versions, whose head, built on the compacted one, is counted, and the one
// that kept the head alone, which it compacted.
func TestBudgetReconcile_CountsACompactedVersionAsV054Did(t *testing.T) {
	const fixtures = "../../../tests/e2e/testdata/archives/v0.51.1/"
	for _, tc := range []struct {
		set    string
		merged int // the upload whose merged entry the warning names
		counts map[int]map[string]cost.ListedClass
	}{
		{set: "cleaned-direct-compacted", counts: map[int]map[string]cost.ListedClass{2: {"STANDARD": {Bytes: 47, Objects: 1,
			Oldest: cleanedAt, Newest: cleanedAt}}}},
		{set: "cleaned-direct-compacted-head"},
	} {
		t.Run(tc.set, func(t *testing.T) {
			dir := filepath.Join(fixtures, tc.set)
			raw, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
			require.NoError(t, err)
			var fx struct {
				Prefix           string   `json:"prefix"`
				KeyPrefix        string   `json:"key_prefix"`
				CleanedKeyPrefix string   `json:"cleaned_key_prefix"`
				UploadIDs        []string `json:"upload_ids"`
			}
			require.NoError(t, json.Unmarshal(raw, &fx))
			f := &fakeBuckets{pageSize: 1000}
			for sub, keyPrefix := range map[string]string{"objects": fx.KeyPrefix, "objects-cleaned": fx.CleanedKeyPrefix} {
				root := filepath.Join(dir, sub)
				require.NoError(t, filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
					if err != nil || info.IsDir() {
						return err
					}
					rel, err := filepath.Rel(root, p)
					if err != nil {
						return err
					}
					body, err := os.ReadFile(p)
					if err != nil {
						return err
					}
					storeBody2095(f, keyPrefix+filepath.ToSlash(rel), body)
					return nil
				}))
			}
			ids := fx.UploadIDs
			compacted := ids[1]
			if tc.counts == nil {
				compacted = ids[2]
			}

			var warned bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), f, "b", fx.Prefix, &warned)
			require.NoError(t, err)
			require.False(t, missing)
			assert.Equal(t, `warning: the manifest "s3://b/archives//dataset/uploads/`+compacted+`/manifest.json.gz" records a `+
				`file at "archives//dataset/archives/dataset/uploads/`+ids[tc.merged]+`/files/data.bin", which is in neither of `+
				`the upload's roots, "archives//dataset/uploads/`+compacted+`/" and "archives/dataset/uploads/`+compacted+`/", so `+
				`reconcile counts none of upload "`+compacted+`"'s data, and leaves any entry of it unmeasured (manifest_only): a `+
				`direct upload before v0.52.0 may have stored files of it under "archives/dataset", and a count without them would `+
				`book them as deleted`+"\n", warned.String())
			// Other is its .pre-compact.bak, the prune's backup.
			want := map[string]cost.ListedUpload{compacted: {Manifest: true, Other: 1, Newest: cleanedAt, Unmeasured: `a direct upload ` +
				`before v0.52.0 may have stored files of it under "archives/dataset", which reconcile can't count (a warning says ` +
				`why), so it counts none of its data: a count without them would book them as deleted`}}
			for i, data := range tc.counts {
				want[ids[i]] = cost.ListedUpload{Manifest: true, Newest: cleanedAt, Data: data}
			}
			assert.Equal(t, want, withoutSmall(t, got))
		})
	}
}
