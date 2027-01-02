package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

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
