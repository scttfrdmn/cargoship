package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestManifestSealed pins #2452: a version is one with an encrypted manifest
// when its content records it or when its read was of an encrypted manifest
// object, which CargoShip seals only for content that records it.
func TestManifestSealed(t *testing.T) {
	sealed := map[string]manifest.ManifestSource{"u1": {Encrypted: true}}
	for _, tc := range []struct {
		name    string
		m       *manifest.Manifest
		sources map[string]manifest.ManifestSource
		want    bool
	}{
		{"content records it", &manifest.Manifest{UploadID: "u1",
			Encryption: &manifest.EncryptionMetadata{ManifestEncrypted: true}}, nil, true},
		{"read sealed, content records nothing", &manifest.Manifest{UploadID: "u1"}, sealed, true},
		{"read sealed, content records data encryption only", &manifest.Manifest{UploadID: "u1",
			Encryption: &manifest.EncryptionMetadata{DataKMSKeyID: "k"}}, sealed, true},
		{"read plain", &manifest.Manifest{UploadID: "u1"}, map[string]manifest.ManifestSource{"u1": {}}, false},
		{"another upload read sealed", &manifest.Manifest{UploadID: "u2"}, sealed, false},
		{"no sources", &manifest.Manifest{UploadID: "u1"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, manifestSealed(tc.m, tc.sources))
		})
	}
}

// TestDatasetVersionsOf_MarksAVersionReadSealed pins #2452 for `dataset
// versions`, which prune's refusal names as the listing that marks the
// versions it refuses for: one read from an encrypted manifest object is
// marked encrypted though its content records no manifest encryption.
func TestDatasetVersionsOf_MarksAVersionReadSealed(t *testing.T) {
	all := []*manifest.Manifest{
		{UploadID: "d1", DatasetID: "d1", VersionOrdinal: 1},
		{UploadID: "d2", DatasetID: "d1", VersionOrdinal: 2, PreviousManifestID: "d1"},
	}
	sources := map[string]manifest.ManifestSource{"d1": {}, "d2": {Encrypted: true}}
	versions, _, _ := datasetVersionsOf(context.Background(), "d1", all, sources, nil)
	got := make(map[string]string)
	for _, v := range versions {
		got[v.UploadID] = v.manifestForm()
	}
	assert.Equal(t, map[string]string{"d1": "plain", "d2": "encrypted"}, got)
}
