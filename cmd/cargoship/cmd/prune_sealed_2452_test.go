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

// TestRefuseForgedPruneVersion pins #2463's second part: prune refuses a
// version read sealed whose content records no manifest encryption, which
// CargoShip never writes, with the writers' tampering message, ahead of the
// encrypted-dataset refusal, whose remedy ends by deleting the versions. A
// genuine encrypted version isn't refused by it.
func TestRefuseForgedPruneVersion(t *testing.T) {
	genuine := &manifest.Manifest{UploadID: "d2", Encryption: &manifest.EncryptionMetadata{ManifestEncrypted: true}}
	forged := &manifest.Manifest{UploadID: "d3"}
	forged2 := &manifest.Manifest{UploadID: "d4", Encryption: &manifest.EncryptionMetadata{DataKMSKeyID: "k"}}
	src := func(id string) manifest.ManifestSource {
		return manifest.ManifestSource{Encrypted: true, Bucket: "b", Key: "p/manifests/" + id + ".json.enc", KeyID: "arn:k"}
	}
	sources := map[string]manifest.ManifestSource{"d2": src("d2"), "d3": src("d3"), "d4": src("d4")}
	all := []*manifest.Manifest{{UploadID: "d1"}, genuine, forged, forged2}

	assert.NoError(t, refuseForgedPruneVersion("d1", all, []string{"d2"}, sources), "a genuine encrypted version")
	// The review of #2487, N2: a version whose content claims manifest
	// encryption but that was read plaintext is encrypted by its content
	// alone (manifestSealed), not forged: it falls through to the
	// encrypted-dataset refusal.
	claims := &manifest.Manifest{UploadID: "d5", Encryption: &manifest.EncryptionMetadata{ManifestEncrypted: true}}
	assert.NoError(t, refuseForgedPruneVersion("d1", append(all, claims), []string{"d5"},
		map[string]manifest.ManifestSource{"d5": {Bucket: "b", Key: "p/manifests/d5.json"}}), "read plaintext, content claims it")

	// One forged version: "it".
	err1 := refuseForgedPruneVersion("d1", all, []string{"d2", "d3"}, sources)
	assert.EqualError(t, err1, "refusing to prune dataset d1, so nothing was changed: "+manifest.ErrManifestDowngrade.Error()+
		": "+unclaimedSealText("version d3", src("d3"))+". Find out who wrote it before you prune, balance or restore the dataset")

	err := refuseForgedPruneVersion("d1", all, []string{"d2", "d3", "d4"}, sources)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.EqualError(t, err, "refusing to prune dataset d1, so nothing was changed: "+manifest.ErrManifestDowngrade.Error()+
		": "+unclaimedSealText("version d3", src("d3"))+". 1 more version(s) were read the same way: d4. Find out who "+
		"wrote them before you prune, balance or restore the dataset")

	// The writers' refusal says the same of a version of a chain, in the
	// same words.
	w := &unclaimedSealError{uploadID: "d3", role: "the head", src: src("d3")}
	assert.Equal(t, manifest.ErrManifestDowngrade.Error()+": "+unclaimedSealText("upload d3, of the chain of the head,", src("d3")),
		w.Error())
	assert.Contains(t, w.Error(), "upload d3, of the chain of the head, was read from its encrypted manifest "+
		"s3://b/p/manifests/d3.json.enc, sealed under KMS key arn:k, but what it holds records no manifest encryption. "+
		"CargoShip seals only a manifest that records it, so this one wasn't written by CargoShip, and what it records "+
		"of the dataset's encryption isn't trusted")
}
