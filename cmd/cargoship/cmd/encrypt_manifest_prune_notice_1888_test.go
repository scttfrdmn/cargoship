package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSyncEncryptionNotice pins which versions #1888's warning is for: one
// with an encrypted manifest that follows a version of its dataset with a
// plaintext one, unless syncModeNotice already warns of it, as it does for an
// incremental with files of a direct dataset.
func TestSyncEncryptionNotice(t *testing.T) {
	direct := &manifest.Manifest{UploadID: "d", Files: []manifest.FileEntry{{Path: "a.txt", S3Key: "k"}}}
	chunked := &manifest.Manifest{UploadID: "c", Chunks: []manifest.ChunkEntry{{S3Key: "c0"}}}
	encrypted := &manifest.Manifest{UploadID: "e", Chunks: []manifest.ChunkEntry{{S3Key: "e0"}},
		Encryption: &manifest.EncryptionMetadata{ManifestEncrypted: true}}
	for _, tc := range []struct {
		name               string
		previous, replaced *manifest.Manifest
		encrypt, deletions bool
		warns              bool
	}{
		{name: "an incremental of a chunked dataset", previous: chunked, encrypt: true, warns: true},
		{name: "a deletion-only version of a direct dataset", previous: direct, encrypt: true, deletions: true, warns: true},
		{name: "a full version that continues a dataset", replaced: direct, encrypt: true, warns: true},
		{name: "an incremental of a direct dataset: syncModeNotice's", previous: direct, encrypt: true},
		{name: "without --encrypt-manifest", previous: chunked},
		{name: "a dataset already encrypted", previous: encrypted, encrypt: true},
		{name: "a full version that replaces an encrypted one", replaced: encrypted, encrypt: true},
		{name: "a first version", encrypt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := syncEncryptionNotice(tc.previous, tc.replaced, tc.encrypt, tc.deletions)
			if !tc.warns {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, encryptManifestPruneNotice(), got)
			assert.Contains(t, got, modeMixWarningPrefix+"--encrypt-manifest gives this dataset a version with an "+
				"encrypted manifest, and `dataset prune` refuses a dataset that holds one")
		})
	}
}
