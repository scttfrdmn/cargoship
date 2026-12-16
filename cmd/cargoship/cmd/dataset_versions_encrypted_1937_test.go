package cmd

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// encryptedUnreadable1937 is the error of an encrypted manifest that
// couldn't be decrypted, as manifest.DownloadFromS3WithDecryption returns it.
type encryptedUnreadable1937 struct{}

func (encryptedUnreadable1937) Error() string { return "kms:Decrypt denied (cargoship-test 1937)" }
func (encryptedUnreadable1937) Is(target error) bool {
	return target == manifest.ErrEncryptedManifest
}

// TestDatasetVersionsOf pins which versions `dataset versions` lists of a
// dataset when manifests can't be read (#1937). An encrypted manifest this
// caller can't decrypt is listed where its dataset is known without it: its
// upload ID is the dataset ID, or a version that was read builds on it.
// Others are returned for the warning, and so is any other unreadable one.
func TestDatasetVersionsOf(t *testing.T) {
	enc := &manifest.EncryptionMetadata{ManifestEncrypted: true}
	all := []*manifest.Manifest{
		{UploadID: "d2", DatasetID: "d1", VersionOrdinal: 2, PreviousManifestID: "d1", Encryption: enc},
		{UploadID: "d4", DatasetID: "d1", VersionOrdinal: 4, PreviousManifestID: "d3"},
		{UploadID: "o1", DatasetID: "o1", VersionOrdinal: 1},
	}
	denied := encryptedUnreadable1937{}
	unreadable := []unreadableManifest{
		{UploadID: "d1", Err: denied},                                       // the dataset's first version
		{UploadID: "d3", Err: denied},                                       // d4 builds on it
		{UploadID: "x9", Err: denied},                                       // no dataset it can tell
		{UploadID: "p1", Err: errors.New("SlowDown (cargoship-test 1937)")}, // not encrypted
	}
	versions, encrypted, other := datasetVersionsOf(context.Background(), "d1", all, nil, unreadable)

	got := make(map[string]string)
	for _, v := range versions {
		got[v.UploadID] = v.manifestForm()
	}
	assert.Equal(t, map[string]string{"d1": "encrypted, unreadable", "d2": "encrypted", "d3": "encrypted, unreadable",
		"d4": "plain"}, got)
	require.Len(t, encrypted, 1)
	assert.Equal(t, "x9", encrypted[0].UploadID)
	require.Len(t, other, 1)
	assert.Equal(t, "p1", other[0].UploadID)

	for _, v := range versions {
		if !v.Readable {
			assert.Equal(t, datasetVersion{UploadID: v.UploadID, ManifestEncrypted: true, err: denied}, v,
				"nothing else is known of %s but why", v.UploadID)
		}
	}
}

// TestEncryptedUnreadableWarning pins #1937's warning: every encrypted
// manifest it doesn't list is named, marked, past unreadableSummary's five.
func TestEncryptedUnreadableWarning(t *testing.T) {
	var u []unreadableManifest
	for i := range 7 {
		u = append(u, unreadableManifest{UploadID: fmt.Sprintf("x%d", i), Err: encryptedUnreadable1937{}})
	}
	got := encryptedUnreadableWarning(u)
	assert.Contains(t, got, "7 encrypted upload manifest(s) under this prefix couldn't be decrypted (the first: "+
		"kms:Decrypt denied (cargoship-test 1937))")
	assert.Contains(t, got, "without kms:Decrypt on its key this command can't tell which dataset an encrypted "+
		"manifest belongs to")
	for i := range 7 {
		assert.Contains(t, got, fmt.Sprintf("upload x%d (encrypted manifest)", i))
	}
	assert.NotContains(t, got, "more", "none is left out")
}

// TestEncryptedPruneRefusal pins #1937's prune refusal: the count of the
// encrypted versions, the first, and the listing that marks them.
func TestEncryptedPruneRefusal(t *testing.T) {
	assert.EqualError(t, encryptedPruneRefusal("b", "p", "d1", []string{"d2"}),
		"prune does not yet support encrypted-manifest datasets: 1 version(s) of dataset d1 have an encrypted "+
			"manifest (version d2), and `cargoship dataset versions s3://b/p --dataset-id d1` marks them")
	assert.ErrorContains(t, encryptedPruneRefusal("b", "p", "d1", []string{"d2", "d3", "d5"}),
		"3 version(s) of dataset d1 have an encrypted manifest (version d2, and 2 more)")
}
