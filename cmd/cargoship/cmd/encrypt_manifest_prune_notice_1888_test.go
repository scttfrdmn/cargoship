package cmd

import (
	"context"
	"fmt"
	"strings"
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
// encrypted manifest names them, since prune still refuses the dataset. A
// version of another dataset isn't named, and an incremental, a version with
// an encrypted manifest and a full version that starts a dataset get no
// warning. Round 3: they are named in the order delete takes them, the
// furthest down the chain first, at most manifest.MaxNamedSkipped, with the
// count of the rest and how to find them.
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
	got := keptEncryptionNotice(ctx, nil, head, all, false, "s3://b/p")
	assert.Equal(t, modeMixWarningPrefix+"this full version has a plaintext manifest, but the dataset it continues still "+
		"holds 2 version(s) with an encrypted manifest (upload u3, upload u2), so `dataset prune` refuses the dataset "+
		"until you `cargoship delete` them in the order named (the furthest down the chain first, so none builds on "+
		"one before it)\n", got)

	// Round 3: upload IDs of one day sort by their random part, not by
	// their place in the chain, so the order is the versions' ordinals,
	// highest first, and an ID only breaks a tie.
	day := []*manifest.Manifest{
		version("20261207-0000000000000001", "d", 1, false), version("20261207-c000000000000000", "d", 2, true),
		version("20261207-a000000000000000", "d", 3, true), version("20261207-d000000000000000", "d", 4, true),
		version("20261207-b000000000000000", "d", 4, true), version("20261207-ffffffffffffffff", "d", 5, false),
	}
	assert.Contains(t, keptEncryptionNotice(ctx, nil, day[5], day, false, "s3://b/p"), "holds 4 version(s) with an encrypted "+
		"manifest (upload 20261207-b000000000000000, upload 20261207-d000000000000000, upload "+
		"20261207-a000000000000000, upload 20261207-c000000000000000), so")

	// At most manifest.MaxNamedSkipped are named, with the count of the
	// rest and how to find them.
	many := []*manifest.Manifest{version("m00", "m", 1, false)}
	for i := 1; i <= manifest.MaxNamedSkipped+1; i++ {
		many = append(many, version(fmt.Sprintf("m%02d", i), "m", i+1, true))
	}
	many = append(many, version("mzz", "m", manifest.MaxNamedSkipped+3, false))
	got = keptEncryptionNotice(ctx, nil, many[len(many)-1], many, false, "s3://b/p")
	t.Log(got)
	named := make([]string, manifest.MaxNamedSkipped)
	for i := range named {
		named[i] = fmt.Sprintf("upload m%02d", manifest.MaxNamedSkipped+1-i)
	}
	assert.Contains(t, got, fmt.Sprintf("holds %d version(s) with an encrypted manifest (%s, and 1 more), so ",
		manifest.MaxNamedSkipped+1, strings.Join(named, ", ")))
	assert.NotContains(t, got, "upload m01", "the one past the cap isn't named")
	// #1937: `dataset versions` marks the rest, so the notice names it, for
	// this destination and dataset, in place of a prune that named one of
	// them each time it refused.
	assert.True(t, strings.HasSuffix(got, "until you `cargoship delete` them. Delete those named first, in the order "+
		"named (the furthest down the chain first, so none builds on one before it). Then delete the rest, which "+
		"`cargoship dataset versions s3://b/p --dataset-id m` marks encrypted, the same way: the highest version "+
		"first, the furthest down the chain\n"), "how to find the rest: %s", got)

	for name, got := range map[string]string{
		"an incremental":                  keptEncryptionNotice(ctx, head, head, all, false, "s3://b/p"),
		"with --encrypt-manifest":         keptEncryptionNotice(ctx, nil, head, all, true, "s3://b/p"),
		"a full version starts a dataset": keptEncryptionNotice(ctx, nil, nil, all, false, "s3://b/p"),
		"a dataset of plaintext versions": keptEncryptionNotice(ctx, nil, all[0], all[:1], false, "s3://b/p"),
	} {
		assert.Empty(t, got, name)
	}
}
