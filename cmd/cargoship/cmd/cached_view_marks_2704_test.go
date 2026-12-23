package cmd

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// cachedCompactedView2704 is a view, read back from a manifest cache entry,
// of a dataset under x//y whose version v2 a prune before v0.52.0 compacted,
// merging its root v1's data.bin, stored at x/y/uploads/v1/files/, into it.
func cachedCompactedView2704(t *testing.T) *manifest.Manifest {
	t.Helper()
	m := &manifest.Manifest{Version: "2.3", UploadID: "v3", DatasetID: "v1", PreviousManifestID: "v2", Bucket: "b",
		Prefix: "x//y", SourcePath: "/src", ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256,
		Files: []manifest.FileEntry{{Path: "/src/data.bin", S3Key: "x/y/uploads/v1/files/data.bin", Size: 1,
			Checksum: strings.Repeat("ab", 32)}}}
	require.NoError(t, manifest.UnmarshalViewState(m, []byte(`{"version":2,"files":[{"index":0,"path":"/src/data.bin",`+
		`"s3_key":"x/y/uploads/v1/files/data.bin","chain_depth":1,"ancestor_of":{"version":"v2","root":"v1"}}]}`)))
	return m
}

// TestMarkCachedViews_JudgesTheCachesMergedFilesAgain pins the #2704 review,
// findings 1 and 2, in the cycle: a view the manifest cache read back keeps
// which of its files are a compacted version's of the uploads a prune merged
// into it, and not the verdict of the listing that let one be read where
// its upload stored it. The cycle judges them again, as a read of the chain
// from S3 does: here S3 refuses the listing, so the file is read under the
// prefix as typed and refused with S3's refusal, in the manifest the cycle
// builds on and in an expired entry it lists.
func TestMarkCachedViews_JudgesTheCachesMergedFilesAgain(t *testing.T) {
	const key = "x/y/uploads/v1/files/data.bin"
	p := syncRunParams{s3Client: headOnlyS3(t, http.StatusForbidden, nil), bucket: "b", prefix: "x//y"}
	for name, prev := range map[string]func(m *manifest.Manifest) previousManifestResolution{
		"the manifest it builds on": func(m *manifest.Manifest) previousManifestResolution {
			return previousManifestResolution{source: deltaSourceCache, manifest: m}
		},
		"an expired entry": func(m *manifest.Manifest) previousManifestResolution {
			return previousManifestResolution{source: deltaSourceNone, expired: m}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := cachedCompactedView2704(t)
			markCachedViews(context.Background(), p, prev(m))
			k := manifest.NewObjectKeys(m, p.prefix)
			assert.Equal(t, "x//y/"+key, k.Key(key), "read under the prefix as typed")
			err := k.CompactedRootErr(k.Key(key))
			require.Error(t, err, "and refused, with why")
			assert.True(t, isAccessDenied(err), "S3's refusal: %v", err)
		})
	}
}
