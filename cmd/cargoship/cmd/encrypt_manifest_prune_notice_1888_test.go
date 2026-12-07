package cmd

import (
	"context"
	"slices"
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

// TestKeptEncryptionNotice pins #1888 review round 2: a sync's full version
// with a plaintext manifest that continues a dataset holding versions with an
// encrypted manifest names them, at most three, since prune still refuses the
// dataset. A version of another dataset isn't named, and an incremental, a
// version with an encrypted manifest and a full version that starts a dataset
// get no warning.
func TestKeptEncryptionNotice(t *testing.T) {
	ctx := context.Background()
	enc := &manifest.EncryptionMetadata{ManifestEncrypted: true}
	version := func(id, dataset string, ord int, encrypted bool) *manifest.Manifest {
		m := &manifest.Manifest{UploadID: id, DatasetID: dataset, VersionOrdinal: ord}
		if encrypted {
			m.Encryption = enc
		}
		return m
	}
	all := []*manifest.Manifest{
		version("u1", "u1", 1, false), version("u2", "u1", 2, true), version("u3", "u1", 3, true),
		version("o1", "o1", 1, true), version("u4", "u1", 4, false),
	}
	head := all[4]
	got := keptEncryptionNotice(ctx, nil, head, all, false)
	assert.Equal(t, modeMixWarningPrefix+"this full version has a plaintext manifest, but the dataset it continues still "+
		"holds 2 version(s) with an encrypted manifest (upload u2, upload u3), so `dataset prune` refuses the dataset "+
		"until you `cargoship delete` them, newest first, since delete refuses a version a newer one builds on\n", got)

	more := slices.Concat(all, []*manifest.Manifest{version("u5", "u1", 5, true), version("u6", "u1", 6, true)})
	assert.Contains(t, keptEncryptionNotice(ctx, nil, more[6], more, false),
		"holds 4 version(s) with an encrypted manifest (upload u2, upload u3, upload u5, and 1 more)")

	for name, got := range map[string]string{
		"an incremental":                  keptEncryptionNotice(ctx, head, head, all, false),
		"with --encrypt-manifest":         keptEncryptionNotice(ctx, nil, head, all, true),
		"a full version starts a dataset": keptEncryptionNotice(ctx, nil, nil, all, false),
		"a dataset of plaintext versions": keptEncryptionNotice(ctx, nil, all[0], all[:1], false),
	} {
		assert.Empty(t, got, name)
	}
}
