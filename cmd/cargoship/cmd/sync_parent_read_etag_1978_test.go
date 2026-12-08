package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSyncParent_HoldRead pins how #1978's snapshot holds the read of the
// manifest of the version a sync builds on, made before the snapshot's
// listing: the read's ETag for the object it parsed, and no final manifest
// at a key a read tries before that one.
func TestSyncParent_HoldRead(t *testing.T) {
	const prefix, id, bucket = "hold-read-1978", "20261207-1978abcdef012345", "cargoship-test-bucket"
	at := func(base int, name string) string { return manifest.UploadsPrefixes(prefix)[base] + id + "/" + name }
	const current, legacy = 0, 1
	plain, chunk := at(current, manifest.ManifestFileNameGZ), at(current, "shard-1/chunk-1.tar.zst")
	encrypted, legacyPlain := at(current, manifest.EncryptedManifestFileNameGZ), at(legacy, manifest.ManifestFileNameGZ)
	for _, tc := range []struct {
		name   string
		listed map[string]string
		read   manifest.ManifestSource
		want   map[string]string
	}{
		{"a manifest rewritten since the read holds the read's ETag",
			map[string]string{plain: `"listed"`, chunk: `"c"`},
			manifest.ManifestSource{Bucket: bucket, Key: plain, ETag: `"read"`},
			map[string]string{plain: `"read"`, chunk: `"c"`}},
		{"the same ETag but for its quotes keeps the listing's",
			map[string]string{plain: `"same"`, chunk: `"c"`},
			manifest.ManifestSource{Bucket: bucket, Key: plain, ETag: "same"},
			map[string]string{plain: `"same"`, chunk: `"c"`}},
		{"a manifest at a key a read tries first is left out",
			map[string]string{encrypted: `"e"`, plain: `"p"`, chunk: `"c"`},
			manifest.ManifestSource{Bucket: bucket, Key: plain, ETag: `"p"`},
			map[string]string{plain: `"p"`, chunk: `"c"`}},
		{"one at a key a read tries after it stays",
			map[string]string{plain: `"p"`, legacyPlain: `"l"`, chunk: `"c"`},
			manifest.ManifestSource{Bucket: bucket, Key: plain, ETag: `"p"`},
			map[string]string{plain: `"p"`, legacyPlain: `"l"`, chunk: `"c"`}},
		{"a read of the legacy key with the current one stored since",
			map[string]string{plain: `"p"`, legacyPlain: `"l"`, chunk: `"c"`},
			manifest.ManifestSource{Bucket: bucket, Key: legacyPlain, ETag: `"l"`},
			map[string]string{legacyPlain: `"l"`, chunk: `"c"`}},
		{"a manifest gone from the key read since is held as read",
			map[string]string{plain: `"p"`, chunk: `"c"`},
			manifest.ManifestSource{Bucket: bucket, Key: legacyPlain, ETag: `"l"`},
			map[string]string{legacyPlain: `"l"`, chunk: `"c"`}},
		// #2014 review L1: a listing that gives no ETags lists a manifest
		// stored since with the "" a key no listing held reads as.
		{"a manifest at a key a read tries first, listed without an ETag, is left out",
			map[string]string{encrypted: "", plain: `"p"`, chunk: `"c"`},
			manifest.ManifestSource{Bucket: bucket, Key: plain, ETag: `"p"`},
			map[string]string{plain: `"p"`, chunk: `"c"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &syncParent{bucket: bucket, prefix: prefix, uploadID: id, objects: tc.listed}
			require.NoError(t, p.holdRead(context.Background(), tc.read))
			assert.Equal(t, tc.want, p.objects)
		})
	}

	t.Run("a read that reports no ETag is refused", func(t *testing.T) {
		listed := map[string]string{plain: `"p"`, chunk: `"c"`}
		p := &syncParent{bucket: bucket, prefix: prefix, uploadID: id, objects: listed}
		err := p.holdRead(context.Background(), manifest.ManifestSource{Bucket: bucket, Key: plain})
		require.Error(t, err)
		assert.ErrorContains(t, err, "no ETag was reported for s3://"+bucket+"/"+plain+", the manifest of upload "+id+
			", the version this sync builds on, when it was read")
		assert.ErrorContains(t, err, "(#1978)")
	})

	// #2014 review N1: a version findSyncVersions recorded no read of.
	t.Run("a version no read was recorded of is refused, by its upload", func(t *testing.T) {
		p := &syncParent{bucket: bucket, prefix: prefix, uploadID: id, objects: map[string]string{plain: `"p"`}}
		err := p.holdRead(context.Background(), manifest.ManifestSource{})
		require.Error(t, err)
		assert.ErrorContains(t, err, "no read was recorded for upload "+id+", the version this sync builds on, "+
			"so a rewrite of its manifest")
		assert.NotContains(t, err.Error(), "s3:///")
	})
}
