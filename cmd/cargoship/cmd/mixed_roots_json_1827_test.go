package cmd

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

func TestMixedRootsAsJSON(t *testing.T) {
	v1, v2, compacted, same := mixedChainManifests()

	got := chainMixedRoots(v2, []*manifest.Manifest{v2, v1}).asJSON()
	require.NotNil(t, got)
	assert.Equal(t, []mixedRootJSON{
		{SourcePath: "/data/B", UploadIDs: []string{v2.UploadID}},
		{SourcePath: "/data/A", UploadIDs: []string{v1.UploadID}},
	}, got.Roots)
	assert.Nil(t, got.Outside)

	got = chainMixedRoots(compacted, nil).asJSON()
	require.NotNil(t, got)
	assert.Empty(t, got.Roots)
	assert.Equal(t, &outsideRootJSON{SourcePath: "/data/B", Files: 2, First: "/data/A/x.txt"}, got.Outside)

	assert.Nil(t, chainMixedRoots(same, []*manifest.Manifest{same, v1}).asJSON(), "one root: no field")
}

func TestWithJSONField(t *testing.T) {
	v1, v2, _, _ := mixedChainManifests()
	doc, err := v2.ToJSON()
	require.NoError(t, err)
	mr := chainMixedRoots(v2, []*manifest.Manifest{v2, v1}).asJSON()

	got, err := withJSONField(doc, "mixed_source_roots", mr)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(got, bytes.TrimSuffix(doc, []byte("\n}"))),
		"the manifest's members come first, as ToJSON wrote them:\n%s", got)
	// Its members, not a manifest a reader reads: the fixture's keys aren't
	// this release's forms (manifest.FromJSON refuses them).
	var m struct {
		UploadID string `json:"upload_id"`
	}
	require.NoError(t, json.Unmarshal(got, &m), "still the manifest")
	assert.Equal(t, v2.UploadID, m.UploadID)
	var field struct {
		MixedSourceRoots mixedRootsJSON `json:"mixed_source_roots"`
	}
	require.NoError(t, json.Unmarshal(got, &field))
	assert.Equal(t, *mr, field.MixedSourceRoots)

	got, err = withJSONField([]byte("{}"), "k", 1)
	require.NoError(t, err)
	assert.JSONEq(t, `{"k": 1}`, string(got))

	_, err = withJSONField([]byte("[1]"), "k", 1)
	assert.Error(t, err, "not an object")
}
