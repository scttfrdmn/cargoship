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

	"github.com/scttfrdmn/cargoship/internal/floor"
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

// TestBudgetReconcile_CountsACompactedVersionAsV054Did pinned #2689 review
// round 4, item 2, against v0.51.1's two prunes of a direct dataset stored
// at archives//dataset: the one that kept two versions, the compacted one
// and the head built on it, and the one that kept the head alone, which it
// compacted. Every manifest of those fixtures was written by a release
// before the format floor (#3166): reconcile reads each listed manifest on
// its own, and each is refused, with the one message, so it counts none of
// that upload's data and leaves its entry unmeasured, as it does for any
// manifest it can't read.
func TestBudgetReconcile_CountsACompactedVersionAsV054Did(t *testing.T) {
	const fixtures = "../../../tests/e2e/testdata/archives/v0.51.1/"
	for _, tc := range []struct {
		set    string
		listed []int // the uploads whose manifests the fixture stores, by their index in upload_ids
	}{
		{set: "cleaned-direct-compacted", listed: []int{1, 2}},
		{set: "cleaned-direct-compacted-head", listed: []int{2}},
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

			var warned bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), f, "b", fx.Prefix, &warned)
			require.NoError(t, err)
			require.False(t, missing)
			got = withoutSmall(t, got)
			require.Len(t, got, len(tc.listed), "%v", got)
			for _, i := range tc.listed {
				id := fx.UploadIDs[i]
				assert.Contains(t, warned.String(), `warning: the manifest "s3://b/archives//dataset/uploads/`+id+
					`/manifest.json.gz" can't be read: `+floor.ManifestRefusal("manifest").Error()+`, so reconcile counts none of upload "`+id+
					`"'s data, and leaves any entry of it unmeasured (manifest_only)`)
				u, ok := got[id]
				require.True(t, ok, "upload %s is listed", id)
				assert.True(t, u.Manifest, id)
				assert.Empty(t, u.Data, "%s: none of its data is counted", id)
				assert.NotEmpty(t, u.Unmeasured, "%s: its entry is left unmeasured", id)
			}
			assert.Equal(t, len(tc.listed), bytes.Count(warned.Bytes(), []byte(floor.Message)), "one refusal for each manifest")
		})
	}
}

// TestPrintKeptMergedFiles pins #2689 review round 4's Kept line for delete
// and prune: the files of the uploads a prune before v0.52.0 merged into a
// compacted version are said apart, by the uploads they are of, each key
// listed, a rooted one's too, and the rest of what is kept is returned, in
// order, for the lines that say it. Nothing merged prints nothing.
func TestPrintKeptMergedFiles(t *testing.T) {
	merged := map[string]bool{"x/y/uploads/v1/files/data.bin": true, "x/y/uploads/v2/files/notes.txt": true,
		"x/y/uploads/v1/files/more.txt": true, "/x/y/uploads/v4/files/a.txt": true}
	for _, tc := range []struct {
		name       string
		kept, rest []string
		says       string // "" for nothing
	}{
		{name: "two uploads' files", kept: []string{"x/y/uploads/v1/files/data.bin", "x//y/uploads/v3/shard-0/chunk-0.tar.zst",
			"x/y/uploads/v2/files/notes.txt", "x/y/uploads/v1/files/more.txt"},
			rest: []string{"x//y/uploads/v3/shard-0/chunk-0.tar.zst"},
			says: "⚠️ Kept:             3 files of uploads v1, v2, which a prune before v0.52.0 merged into a version it compacted"},
		{name: "two uploads' files, the later first", kept: []string{"x/y/uploads/v2/files/notes.txt",
			"x/y/uploads/v1/files/data.bin"},
			says: "⚠️ Kept:             2 files of uploads v1, v2, which a prune before v0.52.0 merged into a version it compacted"},
		{name: "one rooted file", kept: []string{"/x/y/uploads/v4/files/a.txt"},
			says: "⚠️ Kept:             1 file of upload v4, which a prune before v0.52.0 merged"},
		{name: "none merged", kept: []string{"x//y/uploads/v3/a", "x//y/uploads/v3/b"},
			rest: []string{"x//y/uploads/v3/a", "x//y/uploads/v3/b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			rest := printKeptMergedFiles(&out, "b", "x//y", tc.kept, func(k string) bool { return merged[k] })
			assert.Equal(t, tc.rest, rest)
			if tc.says == "" {
				assert.Empty(t, out.String())
				return
			}
			assert.Contains(t, out.String(), tc.says)
			assert.Contains(t, out.String(), "not deleted, since a manifest under the prefix as typed can name them too")
			for _, k := range tc.kept {
				if merged[k] {
					assert.Contains(t, out.String(), "     - s3://b/"+k+"\n")
				}
			}
		})
	}
}

// TestPrunedMergedFile pins what prune asks of its pruned versions for that
// line (#2689 review round 4): whether a key is a file of an upload a prune
// before v0.52.0 merged into one of them, as the read that loaded it marked
// it (manifest.ObjectKeys.CompactedRootFile). The plan's manifests here are
// built, not read, so none is marked, and nothing is a merged file: a
// version's own file, a key of the merged shape, or a key no version names.
func TestPrunedMergedFile(t *testing.T) {
	m := &manifest.Manifest{Version: "2.3", UploadID: "v3", DatasetID: "v1", Prefix: "x//y", SourcePath: "/src",
		Files: []manifest.FileEntry{
			{Path: "/src/data.bin", S3Key: "x/y/uploads/v1/files/data.bin"},
			{Path: "/src/more.txt", S3Key: "x/y/uploads/v3/files/more.txt"},
		}}
	merged := prunedMergedFile(&manifest.PrunePlan{Prune: []*manifest.Manifest{m}})
	for _, k := range []string{"x/y/uploads/v1/files/data.bin", "x//y/x/y/uploads/v1/files/data.bin",
		"x/y/uploads/v3/files/more.txt", "x//y/uploads/v9/files/z"} {
		assert.False(t, merged(k), k)
	}
	assert.False(t, prunedMergedFile(&manifest.PrunePlan{})("x/y/uploads/v1/files/data.bin"), "no pruned version")
}

// TestMergedFilesNote pins what verify without --deep says of the files a
// prune before v0.52.0 merged into a dataset from older uploads, none of
// which it reads (#2689 review round 6): how many, that each is checked
// against its SHA-256 when it is read, and that --deep checks them now.
// A dataset with none says nothing of them.
func TestMergedFilesNote(t *testing.T) {
	assert.Empty(t, mergedFilesNote(0))
	assert.Equal(t, "ℹ️  Merged files: 1 file a prune before v0.52.0 merged into this dataset from an older upload is "+
		"checked against its recorded SHA-256 when it is read, and verify --deep checks it now\n\n", mergedFilesNote(1))
	assert.Equal(t, "ℹ️  Merged files: 2 files a prune before v0.52.0 merged into this dataset from older uploads are "+
		"checked against their recorded SHA-256 when they are read, and verify --deep checks them now\n\n",
		mergedFilesNote(2))
}

// TestMergedReadyWhy pins why a download's job stays ready when merged
// files it refused failed (#2689 review round 12, 2): alone, or beside the
// files readyWhy counts, and readyWhy's own words with none.
func TestMergedReadyWhy(t *testing.T) {
	assert.Equal(t, readyWhy(2, 1), mergedReadyWhy(2, 1, 0))
	assert.Equal(t, "1 file(s) a prune before v0.52.0 merged into the version were refused, each for the reason "+
		"given, and only they failed", mergedReadyWhy(0, 0, 1))
	assert.Equal(t, "2 file(s) a prune before v0.52.0 merged into the version were refused, each for the reason "+
		"given, 1 object(s) couldn't be checked, and 0 file(s) --skip-existing kept were gone by the time they would "+
		"be read, and only those files failed", mergedReadyWhy(1, 0, 2))
	stats := &manifest.RestoreStats{Failed: 1, Errors: []string{"/src/a: refused"}}
	assert.False(t, onlyUnchecked(stats, 1))
	assert.True(t, onlyUncheckedOr(stats, 1, map[string]bool{"/src/a: refused": true}))
}
