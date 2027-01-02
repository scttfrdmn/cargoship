package manifest

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestArchivedDetail_KeepsVerifysWording: archivedDetail now shares
// archivedWhere with asArchivedRead (#2047). Its texts are verify --deep's,
// as they were before, word for word.
func TestArchivedDetail_KeepsVerifysWording(t *testing.T) {
	const restored = "and can't be read until it is restored (cargoship restore requests the retrieval"
	for _, c := range []struct{ what, class, tier, want string }{
		{"chunk", "GLACIER", "", "chunk k is in the GLACIER storage class " + restored +
			"); run verify --deep again once it is"},
		{"object", "INTELLIGENT_TIERING", "ARCHIVE_ACCESS", "object k is in INTELLIGENT_TIERING, in its Archive Access tier, " +
			restored + ", which moves it back to the Frequent Access tier); run verify --deep again once it is"},
		{"chunk", "INTELLIGENT_TIERING", "", "chunk k is in INTELLIGENT_TIERING, in one of its archive tiers, " +
			restored + ", which moves it back to the Frequent Access tier); run verify --deep again once it is"},
		{"chunk", "", "", "chunk k is in an archival storage class " + restored + "); run verify --deep again once it is"},
	} {
		assert.Equal(t, c.want, archivedDetail(c.what, "k", c.class, c.tier))
	}
}

// TestAsArchivedRead pins the reason a restore gives for an archived object
// that isn't restored (#2047): where the object is, and to run cargoship
// restore first. S3's raw InvalidObjectState said neither. The error still
// unwraps to S3's, so the checks that classify it see what they saw.
func TestAsArchivedRead(t *testing.T) {
	const thaw = "and can't be read until it is restored; run cargoship restore first, which requests the retrieval"
	for _, c := range []struct {
		name  string
		err   error
		want  string
		class string
	}{
		{"glacier", &types.InvalidObjectState{StorageClass: types.StorageClassGlacier},
			"the object is in the GLACIER storage class " + thaw, "GLACIER"},
		{"deep archive", &types.InvalidObjectState{StorageClass: types.StorageClassDeepArchive},
			"the object is in the DEEP_ARCHIVE storage class " + thaw, "DEEP_ARCHIVE"},
		{"intelligent tiering, archive access", &types.InvalidObjectState{StorageClass: types.StorageClassIntelligentTiering,
			AccessTier: types.IntelligentTieringAccessTierArchiveAccess},
			"the object is in INTELLIGENT_TIERING, in its Archive Access tier, " + thaw +
				" and moves it back to the Frequent Access tier", "INTELLIGENT_TIERING"},
		{"intelligent tiering, deep archive access", &types.InvalidObjectState{StorageClass: types.StorageClassIntelligentTiering,
			AccessTier: types.IntelligentTieringAccessTierDeepArchiveAccess},
			"the object is in INTELLIGENT_TIERING, in its Deep Archive Access tier, " + thaw +
				" and moves it back to the Frequent Access tier", "INTELLIGENT_TIERING"},
		{"intelligent tiering, no tier named", &types.InvalidObjectState{StorageClass: types.StorageClassIntelligentTiering},
			"the object is in INTELLIGENT_TIERING, in one of its archive tiers, " + thaw +
				" and moves it back to the Frequent Access tier", "INTELLIGENT_TIERING"},
		{"no class named", &smithy.GenericAPIError{Code: "InvalidObjectState"},
			"the object is in an archival storage class " + thaw, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := asArchivedRead(c.err)
			require.Error(t, got)
			assert.Equal(t, c.want, got.Error())
			assert.ErrorIs(t, got, c.err, "S3's error is kept")
			class, _, archived := archivedObject(got)
			assert.True(t, archived)
			assert.Equal(t, c.class, class)
			assert.False(t, isAccessDenied(got), "an archived object is no refusal")
		})
	}

	assert.NoError(t, asArchivedRead(nil))
	for _, err := range []error{&types.NoSuchKey{}, &smithy.GenericAPIError{Code: "AccessDenied"}, errors.New("connection reset")} {
		assert.Same(t, err, asArchivedRead(err), "%v is no archived object, and is returned as it is", err)
	}
}

// TestBatchRestore_AnArchivedChunkSaysToRestoreItFirst runs a restore of a
// file in an archived chunk through the SDK's own error, on each read path:
// the whole chunk, and one frame of a 2.1 chunk (a ranged GET). Each failed
// with S3's raw InvalidObjectState (#2047).
func TestBatchRestore_AnArchivedChunkSaysToRestoreItFirst(t *testing.T) {
	files := []framedFile{
		{"data/a.txt", bytes.Repeat([]byte("a"), 20000)},
		{"data/b.txt", bytes.Repeat([]byte("b"), 20000)},
	}
	const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
	_, frames, offsets := buildStdlibFramedChunk(t, files, 16*1024)
	require.Greater(t, len(frames), 1)
	for _, c := range []struct {
		name   string
		frames bool
		get    string
	}{
		{"whole chunk", false, `S3 GetObject "` + key + `": `},
		{"frame", true, `S3 GetObject "` + key + `" range bytes=`},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := framedManifest(key, files, frames, offsets)
			if !c.frames {
				m.FormatFeatures, m.Chunks[0].Frames = nil, nil
			}
			client := answersClient(t, s3Answers{key: {http.StatusForbidden, "InvalidObjectState"}})
			se := NewSelectiveExtractor(m, client, 0).SetBucket("b")

			stats, err := se.BatchRestore(t.Context(), []string{"data/b.txt"}, t.TempDir())
			require.NoError(t, err)
			assert.Zero(t, stats.Restored)
			assert.Equal(t, int64(1), stats.Failed)
			require.Len(t, stats.Errors, 1)
			reason := stats.Errors[0]
			assert.Contains(t, reason, c.get)
			assert.Contains(t, reason, "the object is in the GLACIER storage class and can't be read until it is restored; "+
				"run cargoship restore first, which requests the retrieval")
			assert.NotContains(t, reason, "InvalidObjectState", "S3's raw error is replaced by what to do")
		})
	}
}

// TestBatchRestore_AnArchivedAlternateKeepsItsKey: an object archived at its
// prior key (#1637) is named there, and a denial at its key still comes
// first (ReadAtAlternates). The archived answer is replaced at each key's
// GetObject, not in what getStoredObject returns, so neither is lost.
func TestBatchRestore_AnArchivedAlternateKeepsItsKey(t *testing.T) {
	const prior = "uploads/u1/shard-0/chunk-rebalance-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, UploadID: "u1", Bucket: "b", Prefix: "uploads",
		Chunks: []ChunkEntry{{ID: 0, S3Key: prior, FileCount: 1, FilePaths: []string{"f.txt"}}},
		Files:  []FileEntry{{Path: "f.txt", Size: 1, ChunkID: 0, S3Key: prior, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	key := NewObjectKeys(m, m.Prefix).Key(prior)
	require.Equal(t, "uploads/"+prior, key, "the chunk's key, with its prior key as an alternate")
	const archived = `"` + prior + `" (not at "uploads/` + prior + `"): the object is in the GLACIER storage class and can't be ` +
		"read until it is restored; run cargoship restore first, which requests the retrieval"
	for _, c := range []struct {
		name   string
		atKey  s3Answer
		denied bool
	}{
		{"a miss at its key", s3Answer{http.StatusNotFound, "NoSuchKey"}, false},
		{"a denial at its key", s3Answer{http.StatusForbidden, "AccessDenied"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			client := answersClient(t, s3Answers{key: c.atKey, prior: {http.StatusForbidden, "InvalidObjectState"}})
			stats, err := NewSelectiveExtractor(m, client, 0).SetBucket("b").BatchRestore(t.Context(), []string{"f.txt"}, t.TempDir())
			require.NoError(t, err)
			require.Len(t, stats.Errors, 1)
			reason := stats.Errors[0]
			assert.Contains(t, reason, archived)
			if c.denied {
				assert.Regexp(t, `^[^;]*AccessDenied[^;]*; and "`, reason, "the denial at the key comes first")
			}
		})
	}
}
